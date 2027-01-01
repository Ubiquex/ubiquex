package executor

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/internal/attrplace"
)

// What a change destroys is checked before the change does anything
// (UBI-341). These plan with the real resolver, as ubx does.

// hooked runs a test's own code around the fake's reads and applies: after
// a read has been answered, and once an apply has landed. id is the
// resource's id at the provider.
type hooked struct {
	*fakeApplier
	mu       sync.Mutex
	reads    map[string]int
	readErr  func(id string) error
	onRead   func(id string, n int)
	onApply  func(id string)
	applyErr func(id string) error
	applies  int
	owned    []string // what only the provider can set
}

func (h *hooked) Schema(ctx context.Context) (any, map[string]any, error) {
	all, types, err := h.fakeApplier.Schema(ctx)
	if err != nil || h.owned == nil {
		return all, types, err
	}
	out := map[string]any{}
	for name := range types {
		out[name] = ownedBy(h.owned)
	}
	return all, out, nil
}

type ownedBy []string

func (o ownedBy) Place(path string) attrplace.Place {
	return attrplace.Place{Named: true, Owned: slices.Contains(o, path), Computed: slices.Contains(o, path)}
}

func (h *hooked) ReadResource(ctx context.Context, schema any, typeName string, current json.RawMessage) (json.RawMessage, error) {
	id, _ := extractID(current)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads[id]++
	if h.readErr != nil {
		if err := h.readErr(id); err != nil {
			return nil, err
		}
	}
	out, err := h.fakeApplier.ReadResource(ctx, schema, typeName, current)
	if h.onRead != nil {
		h.onRead(id, h.reads[id])
	}
	return out, err
}

func (h *hooked) ApplyResourceChange(ctx context.Context, schema any, typeName string, prior, planned json.RawMessage, private []byte) (json.RawMessage, json.RawMessage, error) {
	id, _ := extractID(prior)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.applies++
	if h.applyErr != nil {
		if err := h.applyErr(id); err != nil {
			return nil, nil, err
		}
	}
	out, lookup, err := h.fakeApplier.ApplyResourceChange(ctx, schema, typeName, prior, planned, private)
	if h.onApply != nil {
		h.onApply(id)
	}
	return out, lookup, err
}

// roleStack holds a role, an attachment that depends on it, and a queue
// nothing depends on, made in one change. Attaching set the role's
// attachment_count to 1, and destroying the attachment sets it to 0.
type roleStack struct {
	*sharedAddress
	h *hooked
}

var (
	roleAddr  = core.Address{Stack: "payments", Type: "fake_widget", Name: "role"}
	queueAddr = core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}

	destroyBoth = resolver.IntentFile{Destroys: []string{roleAddr.String(), attAddr.String()}}
	destroyAll  = resolver.IntentFile{Destroys: []string{roleAddr.String(), attAddr.String(), queueAddr.String()}}
	detach      = resolver.ResourceIntent{Type: "fake_attachment", Name: "att", Op: "modify", Config: json.RawMessage(`{"value":"detached"}`)}
	// destroyRole keeps the attachment and only modifies it.
	destroyRole = resolver.IntentFile{Destroys: []string{roleAddr.String()}, Resources: []resolver.ResourceIntent{detach}}
)

func newRoleStack(t *testing.T) *roleStack {
	t.Helper()
	w := &sharedAddress{t, core.Open(t.TempDir()), newFakeApplier()}
	w.applies(w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{
		{Type: "fake_widget", Name: "role", Op: "create", Config: json.RawMessage(`{"value":"role","attachment_count":0,"uid":"1","etag":"1"}`)},
		{Type: "fake_attachment", Name: "att", Op: "create", Config: json.RawMessage(`{"value":"att","role_id":{"$ref":{"to":"payments.fake_widget.role.id"}}}`)},
		{Type: "fake_widget", Name: "queue", Op: "create", Config: json.RawMessage(`{"value":"queue"}`)},
	}})))
	return &roleStack{w, &hooked{fakeApplier: w.fake, reads: map[string]int{}}}
}

