package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// What the next attempt makes of an apply that was interrupted, or whose
// result was never learned (UBI-350).

func fastReadBacks(t *testing.T) {
	t.Helper()
	schedule, interval := eventualConsistencyBackoffSchedule, reconcileRetryInterval
	eventualConsistencyBackoffSchedule = []time.Duration{0, 0, 0}
	reconcileRetryInterval = 0
	t.Cleanup(func() { eventualConsistencyBackoffSchedule, reconcileRetryInterval = schedule, interval })
}

// downPool is a pool whose provider does not start while down.
type downPool struct {
	ApplierPool
	down bool
}

func (p *downPool) Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error) {
	if p.down {
		return nil, nil, errors.New("the provider did not start")
	}
	return p.ApplierPool.Get(ctx, source, version)
}

// oneChange is a change to one widget. widget b is there before it.
type oneChange struct {
	*roleStack
	addr core.Address
	p    *core.Proposal
	pool *downPool
}

func newOneChange(t *testing.T, op string) *oneChange {
	t.Helper()
	fastReadBacks(t)
	w := &sharedAddress{t, core.Open(t.TempDir()), newFakeApplier()}
	c := &oneChange{addr: core.Address{Stack: "payments", Type: "fake_widget", Name: "b"},
		roleStack: &roleStack{w, &hooked{fakeApplier: w.fake, reads: map[string]int{}}}}
	c.pool = &downPool{ApplierPool: SingleApplierPool(c.h, nil)}
	b := func(op, value string) resolver.IntentFile {
		return resolver.IntentFile{Resources: []resolver.ResourceIntent{{Type: "fake_widget", Name: "b", Op: op, Config: json.RawMessage(`{"value":"` + value + `"}`)}}}
	}
	in := b("create", "one")
	if op != "create" {
		w.applies(w.accept(w.resolve(in)))
		in = b("modify", "two")
	}
	if op == "destroy" {
		in = resolver.IntentFile{Destroys: []string{c.addr.String()}}
	}
	c.p = w.accept(w.resolve(in))
	return c
}

func (c *oneChange) ship(opts ...ShipOption) *core.ResourceApply {
	c.Helper()
	rec, err := Ship(context.Background(), c.l, c.pool, "", c.p, opts...)
	if err != nil {
		c.Fatal(err)
	}
	return resourceIn(c.T, rec, c.addr)
}

// refused applies c, which has a create whose result is unknown. Nothing may
// be recorded or asked for.
func (c *oneChange) refused() {
	c.Helper()
	attempts, err := c.l.ApplyAttempts(c.p.ID)
	if err != nil {
		c.Fatal(err)
	}
	calls := c.h.applies
	if _, err := Ship(context.Background(), c.l, c.pool, "", c.p); !errors.Is(err, ErrCreateResultUnknown) || !strings.Contains(err.Error(), c.addr.String()) {
		c.Errorf("got %v, want ErrCreateResultUnknown", err)
	}
	if after, err := c.l.ApplyAttempts(c.p.ID); err != nil || len(after) != len(attempts) || c.h.applies != calls {
		c.Errorf("%d attempts, was %d; %d calls, was %d; %v", len(after), len(attempts), c.h.applies, calls, err)
	}
}

func (c *oneChange) wants(ra *core.ResourceApply, state core.ResourceState, readBacks string) {
	c.Helper()
	if st, _ := ra.LastState(); st != state || outcomes(ra) != readBacks {
		b, _ := json.Marshal(ra)
		c.Errorf("%s, %q; want %s, %q\n%s", st, outcomes(ra), state, readBacks, b)
	}
}

