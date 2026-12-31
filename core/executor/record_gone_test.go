package executor

import (
	"context"
	"encoding/json"
	"errors"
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

// TestShip_RecordGone_NeverDestroys: a resource that is there is left alone,
// whenever it comes back and whether or not it is as the ledger has it.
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
		t.Run(name, func(t *testing.T) {
			w := newRoleStack(t)
			id := w.id(queue)
			p := w.recordAsGone(queue)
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

// namedPool has a provider for each source, and none for any other.
type namedPool map[string]Applier

func (p namedPool) Get(_ context.Context, source, _ string) (Applier, json.RawMessage, error) {
	if app, ok := p[source]; ok {
		return app, nil, nil
	}
	return nil, nil, errors.New("no provider " + source)
}

func (p namedPool) Providers() core.StackProviders {
	stack := core.StackProviders{}
	for source := range p {
		stack[source] = core.StackProvider{Source: source, Version: "1.0.0"}
	}
	return stack
}

// askedPool is a namedPool that keeps which providers it was asked for.
type askedPool struct {
	namedPool
	asked map[string]bool
}

func (p askedPool) Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error) {
	p.asked[source+"@"+version] = true
	return p.namedPool.Get(ctx, source, version)
}

// TestShipRevert_ThroughTheRecordedProvider: a stack can declare several. A
// drift_revert says which one it was read with, and its version.
// One that does not say it is refused, and nothing starts.
func TestShipRevert_ThroughTheRecordedProvider(t *testing.T) {
	for want, through := range map[string]*core.ProviderRef{"": nil, "acme/fake@1.0.0": {Source: "acme/fake", Version: "1.0.0"}} {
		w := newRoleStack(t) // made through acme/fake
		queue := core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}
		id := w.id(queue)
		w.byHand(id)
		lookup, _, err := w.l.LastLookup(queue)
		if err != nil {
			t.Fatal(err)
		}
		res, err := core.RunScan(context.Background(), w.fake, w.l, core.ScanRequest{Address: queue, CurrentState: lookup, ProviderSource: "acme/fake", Through: through})
		if err != nil {
			t.Fatal(err)
		}
		p, err := core.GenerateRevertProposal(w.l, "payments", res)
		if err != nil {
			t.Fatal(err)
		}
		p = w.accept(p)
		other := newFakeApplier()
		pool := askedPool{namedPool{"acme/other": other, "acme/fake": w.fake}, map[string]bool{}}
		rec, err := Ship(context.Background(), w.l, pool, p)
		if want == "" {
			if !errors.Is(err, core.ErrNoProviderNamed) || len(pool.asked) != 0 {
				t.Errorf("one that says none: %v, asked for %v", err, pool.asked)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if rec.Summary.Outcome != "applied" || w.live(id) != "queue" || len(other.resources) != 0 {
			t.Errorf("%s: it is %q", rec.Summary.Outcome, w.live(id))
		}
		if !pool.asked[want] || len(pool.asked) != 1 {
			t.Errorf("asked for %v, want %s", pool.asked, want)
		}
	}
}
