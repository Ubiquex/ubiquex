package core

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// applyWithLookupForTest records an attempt at proposalID that applied addr
// and got lookup back, as the executor does. The result is the lookup too.
func applyWithLookupForTest(t *testing.T, l *Ledger, proposalID string, addr Address, lookup string) {
	t.Helper()
	rec, err := l.BeginApply(proposalID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec.Resources = append(rec.Resources, &ResourceApply{Address: addr, Lookup: json.RawMessage(lookup), ProviderResult: json.RawMessage(lookup),
		Transitions: []Transition{{State: ResourcePending, At: now}, {State: ResourceInFlight, At: now}, {State: ResourceApplied, At: now}}})
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
}

// TestFleet_LookupIsLastLookup: the two agree for every live resource,
// whatever last touched it (UBI-335).
func TestFleet_LookupIsLastLookup(t *testing.T) {
	l := Open(t.TempDir())
	addr := func(name string) Address { return Address{Stack: "payments", Type: "fake_widget", Name: name} }
	planned := func(name string) string { return fmt.Sprintf(`{"id":%q}`, addr(name).String()) }
	created := json.RawMessage(`{"id":"created"}`)
	rename := map[string]json.RawMessage{"name": json.RawMessage(`"new"`)}
	modify := func(name string, attempted, applied bool) *Proposal {
		return shipChangeModifyForTest(t, l, addr(name), nil, rename, attempted, applied)
	}
	want := map[string]string{}

	adoptForTest(t, l, addr("adopted"), created)
	want["adopted"] = planned("adopted")

	shipChangeCreateForTest(t, l, addr("created"), created, true, true)
	want["created"] = `{"id":"created"}`

	// The modify that changes what identifies the resource, applied.
	adoptForTest(t, l, addr("renamed"), created)
	applyWithLookupForTest(t, l, modify("renamed", false, false).ID, addr("renamed"), `{"id":"renamed"}`)
	want["renamed"] = `{"id":"renamed"}`

	// One that has not shipped, and one that failed, after one that did. A
	// change copies the lookup it was planned with, so one that differs is
	// not the resource's (UBI-345).
	for _, name := range []string{"unshipped", "failed"} {
		shipChangeCreateForTest(t, l, addr(name), created, true, true)
		modify(name, name == "failed", false)
		want[name] = `{"id":"created"}`
	}

	// Applied, with no lookup in its record: a read found that it had gone through.
	shipChangeCreateForTest(t, l, addr("confirmed"), created, true, true)
	modify("confirmed", true, true)
	want["confirmed"] = `{"id":"created"}`

	// Destroyed and created again: not the key of the one destroyed.
	adoptForTest(t, l, addr("back"), created)
	shipChangeDestroyForTest(t, l, addr("back"), created, "destroyed", true, true)
	shipChangeCreateForTest(t, l, addr("back"), created, true, true)
	want["back"] = `{"id":"created"}`

	// Mentioned later by an input that carries no lookup, and twice by one
	// proposal.
	adoptForTest(t, l, addr("mentioned"), created)
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	mention := &Proposal{SchemaVersion: SchemaVersion, Stack: "payments", Parent: head, Kind: KindChange, Status: StatusDraft,
		Intent: Intent{Summary: "mention"}, CostDelta: CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		Resolution: Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: []ResolutionInput{
			{Kind: "cross_stack_orphan_check", Resource: addr("mentioned").String()},
			{Kind: "live_state", Resource: addr("adopted").String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"first"}`)},
			{Kind: "live_state", Resource: addr("adopted").String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"second"}`)},
		}}}
	if _, err := acceptIn(l, mention); err != nil {
		t.Fatal(err)
	}
	want["mentioned"] = planned("mentioned")

	// An adoption that somebody wrote with two. The first counts, for both.
	twice := adoptionForTest(t, l, addr("twice"), created)
	second := twice.Resolution.Inputs[0]
	second.Lookup = json.RawMessage(`{"id":"second"}`)
	twice.Resolution.Inputs = append(twice.Resolution.Inputs, second)
	if _, err := acceptIn(l, twice); err != nil {
		t.Fatal(err)
	}
	want["twice"] = planned("twice")

	compact := func(raw json.RawMessage) string {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("lookup %q: %v", raw, err)
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	fleet, err := l.Fleet()
	if err != nil {
		t.Fatal(err)
	}
	if len(fleet) != len(want) {
		t.Fatalf("got %d live resources, want %d", len(fleet), len(want))
	}
	for _, e := range fleet {
		last, found, err := l.LastLookup(e.Address)
		if err != nil || !found {
			t.Fatalf("%s: LastLookup found %v, %v", e.Address, found, err)
		}
		if got := compact(e.Lookup); got != compact(last) || got != want[e.Address.Name] {
			t.Errorf("%s: Fleet %s, LastLookup %s, want %s", e.Address, got, compact(last), want[e.Address.Name])
		}
	}
}