// interrupted leaves the record of an attempt that died after it asked the
// provider for the change, which went through.
func (c *oneChange) interrupted() {
	c.Helper()
	rec, err := c.l.BeginApply(c.p.ID)
	if err != nil {
		c.Fatal(err)
	}
	ra := &core.ResourceApply{Address: c.addr}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	if len(c.p.Delta.Destroys) > 0 {
		ra.Reconciliation = []core.ReconciliationAttempt{{At: nowRFC3339(), Outcome: OutcomePresentMatches}}
	}
	recordTransition(context.Background(), ra, core.ResourceInFlight, "")
	if err := c.l.SaveApplyProgress(rec); err != nil {
		c.Fatal(err)
	}
	switch {
	case len(c.p.Delta.Destroys) > 0:
		c.fake.deleteState(c.id(c.addr))
	case len(c.p.Delta.Modifies) > 0:
		c.edit(c.id(c.addr), "value", "two")
	default:
		c.fake.setState("created-by-the-first-call", json.RawMessage(`{"id":"created-by-the-first-call","value":"one"}`))
	}
}

// TestShip_UnresolvedSurvivesAnAttemptThatCannotLook: the provider does not
// start in the attempt after one that was interrupted. The attempt after
// that still finds out what became of the first call, or, for a create, is
// refused. "as recorded before" is the record such an attempt left before
// UBI-350.
func TestShip_UnresolvedSurvivesAnAttemptThatCannotLook(t *testing.T) {
	for _, op := range []string{"destroy", "modify", "create"} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, as recorded before: %v", op, before), func(t *testing.T) {
				c := newOneChange(t, op)
				c.interrupted()
				if before {
					rec, err := c.l.BeginApply(c.p.ID)
					if err != nil {
						t.Fatal(err)
					}
					ra := &core.ResourceApply{Address: c.addr}
					recordTransition(context.Background(), ra, core.ResourcePending, "")
					recordError(context.Background(), ra, "provider unavailable: it did not start", core.ErrorTerminal)
					rec.Resources = append(rec.Resources, ra)
					if _, err := sealOutcome(c.l, rec, nowRFC3339(), 0, 1, 0, false); err != nil {
						t.Fatal(err)
					}
				} else {
					c.pool.down = true
					ra := c.ship(CreateAgain(c.addr))
					c.wants(ra, core.ResourceStillUnknown, "")
					if len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "the provider did not start") {
						t.Errorf("errors %+v", ra.Errors)
					}
					c.pool.down = false
				}

				switch op {
				case "destroy":
					c.wants(c.ship(), core.ResourceApplied, OutcomeDestroyed)
				case "modify":
					c.wants(c.ship(), core.ResourceApplied, "applied")
				case "create":
					c.refused()
				}
				if c.h.applies != 0 {
					t.Errorf("%d more calls to change it", c.h.applies)
				}
			})
		}
	}
}

// TestShipDestroy_GoneAfterTheReadBacksRanOut: no read-back of a destroy got
// an answer. A later attempt that finds the resource gone finishes it.
func TestShipDestroy_GoneAfterTheReadBacksRanOut(t *testing.T) {
	for name, tt := range map[string]struct {
		answer error
		want   string
	}{
		"the provider gave no answer":  {context.DeadlineExceeded, OutcomeGoneCauseUnknown},
		"the provider said it is gone": {nil, OutcomeDestroyed},
	} {
		t.Run(name, func(t *testing.T) {
			c := newOneChange(t, "destroy")
			if tt.answer != nil {
				c.fake.scriptDestroyOutcome(c.id(c.addr), tt.answer, true)
			}
			noAnswer := errors.New("throttled")
			c.h.onApply = func(string) { c.h.readErr = func(string) error { return noAnswer } }
			c.wants(c.ship(), core.ResourceStillUnknown, OutcomePresentMatches+" inconclusive inconclusive inconclusive")
			c.wants(c.ship(), core.ResourceStillUnknown, "inconclusive inconclusive inconclusive")
			c.h.readErr = nil
			ra := c.ship()
			c.wants(ra, core.ResourceApplied, tt.want)
			if _, err := Ship(context.Background(), c.l, c.pool, "", c.p); !errors.Is(err, ErrAlreadyApplied) {
				t.Errorf("the change is not finished: %v", err)
			}
			if c.h.applies != 1 {
				t.Errorf("%d destroy calls", c.h.applies)
			}
		})
	}
}

