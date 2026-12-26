package executor

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// recordAsGone is the approved plan that records addr as gone.
func (w *roleStack) recordAsGone(addr core.Address) *core.Proposal {
	w.Helper()
	p := w.resolve(resolver.IntentFile{Destroys: []string{addr.String()}})
	p.AsReconcile(addr, core.ReconcileGone, "acme/fake", nil)
	return w.accept(p)
}

// recordAsGoneFirst is the same as the ubx before UBI-359 wrote it: only the
// resolution input says that it destroys nothing. It could not be accepted now.
func (w *roleStack) recordAsGoneFirst(addr core.Address) *core.Proposal {
	w.Helper()
	p := w.resolve(resolver.IntentFile{Destroys: []string{addr.String()}})
	gone := *p
	gone.Delta.Destroys = slices.Clone(p.Delta.Destroys)
	gone.AsReconcile(addr, core.ReconcileGone, "acme/fake", nil)
	for _, in := range gone.Resolution.Inputs {
		if in.Kind == "reconcile" {
			p.Resolution.Inputs = append(p.Resolution.Inputs, in)
		}
	}
	if _, err := core.Accept(w.l, p); !errors.Is(err, core.ErrInvalidProposal) {
		w.Fatalf("accepted now: %v", err)
	}
	id, err := core.Hash(p)
	if err != nil {
		w.Fatal(err)
	}
	p.ID, p.Status, p.Acceptance = id, core.StatusAccepted, &core.Acceptance{Method: "local", Approvers: []string{"a"}, AcceptedAt: "2026-12-26T12:00:00Z"}
	if err := w.l.Append(p); err != nil {
		w.Fatal(err)
	}
	return p
}

// TestShip_RecordGone_NeverDestroys: a resource that is there is left alone,
// whenever it comes back and whether or not it is as the ledger has it, and
// also by an entry from before UBI-359.
func TestShip_RecordGone_NeverDestroys(t *testing.T) {
	queue := core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}
	for name, setUp := range map[string]func(w *roleStack, id string){
		"as it was":     func(*roleStack, string) {},
		"changed since": func(w *roleStack, id string) { w.byHand(id) },
		"back between the two reads": func(w *roleStack, id string) {
			state := w.fake.resources[id]
			delete(w.fake.resources, id)
			w.h.onRead = func(at string, n int) {
				if at == id && n == 1 {
					w.fake.resources[id] = state
				}
			}
		},
	} {
		for form, accepted := range map[string]func(*roleStack, core.Address) *core.Proposal{"now": (*roleStack).recordAsGone, "first": (*roleStack).recordAsGoneFirst} {
			t.Run(name+", "+form, func(t *testing.T) {
				w := newRoleStack(t)
				id := w.id(queue)
				p := accepted(w, queue)
				setUp(w, id)
				rec := w.ship(p)
				ra := resourceIn(t, rec, queue)
				if st, _ := ra.LastState(); st == core.ResourceApplied || w.h.applies != 0 || w.live(id) == "" {
					t.Errorf("%s, %d calls: %s", st, w.h.applies, outcomes(ra))
				}
				if !strings.HasSuffix(outcomes(ra), OutcomeThere) || len(ra.Errors) == 0 {
					t.Errorf("%s %+v", outcomes(ra), ra.Errors)
				}

				// It is recorded once it is gone, by the same plan.
				w.h.onRead = nil
				delete(w.fake.resources, id)
				if rec := w.ship(p); rec.Summary.Outcome != "applied" || outcomes(resourceIn(t, rec, queue)) != OutcomeAlreadyAbsent {
					t.Errorf("%+v", rec.Resources[0])
				}
			})
		}
	}
}

// namedPool has a provider for each source, and none for any other.
type namedPool map[string]Applier

func (p namedPool) Get(_ context.Context, source, _ string) (Applier, json.RawMessage, error) {
	if app, ok := p[source]; ok {
		return app, nil, nil
	}
	return nil, nil, errors.New("no provider " + source)
}

func (p namedPool) Declares(source string) bool { _, ok := p[source]; return ok }

// TestShipRevert_ThroughTheRecordedProvider: a stack can declare several, and
// a drift_revert itself names none.
func TestShipRevert_ThroughTheRecordedProvider(t *testing.T) {
	w := newRoleStack(t) // made through acme/fake
	queue := core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}
	id := w.id(queue)
	w.byHand(id)
	lookup, _, err := w.l.LastLookup(queue)
	if err != nil {
		t.Fatal(err)
	}
	res, err := core.RunScan(context.Background(), w.fake, w.l, core.ScanRequest{Address: queue, CurrentState: lookup, ProviderSource: "acme/fake"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := core.GenerateRevertProposal(w.l, "payments", res)
	if err != nil {
		t.Fatal(err)
	}
	p = w.accept(p)
	other := newFakeApplier()
	rec, err := Ship(context.Background(), w.l, namedPool{"acme/other": other, "acme/fake": w.fake}, "", p)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Summary.Outcome != "applied" || w.live(id) != "queue" || len(other.resources) != 0 {
		t.Errorf("%s: it is %q", rec.Summary.Outcome, w.live(id))
	}
}