func (w *roleStack) id(addr core.Address) string {
	w.Helper()
	lookup, _, err := w.l.LastLookup(addr)
	if err != nil {
		w.Fatal(err)
	}
	id, ok := extractID(lookup)
	if !ok {
		w.Fatalf("%s has no id in %s", addr, lookup)
	}
	return id
}

// byHand changes a resource outside ubx.
func (w *roleStack) byHand(id string) { w.edit(id, "value", "by hand") }

func (w *roleStack) edit(id, attr string, value any) {
	var state map[string]any
	w.fake.mu.Lock()
	defer w.fake.mu.Unlock()
	if err := json.Unmarshal(w.fake.resources[id], &state); err != nil {
		w.Error(err)
		return
	}
	state[attr] = value
	b, _ := json.Marshal(state)
	w.fake.resources[id] = b
}

func (w *roleStack) ship(p *core.Proposal) *core.ApplyRecord {
	w.Helper()
	rec, err := Ship(context.Background(), w.l, SingleApplierPool(w.h, nil), p)
	if err != nil {
		w.Fatal(err)
	}
	return rec
}

func resourceIn(t *testing.T, rec *core.ApplyRecord, addr core.Address) *core.ResourceApply {
	t.Helper()
	for _, ra := range rec.Resources {
		if ra.Address == addr {
			return ra
		}
	}
	t.Fatalf("%s is not in the record", addr)
	return nil
}

func outcomes(ra *core.ResourceApply) string {
	var out []string
	for _, r := range ra.Reconciliation {
		out = append(out, r.Outcome)
	}
	return strings.Join(out, " ")
}

func (w *roleStack) wantOutcome(rec *core.ApplyRecord, addr core.Address, state core.ResourceState, want string) *core.ResourceApply {
	w.Helper()
	ra := resourceIn(w.T, rec, addr)
	if st, _ := ra.LastState(); st != state || outcomes(ra) != want {
		b, _ := json.Marshal(ra)
		w.Errorf("%s: %s, %q; want %s, %q\n%s", addr, st, outcomes(ra), state, want, b)
	}
	return ra
}

// wantNothingApplied: rec is a refused first attempt, and no apply call
// reached the provider.
func (w *roleStack) wantNothingApplied(rec *core.ApplyRecord) {
	w.Helper()
	if w.h.applies != 0 {
		w.Errorf("%d apply calls reached the provider", w.h.applies)
	}
	if rec.Summary.Outcome != "failed" || rec.Summary.ResourcesApplied != 0 || int(rec.Summary.ResourcesFailed) != len(rec.Resources) {
		w.Errorf("summary %+v", rec.Summary)
	}
	for _, ra := range rec.Resources {
		if st, _ := ra.LastState(); st != core.ResourcePending || len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "nothing was applied in this attempt") {
			b, _ := json.Marshal(ra)
			w.Errorf("%s does not say nothing was applied: %s", ra.Address, b)
		}
	}
}

func TestShipDestroy_ChangedTargetStopsTheChange(t *testing.T) {
	role, queue := "payments.fake_widget.role (value)", "payments.fake_widget.queue (value)"
	for _, tc := range []struct {
		name    string
		in      resolver.IntentFile
		changed []core.Address
		names   []string
	}{
		{"its dependent is destroyed too", destroyBoth, []core.Address{roleAddr}, []string{role}},
		{"its dependent is modified", destroyRole, []core.Address{roleAddr}, []string{role}},
		{"it has no dependent", destroyAll, []core.Address{queueAddr}, []string{queue}},
		{"two of them", destroyAll, []core.Address{roleAddr, queueAddr}, []string{role, queue}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRoleStack(t)
			p := w.accept(w.resolve(tc.in))
			for _, addr := range tc.changed {
				w.byHand(w.id(addr))
			}
			rec := w.ship(p)
			w.wantNothingApplied(rec)
			for _, addr := range tc.changed {
				ra := w.wantOutcome(rec, addr, core.ResourcePending, OutcomePresentDrifted)
				if ra.Errors[0].Classification != core.ErrorTerminal || !strings.Contains(ra.Errors[0].Message, "`plan` with `reconcile`") {
					t.Errorf("%s: %+v", addr, ra.Errors[0])
				}
			}
			for _, ra := range rec.Resources {
				for _, name := range tc.names {
					if !strings.Contains(ra.Errors[0].Message, name) {
						t.Errorf("%s does not name %s: %s", ra.Address, name, ra.Errors[0].Message)
					}
				}
			}

			// The advice holds: planning again alone is refused again, and
			// once the ledger has what is there now it goes through.
			w.wantNothingApplied(w.ship(w.accept(w.resolve(tc.in))))
			for _, addr := range tc.changed {
				lookup, _, _ := w.l.LastLookup(addr)
				res, err := core.RunScan(context.Background(), w.fake, w.l, core.ScanRequest{Address: addr, CurrentState: lookup})
				if err != nil {
					t.Fatal(err)
				}
				adopt, err := core.GenerateProposal(w.l, "payments", res)
				if err != nil {
					t.Fatal(err)
				}
				w.accept(adopt)
			}
			if rec := w.ship(w.accept(w.resolve(tc.in))); rec.Summary.Outcome != "applied" {
				t.Errorf("planned again: %+v", rec.Summary)
			}
		})
	}
}