// TestShipDestroy_GoneAfterItSeemedNotToLand: a read-back found the resource
// still there, and it went later. It was not gone before ubx asked.
func TestShipDestroy_GoneAfterItSeemedNotToLand(t *testing.T) {
	c := newOneChange(t, "destroy")
	c.fake.scriptDestroyOutcome(c.id(c.addr), context.DeadlineExceeded, false)
	c.wants(c.ship(), core.ResourceFailed, OutcomePresentMatches+" failed")
	c.fake.deleteState(c.id(c.addr))
	c.wants(c.ship(), core.ResourceApplied, OutcomeGoneCauseUnknown)
}

// TestShip_UnknownCreateNeedsAPerson: a create that may have gone through is
// not repeated until somebody has looked (UBI-353), whether the attempt
// died or the provider gave no answer. Naming another resource is not
// enough.
func TestShip_UnknownCreateNeedsAPerson(t *testing.T) {
	for _, died := range []bool{true, false} {
		c := newOneChange(t, "create")
		if died {
			c.interrupted()
			c.fake.deleteState("created-by-the-first-call")
		} else {
			c.h.applyErr = func(string) error { return errors.New("no answer") }
			c.wants(c.ship(), core.ResourceUnknownPostTimeout, "")
			c.h.applyErr = nil
		}
		c.refused()
		other := c.addr
		other.Name = "c"
		if _, err := Ship(context.Background(), c.l, c.pool, "", c.p, CreateAgain(other)); !errors.Is(err, ErrCreateResultUnknown) {
			t.Errorf("another resource was named: %v", err)
		}
		c.wants(c.ship(CreateAgain(c.addr)), core.ResourceApplied, "")
		if len(c.fake.resources) != 1 {
			t.Errorf("%d there", len(c.fake.resources))
		}
	}
}

// TestShip_LaterReadThatMatchesNeitherIsForAPerson: a change whose result
// was never learned reads back as neither the old value nor the new one. The
// attempt that asked leaves it open, because the provider may still be busy.
// A later one says that a person has to look, and so the change ends.
func TestShip_LaterReadThatMatchesNeitherIsForAPerson(t *testing.T) {
	before := strings.Repeat("inconclusive ", maxReconcileAttempts-1)
	for name, unlearned := range map[string]func(c *oneChange){
		"the attempt died": func(c *oneChange) {
			c.interrupted()
			c.edit(c.id(c.addr), "value", "three")
		},
		"the provider gave no answer": func(c *oneChange) {
			c.h.applyErr = func(string) error { return errors.New("no answer") }
			c.fake.setState(c.id(c.addr), c.fake.resources[c.id(c.addr)])
			c.h.onRead = func(id string, n int) {
				if n == 1 { // after the read that checks that nothing has moved
					return
				}
				c.fake.setState(id, json.RawMessage(`{"id":"`+id+`","value":"three"}`))
			}
			c.wants(c.ship(), core.ResourceStillUnknown, before+"inconclusive")
			c.h.applyErr = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newOneChange(t, "modify")
			c.h.reads = map[string]int{}
			unlearned(c)
			calls := c.h.applies

			// A read that fails says nothing about the value.
			c.h.readErr = func(string) error { return errors.New("throttled") }
			c.wants(c.ship(), core.ResourceStillUnknown, before+"inconclusive")
			c.h.readErr = nil

			ra := c.ship()
			c.wants(ra, core.ResourceFailed, before+OutcomeNeither)
			if n := len(ra.Errors); n != 1 || !strings.Contains(ra.Errors[0].Message, "asked for: value.") || strings.Contains(ra.Errors[0].Message, "three") || ra.Errors[0].Classification != core.ErrorTerminal {
				t.Errorf("%+v", ra.Errors)
			}
			// It looks no further, and does not overwrite what is there.
			ra = c.ship()
			if len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, core.ErrStaleObservation.Error()) || len(ra.Reconciliation) != 0 || c.h.applies != calls {
				t.Errorf("the attempt after that: %+v, %d more calls to change it", ra, c.h.applies-calls)
			}
		})
	}
}

