package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func inputForTest(t *testing.T, l *Ledger, kind ProposalKind, resolvedAt string, delta Delta, inputs ...ResolutionInput) *Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := &Proposal{SchemaVersion: SchemaVersion, Stack: "payments", Parent: head, Kind: kind, Status: StatusDraft,
		Intent: Intent{Summary: "test"}, CostDelta: CostDelta{MonthlyUSD: json.RawMessage(`0`)}, Delta: delta,
		Resolution: Resolution{ResolvedAt: resolvedAt, Inputs: inputs}}
	if kind != KindDriftAdopt {
		p.BlastRadius.Modifies = int64(len(delta.Modifies))
	}
	return p
}

func acceptForTest(t *testing.T, l *Ledger, p *Proposal) *Proposal {
	t.Helper()
	p, err := Accept(l, p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestOnlyInputsAboutTheResourceCount: what the ledger remembers about a
// resource comes from the kinds AboutResource lists. Any other, one that
// does not exist yet included, changes none of it (UBI-339). The history of
// a resource also lists a proposal that read it through a $cross.
func TestOnlyInputsAboutTheResourceCount(t *testing.T) {
	const later = "2030-01-01T00:00:00Z"
	for kind, counts := range map[string]bool{
		"live_state":               true,
		"destroy_target":           true,
		"data_source":              false,
		"cross_stack_pin":          false,
		"cross_stack_orphan_check": false,
		"a_kind_from_the_future":   false,
		"":                         false,
	} {
		t.Run(kind, func(t *testing.T) {
			l := Open(t.TempDir())
			addr := Address{Stack: "payments", Type: "fake_widget", Name: "logs"}
			adopted := adoptForTest(t, l, addr, json.RawMessage(`{"id":"mine"}`))
			other := acceptForTest(t, l, inputForTest(t, l, KindDriftAdopt, later, Delta{},
				ResolutionInput{Kind: kind, Resource: addr.String(), ObservedHash: "other", Lookup: json.RawMessage(`{"id":"other"}`)}))

			latest, hash, lookup, n := adopted.ID, adopted.Resolution.Inputs[0].ObservedHash, string(adopted.Resolution.Inputs[0].Lookup), 1
			if counts {
				latest, hash, lookup, n = other.ID, "other", `{"id":"other"}`, 2
			}
			if got, _, err := l.LastObservedHash(addr); err != nil || got != hash {
				t.Errorf("LastObservedHash %q, %v; want %q", got, err, hash)
			}
			if got, _, err := l.LastLookup(addr); err != nil || !SameLookup(got, json.RawMessage(lookup)) {
				t.Errorf("LastLookup %s, %v; want %s", got, err, lookup)
			}
			if at, _, err := l.LastObservationTime(addr); err != nil || (at.Year() == 2030) != counts {
				t.Errorf("LastObservationTime %v, %v", at, err)
			}
			if kind == "cross_stack_pin" {
				n = 2 // the history of a resource lists who read it through a $cross
			}
			if ps, err := l.ProposalsForAddress(addr); err != nil || len(ps) != n {
				t.Errorf("ProposalsForAddress gives %d, %v; want %d", len(ps), err, n)
			}
			fleet, err := l.Fleet("payments")
			if err != nil || len(fleet) != 1 {
				t.Fatalf("Fleet %v, %v", fleet, err)
			}
			if fleet[0].ProposalID != latest || !SameLookup(fleet[0].Lookup, json.RawMessage(lookup)) {
				t.Errorf("Fleet has %s from %s, want %s from %s", fleet[0].Lookup, fleet[0].ProposalID, lookup, latest)
			}

			// A modify needs an input about the resource behind it, and is
			// checked against that one.
			state := json.RawMessage(`{"id":"live"}`)
			fresh, err := ObservedHash(state)
			if err != nil {
				t.Fatal(err)
			}
			modify := inputForTest(t, l, KindChange, later, Delta{Modifies: []Modification{{Target: addr}}},
				ResolutionInput{Kind: kind, Resource: addr.String(), ObservedHash: fresh, Lookup: json.RawMessage(`{"id":"live"}`)})
			if err := Validate(modify); (err == nil) != counts {
				t.Errorf("Validate: %v", err)
			}
			reader := &fakeProvider{state: state}
			bucket := Address{Stack: "payments", Type: "aws_s3_bucket", Name: "logs"}
			modify.Resolution.Inputs[0].Resource = bucket.String()
			if err := VerifyFreshness(context.Background(), reader, l, bucket, "", nil, modify); (err == nil) != counts {
				t.Errorf("VerifyFreshness: %v", err)
			}
		})
	}
}

// TestLastLookup_PassesOverPlansThatCopiedADataSource: a ledger written
// before UBI-339 holds proposals whose lookup for the resource is the data
// source's. LastLookup and Fleet still give the resource's own, and
// VerifyPlan tells those proposals from the ones that are right.
func TestLastLookup_PassesOverPlansThatCopiedADataSource(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "logs"}
	const at = "2026-12-25T00:00:00Z"
	input := func(kind, lookup string) ResolutionInput {
		return ResolutionInput{Kind: kind, Resource: addr.String(), ObservedHash: "x", Lookup: json.RawMessage(lookup)}
	}
	// change is a proposal of kind that finds the resource with lookup.
	// Everything else it says is what the ledger holds.
	change := func(kind ProposalKind, lookup string, more ...ResolutionInput) *Proposal {
		t.Helper()
		in := input("live_state", lookup)
		state, found, err := l.FoldState(addr)
		if err != nil {
			t.Fatal(err)
		}
		var attrs map[string]json.RawMessage
		if found {
			if in.ObservedHash, err = ObservedHash(state); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(state, &attrs); err != nil {
				t.Fatal(err)
			}
		}
		recorded, other := map[string]json.RawMessage{}, map[string]json.RawMessage{"note": json.RawMessage(`"n"`)}
		if note, ok := attrs["note"]; ok {
			recorded["note"] = note
		}
		m := Modification{Target: addr, Before: recorded, After: other}
		if kind == KindDriftRevert {
			m.Before, m.After = other, recorded
		}
		return inputForTest(t, l, kind, at, Delta{Modifies: []Modification{m}}, append([]ResolutionInput{in}, more...)...)
	}
	read := func(lookup string) {
		acceptForTest(t, l, inputForTest(t, l, KindChange, at, Delta{}, input("data_source", lookup)))
	}
	want := func(what, lookup string) {
		t.Helper()
		got, found, err := l.LastLookup(addr)
		if err != nil || found != (lookup != "") || (found && !SameLookup(got, json.RawMessage(lookup))) {
			t.Errorf("%s: LastLookup %s, %v, %v; want %s", what, got, found, err, lookup)
		}
		fleet, err := l.Fleet("payments")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range fleet {
			if !SameLookup(e.Lookup, got) {
				t.Errorf("%s: Fleet %s, LastLookup %s", what, e.Lookup, got)
			}
		}
	}
	verify := func(what string, p *Proposal, refused bool) {
		t.Helper()
		if err := l.VerifyPlan(p, nil); errors.Is(err, ErrDisagreesWithLedger) != refused || (err != nil && !refused) {
			t.Errorf("%s: VerifyPlan %v, want refused %v", what, err, refused)
		}
	}

	read(`{"id":"theirs","region":"eu"}`)
	want("only a data source", "")

	// A resource whose create recorded no lookup: the plan's can only have
	// come from the data source.
	noLookup := change(KindChange, `{"region":"eu","id":"theirs"}`)
	verify("nothing recorded for the resource", noLookup, true)

	own := `{"id":"` + addr.String() + `"}`
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"mine"}`))
	want("adopted", own)
	read(`{"id":"theirs","region":"eu"}`)
	want("read again", own)

	// The three kinds that carry a lookup for a resource they change, with
	// the data source's attributes in another order.
	for _, kind := range []ProposalKind{KindChange, KindDriftAdopt, KindDriftRevert} {
		wrong := change(kind, `{"region":"eu","id":"theirs"}`)
		verify(string(kind)+" draft", wrong, kind != KindDriftAdopt)
		wrong = acceptForTest(t, l, wrong)
		verify(string(kind)+" accepted", wrong, kind != KindDriftAdopt)
		want("after a wrong "+string(kind), own)
		verify("a right "+string(kind), change(kind, own), false)
	}

	// A lookup no data source used is taken as it is: a scan can be told
	// how to find the resource.
	acceptForTest(t, l, change(KindDriftAdopt, `{"id":"moved"}`))
	want("scanned with another lookup", `{"id":"moved"}`)

	// The resource's old lookup, read by a data source since, is not its
	// lookup any more.
	read(own)
	want("a data source with the old lookup", `{"id":"moved"}`)
	verify("the old lookup", change(KindChange, own), true)

	// The resource itself, read as a data source.
	read(`{"id":"moved"}`)
	verify("the same object", change(KindChange, `{"id":"moved"}`), false)

	// What came after a proposal's parent does not count against its lookup.
	// It is refused because the resource was changed since (UBI-353).
	early := change(KindChange, `{"id":"moved"}`)
	acceptForTest(t, l, change(KindDriftAdopt, `{"id":"again"}`))
	read(`{"id":"later"}`)
	if err := l.VerifyPlan(early, nil); !errors.Is(err, ErrDisagreesWithLedger) || strings.Contains(err.Error(), "lookup") {
		t.Errorf("a plan the ledger has moved on from: %v", err)
	}

	// The data source is in the proposal itself.
	both := change(KindChange, `{"id":"here"}`, input("data_source", `{"id":"here"}`))
	verify("the proposal's own data source", both, true)

	// Adopting what a data source reads records that lookup.
	adoption := inputForTest(t, l, KindAdoption, at, Delta{Creates: []json.RawMessage{adoptedNodeForTest(addr)}}, input("live_state", `{"id":"later"}`))
	acceptForTest(t, l, adoption)
	want("adopted what the data source read", `{"id":"later"}`)

	// And so does an apply, whatever a data source used.
	read(`{"id":"created"}`)
	p := acceptForTest(t, l, change(KindChange, `{"id":"later"}`))
	applyWithLookupForTest(t, l, p.ID, addr, `{"id":"created"}`)
	want("applied", `{"id":"created"}`)
}

func adoptedNodeForTest(addr Address) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"stack": addr.Stack, "type": addr.Type, "name": addr.Name, "state": map[string]any{"id": "x"}})
	return b
}