// A difference that only appears once a dependent has run is the change's
// own effect. The record says so, and not that the target matched.
func TestShipDestroy_ADependentsEffectIsExcusedAndRecorded(t *testing.T) {
	t.Run("destroyed", func(t *testing.T) {
		w := newRoleStack(t)
		rec := w.ship(w.accept(w.resolve(destroyAll)))
		if rec.Summary.Outcome != "applied" {
			t.Fatalf("%+v", rec.Summary)
		}
		ra := w.wantOutcome(rec, roleAddr, core.ResourceApplied, OutcomePresentDiffersExcused+" destroyed")
		for _, want := range []string{"attachment_count", attAddr.String(), "A change made by someone else since then would look the same"} {
			if !strings.Contains(ra.Reconciliation[0].Detail, want) {
				t.Errorf("detail does not say %q: %s", want, ra.Reconciliation[0].Detail)
			}
		}
		w.wantOutcome(rec, queueAddr, core.ResourceApplied, OutcomePresentMatches+" destroyed")
	})
	t.Run("modified", func(t *testing.T) {
		w := newRoleStack(t)
		role, att := w.id(roleAddr), w.id(attAddr)
		w.h.onApply = func(id string) {
			if id == att {
				w.edit(role, "attachment_count", 0)
			}
		}
		w.wantOutcome(w.ship(w.accept(w.resolve(destroyRole))), roleAddr, core.ResourceApplied, OutcomePresentDiffersExcused+" destroyed")
	})
}

// UBI-426: what only the provider sets is no reason to refuse a destroy or a modify,
// and the record names it.
func TestShip_WhatOnlyTheProviderSets(t *testing.T) {
	w := newRoleStack(t)
	w.h.owned = []string{"uid", "etag"}
	role := w.id(roleAddr)
	modify := w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{{Type: "fake_widget", Name: "role", Op: "modify", Config: json.RawMessage(`{"value":"more"}`)}}}))
	w.edit(role, "etag", "2")
	if rec := w.ship(modify); rec.Summary.Outcome != "applied" {
		t.Fatalf("the modify: %+v", rec)
	}
	destroy := w.accept(w.resolve(destroyBoth))
	w.edit(role, "etag", "3")
	rec := w.ship(destroy)
	ra := resourceIn(t, rec, roleAddr)
	if rec.Summary.Outcome != "applied" {
		t.Fatalf("the destroy: %+v", ra)
	}
	if got := ra.Reconciliation[0].Detail; !strings.Contains(got, "etag") {
		t.Errorf("the record says %q", got)
	}
}