// TestShip_WhatCannotBeSentIsFailed: a change ubx could not send is failed,
// whether that is found before in_flight or by the call itself. It is not
// looked up, and the next attempt makes it. Any other error from the call
// leaves the result to be found out.
func TestShip_WhatCannotBeSentIsFailed(t *testing.T) {
	wrongType := errors.New(`encode planned state: attribute "value": string required`)
	for _, op := range []string{"create", "modify", "destroy"} {
		before := map[string]string{"destroy": OutcomePresentMatches}[op]
		for _, early := range []bool{true, false} {
			if early && op == "destroy" {
				continue // planning a destroy sends the same values, and stops there
			}
			t.Run(fmt.Sprintf("%s, before in_flight: %v", op, early), func(t *testing.T) {
				c := newOneChange(t, op)
				c.h.reads = map[string]int{}
				if early {
					c.fake.unsendable = wrongType
				} else {
					c.h.applyErr = func(string) error { return &NotSentError{wrongType} }
				}
				ra := c.ship()
				c.wants(ra, core.ResourceFailed, before)
				var asked bool
				for _, tr := range ra.Transitions {
					asked = asked || tr.State == core.ResourceInFlight
				}
				if asked == early || len(ra.Errors) != 1 || ra.Errors[0].Message != wrongType.Error() || ra.Errors[0].Classification != core.ErrorTerminal {
					t.Errorf("%+v", ra)
				}
				c.fake.unsendable, c.h.applyErr = nil, nil
				if st, _ := c.ship().LastState(); st != core.ResourceApplied {
					t.Errorf("the next attempt: %s", st)
				}
			})
		}
	}
	t.Run("an error from the call", func(t *testing.T) {
		c := newOneChange(t, "create")
		c.h.applyErr = func(string) error { return wrongType }
		c.wants(c.ship(), core.ResourceUnknownPostTimeout, "")
	})
	t.Run("stopped before the call", func(t *testing.T) {
		c := newOneChange(t, "create")
		c.fake.unsendable = &NotSentError{context.Canceled}
		if ra := c.ship(); ra.Errors[0].Classification != core.ErrorRetryable {
			t.Errorf("%+v", ra.Errors)
		}
	})
	// The first create may have gone through, whatever stops the second.
	t.Run("after a create whose result is unknown", func(t *testing.T) {
		for _, early := range []bool{true, false} {
			c := newOneChange(t, "create")
			c.h.applyErr = func(string) error { return errors.New("no answer") }
			c.wants(c.ship(), core.ResourceUnknownPostTimeout, "")
			c.h.applyErr = func(string) error { return &NotSentError{wrongType} }
			if early {
				c.fake.unsendable = wrongType
			}
			c.wants(c.ship(CreateAgain(c.addr)), core.ResourceStillUnknown, "")
			c.refused()
		}
	})
}

// TestShip_RetryThatWasNotSentProvesNothing: a create that waits for what it
// depends on is retried within the attempt. The first call did reach the
// provider, so a retry that could not be sent does not make it failed.
func TestShip_RetryThatWasNotSentProvesNothing(t *testing.T) {
	fastReadBacks(t)
	l, fake := core.Open(t.TempDir()), newFakeApplier()
	role := core.Address{Stack: "payments", Type: "fake_widget", Name: "role"}
	att := core.Address{Stack: "payments", Type: "fake_widget", Name: "att"}
	p := acceptChange(t, l, "payments", []json.RawMessage{
		changeCreateJSON(t, role, `{"value":"role"}`),
		changeCreateJSON(t, att, `{"value":"att"}`, role.String()),
	})
	fake.scriptCreateFailure("att", &TerminalError{errors.New("role cannot be found")})
	fake.scriptCreateFailure("att", &NotSentError{context.Canceled})
	rec, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := resourceIn(t, rec, att).LastState(); st != core.ResourceUnknownPostTimeout {
		t.Errorf("%s, want unknown_post_timeout", st)
	}
}

