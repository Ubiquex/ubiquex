package core

import (
	"encoding/json"
	"testing"
)

// UBI-349: the proposal Fleet and Addresses name for a resource is the last
// one that took effect on it. One that was approved and not applied, or
// whose apply failed or was refused, is not it: a destroy that was refused
// is no reason to call the resource changed.
func TestFleet_NamesTheLastProposalThatTookEffect(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "w"}
	state := json.RawMessage(`{"id":"w","note":"old"}`)
	note := func(v string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"note": json.RawMessage(`"` + v + `"`)}
	}
	drift := func(kind ProposalKind) *Proposal {
		return acceptForTest(t, l, inputForTest(t, l, kind, "2026-12-26T00:00:00Z",
			Delta{Modifies: []Modification{{Target: addr, Before: note("a"), After: note("b")}}},
			ResolutionInput{Kind: "live_state", Resource: addr.String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"w"}`)}))
	}

	var last string
	for _, step := range []struct {
		what string
		do   func() *Proposal
		took bool
	}{
		{"created", func() *Proposal { return shipChangeCreateForTest(t, l, addr, state, true, true) }, true},
		{"a modify nobody applied", func() *Proposal { return shipChangeModifyForTest(t, l, addr, note("old"), note("new"), false, false) }, false},
		{"a modify whose apply failed", func() *Proposal { return shipChangeModifyForTest(t, l, addr, note("old"), note("new"), true, false) }, false},
		{"an applied modify", func() *Proposal { return shipChangeModifyForTest(t, l, addr, note("old"), note("new"), true, true) }, true},
		{"a destroy that failed", func() *Proposal { return shipChangeDestroyForTest(t, l, addr, state, "destroyed", true, false) }, false},
		{"adopted drift", func() *Proposal { return drift(KindDriftAdopt) }, true},
		{"a revert nobody applied", func() *Proposal { return drift(KindDriftRevert) }, false},
		{"an applied revert", func() *Proposal {
			p := drift(KindDriftRevert)
			applyWithLookupForTest(t, l, p.ID, addr, `{"id":"w"}`)
			return p
		}, true},
		{"an applied destroy", func() *Proposal { return shipChangeDestroyForTest(t, l, addr, state, "destroyed", true, true) }, true},
	} {
		p := step.do()
		if step.took {
			last = p.ID
		}
		entries, err := l.Addresses("payments", true)
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s: Addresses %v, %v", step.what, entries, err)
		}
		if entries[0].ProposalID != last {
			t.Errorf("%s: Addresses names %s, want %s", step.what, entries[0].ProposalID, last)
		}
		fleet, err := l.Fleet("payments")
		if err != nil {
			t.Fatal(err)
		}
		if step.what == "an applied destroy" {
			if len(fleet) != 0 {
				t.Errorf("%s: Fleet still lists it", step.what)
			}
		} else if len(fleet) != 1 || fleet[0].ProposalID != last {
			t.Errorf("%s: Fleet %+v, want %s", step.what, fleet, last)
		}
	}
}