// Another thing under the same name isn't touched, also where this change ran a
// dependent that could explain any other difference.
func TestShip_AnotherOneUnderTheSameName(t *testing.T) {
	anew := func(w *roleStack, role string) {
		w.edit(role, "uid", "2")
		w.edit(role, "etag", "2")
	}
	stack := func(t *testing.T) (*roleStack, string) {
		w := newRoleStack(t)
		w.h.owned = []string{"uid", "etag"}
		return w, w.id(roleAddr)
	}
	refused := func(t *testing.T, w *roleStack, rec *core.ApplyRecord, role string) {
		t.Helper()
		ra := resourceIn(t, rec, roleAddr)
		if outcomes(ra) != OutcomePresentDrifted || w.live(role) != "role" || !strings.Contains(ra.Errors[0].Message, "By its uid this is another one") {
			t.Errorf("%+v", ra)
		}
	}
	t.Run("before the destroy", func(t *testing.T) {
		w, role := stack(t)
		p := w.accept(w.resolve(destroyBoth))
		anew(w, role)
		refused(t, w, w.ship(p), role)
		if w.h.applies != 0 {
			t.Errorf("%d calls", w.h.applies)
		}
	})
	t.Run("while it runs", func(t *testing.T) {
		w, role := stack(t)
		att := w.id(attAddr)
		w.h.onApply = func(id string) {
			if id == att {
				anew(w, role)
			}
		}
		refused(t, w, w.ship(w.accept(w.resolve(destroyBoth))), role)
	})
	t.Run("between two attempts", func(t *testing.T) {
		w, role := stack(t)
		p := w.accept(w.resolve(destroyBoth))
		w.h.applyErr = func(id string) error {
			if id == role {
				return &TerminalError{Err: errors.New("no")}
			}
			return nil
		}
		w.ship(p)
		w.h.applyErr = nil
		anew(w, role)
		refused(t, w, w.ship(p), role)
	})
	t.Run("before a modify", func(t *testing.T) {
		w, role := stack(t)
		p := w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{{Type: "fake_widget", Name: "role", Op: "modify", Config: json.RawMessage(`{"value":"more"}`)}}}))
		anew(w, role)
		ra := resourceIn(t, w.ship(p), roleAddr)
		if w.live(role) != "role" || len(ra.Errors) == 0 || !strings.Contains(ra.Errors[0].Message, "another value for uid") {
			t.Errorf("%+v", ra)
		}
	})
}

// A target that changes after the first check is still refused at its own
// step if nothing this change ran can be the cause.
func TestShipDestroy_ChangedAfterTheFirstCheck(t *testing.T) {
	t.Run("no dependent", func(t *testing.T) {
		w := newRoleStack(t)
		queue := w.id(queueAddr)
		w.h.onRead = func(id string, n int) {
			if id == queue && n == 1 {
				w.byHand(queue)
			}
		}
		rec := w.ship(w.accept(w.resolve(destroyAll)))
		ra := w.wantOutcome(rec, queueAddr, core.ResourcePending, OutcomePresentDrifted)
		if len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "(value), and that changed after this attempt began") {
			t.Errorf("%+v", ra.Errors)
		}
		if w.live(queue) != "by hand" {
			t.Error("the changed queue was destroyed")
		}
	})
	t.Run("its dependent was already gone", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		role := w.id(roleAddr)
		w.fake.deleteState(w.id(attAddr))
		w.h.onRead = func(id string, n int) {
			if id == role && n == 1 {
				w.byHand(role)
			}
		}
		rec := w.ship(p)
		w.wantOutcome(rec, attAddr, core.ResourceApplied, OutcomeAlreadyAbsent)
		w.wantOutcome(rec, roleAddr, core.ResourcePending, OutcomePresentDrifted)
	})
	t.Run("it was not there at the first check", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		role := w.id(roleAddr)
		w.fake.deleteState(role)
		w.h.onApply = func(string) {
			w.fake.setState(role, json.RawMessage(`{"id":"`+role+`","value":"somebody else's"}`))
		}
		w.wantOutcome(w.ship(p), roleAddr, core.ResourcePending, OutcomePresentDrifted)
	})
}