// TestShipDestroy_GoneNeedsNoBudget: the budget for destroy calls is spent,
// and the resource is gone. There is nothing left to call for.
func TestShipDestroy_GoneNeedsNoBudget(t *testing.T) {
	c := newOneChange(t, "destroy")
	for i := 0; i < maxApplyAttemptsPerResource; i++ {
		c.fake.scriptDestroyOutcome(c.id(c.addr), context.DeadlineExceeded, false)
		c.wants(c.ship(), core.ResourceFailed, OutcomePresentMatches+" failed")
	}
	if ra := c.ship(); len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "retry budget exhausted") || c.h.applies != maxApplyAttemptsPerResource {
		t.Errorf("%d destroy calls, %+v", c.h.applies, ra)
	}
	c.fake.deleteState(c.id(c.addr))
	c.wants(c.ship(), core.ResourceApplied, OutcomeGoneCauseUnknown)
}

// TestShipDestroy_ClaimBelongsToItsOwnCall: the provider said that one
// destroy worked, and it had not. That says nothing about a later call that
// was interrupted.
func TestShipDestroy_ClaimBelongsToItsOwnCall(t *testing.T) {
	c := newOneChange(t, "destroy")
	c.fake.scriptLyingDestroy(c.id(c.addr))
	c.wants(c.ship(), core.ResourceFailed, OutcomePresentMatches+" inconclusive inconclusive provider_reported_success_but_present")
	id := c.id(c.addr)
	state := c.fake.resources[id]
	c.interrupted()
	c.fake.setState(id, state)
	c.wants(c.ship(), core.ResourceFailed, "failed")
}

// tape is a store that keeps apply records in memory. wrote sees each one
// just before and just after it is written.
type tape struct {
	core.LedgerStore
	mu      sync.Mutex
	applies map[string]map[int64][]byte
	wrote   func()
}

func (s *tape) WriteApply(_ context.Context, id string, attempt int64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wrote != nil {
		s.wrote()
	}
	if s.applies[id] == nil {
		s.applies[id] = map[int64][]byte{}
	}
	s.applies[id][attempt] = data
	if s.wrote != nil {
		s.wrote()
	}
	return nil
}

func (s *tape) ReadApply(_ context.Context, id string, attempt int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applies[id][attempt], nil
}

func (s *tape) ListApplyAttempts(_ context.Context, id string) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.applies[id])), nil
}

func (s *tape) copyApplies() map[string]map[int64][]byte {
	out := map[string]map[int64][]byte{}
	for id, attempts := range s.applies {
		out[id] = maps.Clone(attempts)
	}
	return out
}

