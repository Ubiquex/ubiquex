package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestVerifyPlan_ChangedSince: a modify, a destroy or a revert is refused if
// another proposal has changed the resource since it was planned, although
// the resource looks as it did then, and the refusal names the last one
// that did (UBI-353). core/executor's TestShip_ApprovedInOneOrder... and
// TestShip_EveryOrderOfAFewChanges show that this is enough.
func TestVerifyPlan_ChangedSince(t *testing.T) {
	a, b := Address{Stack: "payments", Type: "fake_widget", Name: "a"}, Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	const state = `{"id":"1"}`
	modify := func(t *testing.T, l *Ledger, addr Address) *Proposal {
		return acceptForTest(t, l, planOn(t, l, KindChange, addr, false, nil))
	}
	destroyed := func(t *testing.T, l *Ledger) *Proposal {
		p := acceptForTest(t, l, planOn(t, l, KindChange, a, true, nil))
		applyWithLookupForTest(t, l, p.ID, a, "")
		return p
	}
	attempt := func(t *testing.T, l *Ledger, p *Proposal, states ...ResourceState) {
		rec, err := l.BeginApply(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		ra := &ResourceApply{Address: a}
		for _, st := range states {
			ra.Transitions = append(ra.Transitions, Transition{State: st})
		}
		rec.Resources = append(rec.Resources, ra)
		if err := l.SaveApplyProgress(rec); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		since func(t *testing.T, l *Ledger) *Proposal // nil if nothing changed a
		says  string
	}{
		"an applied modify": {func(t *testing.T, l *Ledger) *Proposal {
			p := modify(t, l, a)
			attempt(t, l, p, ResourcePending, ResourceInFlight, ResourceApplied)
			return p
		}, "has modified it"},
		"an applied destroy": {destroyed, "has destroyed it"},
		"destroyed and created again": {func(t *testing.T, l *Ledger) *Proposal {
			destroyed(t, l)
			p := inputForTest(t, l, KindChange, "2026-12-26T00:00:00Z", widgetDelta([]string{"a"}, nil, nil))
			p.BlastRadius.Creates = 1
			p = acceptForTest(t, l, p)
			applyWithLookupForTest(t, l, p.ID, a, state)
			return p
		}, "has created it"},
		"destroyed and adopted again": {func(t *testing.T, l *Ledger) *Proposal {
			destroyed(t, l)
			adoptForTest(t, l, a, json.RawMessage(state))
			chain, err := l.Chain()
			if err != nil {
				t.Fatal(err)
			}
			return chain[len(chain)-1]
		}, "has adopted it"},
		"a drift that was adopted": {func(t *testing.T, l *Ledger) *Proposal {
			return acceptForTest(t, l, planOn(t, l, KindDriftAdopt, a, false, nil))
		}, "has recorded a drift of it"},
		"a drift that was reverted": {func(t *testing.T, l *Ledger) *Proposal {
			p := acceptForTest(t, l, planOn(t, l, KindDriftRevert, a, false, nil))
			attempt(t, l, p, ResourcePending, ResourceInFlight, ResourceApplied)
			return p
		}, "has modified it"},
		"a modify whose result is unknown": {func(t *testing.T, l *Ledger) *Proposal {
			p := modify(t, l, a)
			attempt(t, l, p, ResourcePending, ResourceInFlight, ResourceUnknownPostTimeout, ResourceStillUnknown)
			attempt(t, l, p, ResourcePending) // could not look into it
			return p
		}, "may have modified it"},
		"one that is known, then one that is not": {func(t *testing.T, l *Ledger) *Proposal {
			known, unknown := modify(t, l, a), modify(t, l, a)
			attempt(t, l, unknown, ResourcePending, ResourceInFlight)
			attempt(t, l, known, ResourcePending, ResourceInFlight, ResourceApplied)
			return known
		}, "has modified it"},

		"nothing": {func(*testing.T, *Ledger) *Proposal { return nil }, ""},
		"one that was only approved": {func(t *testing.T, l *Ledger) *Proposal {
			modify(t, l, a)
			return nil
		}, ""},
		"a revert that nobody applied": {func(t *testing.T, l *Ledger) *Proposal {
			acceptForTest(t, l, planOn(t, l, KindDriftRevert, a, false, nil))
			return nil
		}, ""},
		"one that failed": {func(t *testing.T, l *Ledger) *Proposal {
			attempt(t, l, modify(t, l, a), ResourcePending, ResourceInFlight, ResourceFailed)
			return nil
		}, ""},
		"a change to another resource": {func(t *testing.T, l *Ledger) *Proposal {
			acceptForTest(t, l, planOn(t, l, KindDriftAdopt, b, false, nil))
			return nil
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			l := Open(t.TempDir())
			adoptForTest(t, l, a, json.RawMessage(state))
			adoptForTest(t, l, b, json.RawMessage(`{"id":"2"}`))
			older := map[string]*Proposal{
				"a modify":  modify(t, l, a),
				"a destroy": acceptForTest(t, l, planOn(t, l, KindChange, a, true, nil)),
			}
			by := tt.since(t, l)
			for what, p := range older {
				err := l.VerifyPlan(p, nil)
				if by == nil {
					if err != nil {
						t.Errorf("%s: %v", what, err)
					}
					continue
				}
				want := "proposal " + by.ID + " " + tt.says + " since this change was planned"
				if !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "Plan the change again") {
					t.Errorf("%s: %v\nwant %q", what, err, want)
				}
			}
			if by != nil && by.Kind == KindChange {
				if err := l.VerifyPlan(by, nil); err != nil && !strings.Contains(tt.says, "may have") {
					t.Errorf("the change that did it: %v", err)
				}
			}

			// A revert is planned on its own acceptance's parent like the rest.
			l = Open(t.TempDir())
			adoptForTest(t, l, a, json.RawMessage(state))
			adoptForTest(t, l, b, json.RawMessage(`{"id":"2"}`))
			revert := acceptForTest(t, l, planOn(t, l, KindDriftRevert, a, false, nil))
			by = tt.since(t, l)
			if err := l.VerifyPlan(revert, nil); (by != nil) != errors.Is(err, ErrDisagreesWithLedger) || by != nil && !strings.Contains(err.Error(), by.ID) {
				t.Errorf("a revert: %v", err)
			}
		})
	}
}