func TestShipDestroy_TargetAlreadyGone(t *testing.T) {
	t.Run("at the first check", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		w.fake.deleteState(w.id(roleAddr))
		rec := w.ship(p)
		w.wantOutcome(rec, attAddr, core.ResourceApplied, OutcomePresentMatches+" destroyed")
		if ra := w.wantOutcome(rec, roleAddr, core.ResourceApplied, OutcomeAlreadyAbsent); ra.Transitions[1].Detail != "already absent before this attempt" {
			t.Errorf("%+v", ra.Transitions)
		}
	})
	t.Run("since the first check", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		role := w.id(roleAddr)
		w.h.onApply = func(string) { w.fake.deleteState(role) }
		if ra := w.wantOutcome(w.ship(p), roleAddr, core.ResourceApplied, OutcomeAlreadyAbsent); !strings.Contains(ra.Reconciliation[0].Detail, "was there when this attempt began") {
			t.Errorf("%+v", ra.Reconciliation)
		}
	})
}

type brokenPool struct{ err error }

func (b brokenPool) Get(context.Context, string, string) (Applier, json.RawMessage, error) {
	return nil, nil, b.err
}

func TestShipDestroy_UnreadableTargetStopsTheChange(t *testing.T) {
	check := func(t *testing.T, w *roleStack, rec *core.ApplyRecord, p *core.Proposal, want string) {
		t.Helper()
		w.wantNothingApplied(rec)
		role := resourceIn(t, rec, roleAddr)
		if !strings.Contains(role.Errors[0].Message, want) || !strings.Contains(role.Errors[0].Message, roleAddr.String()) {
			t.Errorf("%s", role.Errors[0].Message)
		}
		for _, ra := range rec.Resources {
			if ra.Errors[0].Classification != core.ErrorRetryable {
				t.Errorf("%s is not retryable: %+v", ra.Address, ra.Errors)
			}
		}
		w.h.readErr = nil
		if rec := w.ship(p); rec.Summary.Outcome != "applied" {
			t.Errorf("retried: %+v", rec.Summary)
		}
	}
	t.Run("the read fails", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyAll))
		role := w.id(roleAddr)
		w.h.readErr = func(id string) error {
			if id == role {
				return errors.New("throttled")
			}
			return nil
		}
		check(t, w, w.ship(p), p, "throttled")
	})
	t.Run("the provider does not start", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyAll))
		rec, err := Ship(context.Background(), w.l, brokenPool{errors.New("no such binary")}, p)
		if err != nil {
			t.Fatal(err)
		}
		check(t, w, rec, p, "no such binary")
	})
}