// TestShip_AnyCrashCanBeResolved applies a change to two widgets, and keeps
// what the ledger and the provider held just before and just after every
// write to the apply record. A process that dies leaves one of those. From
// each, applying again has to end with the change made, and with a record
// that says no more than ubx can know. No attempt changes the record of
// another. A create that was interrupted needs a person, who looks at the
// provider: what is there has to be adopted, and what is not is created.
func TestShip_AnyCrashCanBeResolved(t *testing.T) {
	widgets := []string{"b", "c"}
	each := func(op string) (in resolver.IntentFile) {
		for _, name := range widgets {
			if op == "destroy" {
				in.Destroys = append(in.Destroys, "payments.fake_widget."+name)
				continue
			}
			value := map[string]string{"create": name, "modify": name + " changed"}[op]
			in.Resources = append(in.Resources, resolver.ResourceIntent{Type: "fake_widget", Name: name, Op: op, Config: json.RawMessage(`{"value":"` + value + `"}`)})
		}
		return in
	}
	for _, op := range []string{"create", "modify", "destroy"} {
		t.Run(op, func(t *testing.T) {
			fastReadBacks(t)
			bucket := memblob.OpenBucket(nil)
			t.Cleanup(func() { bucket.Close() })
			store := &tape{LedgerStore: ledgerstore.New(bucket), applies: map[string]map[int64][]byte{}}
			w := &sharedAddress{t, core.OpenStore(store), newFakeApplier()}
			if op != "create" {
				w.applies(w.accept(w.resolve(each("create"))))
			}
			p := w.accept(w.resolve(each(op)))

			type crash struct {
				applies map[string]map[int64][]byte
				there   map[string]json.RawMessage
			}
			var crashes []crash
			store.wrote = func() {
				w.fake.mu.Lock()
				defer w.fake.mu.Unlock()
				crashes = append(crashes, crash{store.copyApplies(), maps.Clone(w.fake.resources)})
			}
			w.applies(p)
			store.wrote = nil
			if len(crashes) < 10 {
				t.Fatalf("only %d places to die", len(crashes))
			}

			for i, at := range crashes {
				fake := newFakeApplier()
				fake.createCounter, fake.resources = 100, maps.Clone(at.there)
				applies := (&tape{applies: at.applies}).copyApplies()
				l := core.OpenStore(&tape{LedgerStore: store.LedgerStore, applies: applies})
				// What the record left of each widget at the moment of death.
				left := map[string]core.ResourceState{}
				if first := at.applies[p.ID][1]; first != nil {
					var rec core.ApplyRecord
					if err := json.Unmarshal(first, &rec); err != nil {
						t.Fatal(err)
					}
					for _, ra := range rec.Resources {
						left[ra.Address.Name], _ = ra.LastState()
					}
				}
				done, adopt := false, false
				var notThere []core.Address
				for attempt := 0; attempt < 4 && !done; attempt++ {
					rec, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p, CreateAgain(notThere...))
					if done = errors.Is(err, ErrAlreadyApplied); done {
						break
					}
					interrupted := false
					for _, st := range left {
						interrupted = interrupted || st == core.ResourceInFlight
					}
					if op == "create" && attempt == 0 && interrupted != errors.Is(err, ErrCreateResultUnknown) {
						t.Errorf("crash %d: left as %v, and the next attempt says %v", i, left, err)
					}
					if errors.Is(err, ErrCreateResultUnknown) {
						attempts, err := l.ApplyAttempts(p.ID)
						if err != nil {
							t.Fatal(err)
						}
						for _, addr := range core.UnknownCreates(p, attempts) {
							there := false
							for _, raw := range fake.resources {
								there = there || strings.Contains(string(raw), `"value":"`+addr.Name+`"`)
							}
							if adopt = adopt || there; !there {
								notThere = append(notThere, addr)
							}
						}
						if adopt {
							break
						}
						continue
					}
					if err != nil {
						t.Fatalf("crash %d: %v", i, err)
					}
					for _, ra := range rec.Resources {
						st, _ := ra.LastState()
						name := ra.Address.Name
						switch {
						case op == "destroy" && strings.Contains(outcomes(ra), OutcomeAlreadyAbsent):
							t.Errorf("crash %d: %s is recorded as gone before ubx tried", i, name)
						case op == "create" && st != core.ResourceApplied:
							t.Errorf("crash %d: creating %s ended as %s", i, name, st)
						}
					}
				}
				if op == "create" && len(fake.resources) > len(widgets) {
					t.Errorf("crash %d: created twice: %v", i, fake.resources)
				}
				if adopt {
					continue
				}
				if !done {
					t.Errorf("crash %d: never finished", i)
				}
				values := map[string]bool{}
				for _, raw := range fake.resources {
					var s struct{ Value string }
					if err := json.Unmarshal(raw, &s); err != nil {
						t.Fatal(err)
					}
					values[s.Value] = true
				}
				want := map[string]map[string]bool{"create": {"b": true, "c": true}, "modify": {"b changed": true, "c changed": true}, "destroy": {}}[op]
				if !maps.Equal(values, want) {
					t.Errorf("crash %d: the provider holds %v", i, values)
				}
				for id, attempts := range at.applies {
					for n, data := range attempts {
						if !bytes.Equal(applies[id][n], data) {
							t.Errorf("crash %d: a later attempt changed the record of attempt %d", i, n)
						}
					}
				}
			}
		})
	}
}