func TestShipDestroy_ResumedChange(t *testing.T) {
	// interrupted runs a first attempt that destroys the attachment and
	// then fails to destroy the role.
	interrupted := func(t *testing.T) (*roleStack, *core.Proposal, string, string) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		role, att := w.id(roleAddr), w.id(attAddr)
		w.h.applyErr = func(id string) error {
			if id == role {
				return errors.New("throttled")
			}
			return nil
		}
		rec := w.ship(p)
		w.wantOutcome(rec, attAddr, core.ResourceApplied, OutcomePresentMatches+" destroyed")
		w.wantOutcome(rec, roleAddr, core.ResourceFailed, OutcomePresentDiffersExcused+" failed")
		w.h.applyErr = nil
		w.h.reads = map[string]int{}
		return w, p, role, att
	}
	t.Run("the dependent went in an earlier attempt", func(t *testing.T) {
		w, p, _, att := interrupted(t)
		rec := w.ship(p)
		ra := w.wantOutcome(rec, roleAddr, core.ResourceApplied, OutcomePresentDiffersExcused+" destroyed")
		if d := ra.Reconciliation[0].Detail; !strings.Contains(d, "An earlier attempt ran "+attAddr.String()) || !strings.Contains(d, "someone else since then would look the same") {
			t.Error(d)
		}
		if n := w.h.reads[att]; n != 0 {
			t.Errorf("the destroyed attachment was read %d times", n)
		}
	})
	// This is the case that cannot be told apart. The record names the
	// attribute, so whoever reads it can.
	t.Run("changed by hand between the attempts", func(t *testing.T) {
		w, p, role, _ := interrupted(t)
		w.byHand(role)
		ra := w.wantOutcome(w.ship(p), roleAddr, core.ResourceApplied, OutcomePresentDiffersExcused+" destroyed")
		if !strings.Contains(ra.Reconciliation[0].Detail, "attachment_count, value") {
			t.Error(ra.Reconciliation[0].Detail)
		}
	})
	t.Run("the dependent's destroy never landed", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		w.h.applyErr = func(string) error { return errors.New("throttled") }
		w.wantOutcome(w.ship(p), attAddr, core.ResourceFailed, OutcomePresentMatches+" failed")
		w.h.applyErr, w.h.applies = nil, 0
		w.byHand(w.id(roleAddr))
		w.wantNothingApplied(w.ship(p))
	})
	// The process died while the attachment was being destroyed, which did
	// land. The attempt that finds that out must not blame the role, and
	// one that stops at the first check must leave it to be found out.
	t.Run("the dependent is unresolved", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyAll))
		rec, err := w.l.BeginApply(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		died := &core.ResourceApply{Address: attAddr, Reconciliation: []core.ReconciliationAttempt{{At: nowRFC3339(), Outcome: OutcomePresentMatches}}}
		recordTransition(context.Background(), died, core.ResourcePending, "")
		recordTransition(context.Background(), died, core.ResourceInFlight, "")
		rec.Resources = append(rec.Resources, died)
		if err := w.l.SaveApplyProgress(rec); err != nil {
			t.Fatal(err)
		}
		att, queue := w.id(attAddr), w.id(queueAddr)
		w.fake.deleteState(att)
		w.edit(w.id(roleAddr), "attachment_count", 0)

		w.byHand(queue)
		stopped := w.ship(p)
		w.wantOutcome(stopped, attAddr, core.ResourceStillUnknown, "")
		w.wantOutcome(stopped, queueAddr, core.ResourcePending, OutcomePresentDrifted)
		if w.h.applies != 0 || w.h.reads[att] != 0 || stopped.Summary.ResourcesStillUnknown != 1 {
			t.Errorf("%d applies, attachment read %d times, %+v", w.h.applies, w.h.reads[att], stopped.Summary)
		}

		w.edit(queue, "value", "queue")
		rec = w.ship(p)
		w.wantOutcome(rec, attAddr, core.ResourceApplied, "destroyed")
		w.wantOutcome(rec, roleAddr, core.ResourceApplied, OutcomePresentDiffersExcused+" destroyed")
		if w.h.applies != 2 {
			t.Errorf("%d applies, want the role's and the queue's", w.h.applies)
		}
	})
	// The role was being destroyed, after an excused difference, when the
	// process died.
	t.Run("the target is unresolved", func(t *testing.T) {
		w := newRoleStack(t)
		p := w.accept(w.resolve(destroyBoth))
		rec, err := w.l.BeginApply(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for addr, outcome := range map[core.Address]string{attAddr: "destroyed", roleAddr: OutcomePresentDiffersExcused} {
			ra := &core.ResourceApply{Address: addr, Reconciliation: []core.ReconciliationAttempt{{At: nowRFC3339(), Outcome: outcome}}}
			recordTransition(context.Background(), ra, core.ResourceInFlight, "")
			if addr == attAddr {
				recordTransition(context.Background(), ra, core.ResourceApplied, "")
			}
			rec.Resources = append(rec.Resources, ra)
			w.fake.deleteState(w.id(addr))
		}
		if err := w.l.SaveApplyProgress(rec); err != nil {
			t.Fatal(err)
		}
		w.wantOutcome(w.ship(p), roleAddr, core.ResourceApplied, "destroyed")
		if w.h.applies != 0 {
			t.Errorf("%d apply calls", w.h.applies)
		}
	})
}

func TestNameAttributes(t *testing.T) {
	many := strings.Split("a b c d e f g h i j k l", " ")
	for want, in := range map[string][]string{
		"its state": nil,
		"a, b":      {"a", "b"},
		"a, b, c, d, e, f, g, h, i, j and 2 more": many,
	} {
		if got := nameAttributes(in); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
	got := attributePaths(map[string]json.RawMessage{"b": nil, "a": nil}, map[string]json.RawMessage{"c": nil, "a": nil})
	if !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("%v", got)
	}
}
