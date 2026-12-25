package core

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestFleet_IsWhatFoldStateFinds: Fleet, Addresses and AddressesAt list an
// address exactly when FoldState finds it, after every step of a ledger in
// which each address has had something different happen to it (UBI-336).
func TestFleet_IsWhatFoldStateFinds(t *testing.T) {
	l := Open(t.TempDir())
	names := map[string]bool{}
	addr := func(name string) Address {
		names[name] = true
		return Address{Stack: "payments", Type: "fake_widget", Name: name}
	}
	state := json.RawMessage(`{"id":"x"}`)
	after := map[string]json.RawMessage{"note": json.RawMessage(`"new"`)}

	mention := func(kind ProposalKind, inputKind, name string, delta Delta) {
		t.Helper()
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		p := &Proposal{SchemaVersion: SchemaVersion, Stack: "payments", Parent: head, Kind: kind, Status: StatusDraft,
			Intent: Intent{Summary: inputKind}, CostDelta: CostDelta{MonthlyUSD: json.RawMessage(`0`)}, Delta: delta,
			Resolution: Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: []ResolutionInput{
				{Kind: inputKind, Resource: addr(name).String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"x"}`)}}}}
		if _, err := Accept(l, p); err != nil {
			t.Fatal(err)
		}
	}
	created := func(name string) { shipChangeCreateForTest(t, l, addr(name), state, true, true) }
	adopted := func(name string) { adoptForTest(t, l, addr(name), state) }
	destroyed := func(name string, applied bool) {
		shipChangeDestroyForTest(t, l, addr(name), state, "destroyed", true, applied)
	}

	for _, step := range []struct {
		what string
		do   func()
		want string // what the ledger holds afterwards
	}{
		{"created", func() { created("created") }, "created"},
		{"adopted", func() { adopted("adopted") }, "adopted created"},
		{"modified", func() { shipChangeModifyForTest(t, l, addr("created"), nil, after, true, true) }, "adopted created"},
		{"drift recorded", func() {
			mention(KindDriftAdopt, "live_state", "adopted", Delta{Modifies: []Modification{{Target: addr("adopted"), After: after}}})
		}, "adopted created"},
		{"a create that was interrupted", func() { shipChangeInFlightForTest(t, l, addr("unfinished")) }, "adopted created"},
		{"a data source read", func() { mention(KindChange, "data_source", "data", Delta{}) }, "adopted created"},
		{"a modify of nothing", func() { shipChangeModifyForTest(t, l, addr("nothing"), nil, after, true, true) }, "adopted created"},
		{"a destroy that failed", func() { destroyed("created", false) }, "adopted created"},
		{"destroyed", func() { destroyed("created", true) }, "adopted"},
		{"mentioned after it was destroyed", func() { mention(KindChange, "cross_stack_orphan_check", "created", Delta{}) }, "adopted"},
		{"created again", func() { created("created") }, "adopted created"},
		{"an adoption destroyed", func() { destroyed("adopted", true) }, "created"},
		{"and adopted again", func() { adopted("adopted") }, "adopted created"},
		{"a resource where a data source was read", func() { created("data") }, "adopted created data"},
	} {
		step.do()
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		var held []string
		for name := range names {
			got, found, err := l.FoldState(addr(name))
			if err != nil {
				t.Fatal(err)
			}
			if found && len(got) > 0 {
				held = append(held, name)
			}
		}
		sort.Strings(held)
		if got := strings.Join(held, " "); got != step.want {
			t.Fatalf("%s: FoldState finds %q, want %q", step.what, got, step.want)
		}

		fleet, err := l.Fleet("payments")
		if err != nil {
			t.Fatal(err)
		}
		var listed []string
		for _, e := range fleet {
			listed = append(listed, e.Address.Name)
		}
		if got := strings.Join(listed, " "); got != step.want {
			t.Errorf("%s: Fleet lists %q, want %q", step.what, got, step.want)
		}
		now, err := l.Addresses("payments", false)
		if err != nil {
			t.Fatal(err)
		}
		at, err := l.AddressesAt(head, "", false)
		if err != nil {
			t.Fatal(err)
		}
		for what, entries := range map[string][]AddressEntry{"Addresses": now, "AddressesAt": at} {
			listed = nil
			for _, e := range entries {
				listed = append(listed, e.Address.Name)
				if e.Tombstoned || e.TombstonedBy != "" {
					t.Errorf("%s: %s says the live %s was destroyed by %q", step.what, what, e.Address, e.TombstonedBy)
				}
			}
			if got := strings.Join(listed, " "); got != step.want {
				t.Errorf("%s: %s lists %q, want %q", step.what, what, got, step.want)
			}
		}
	}

	// An address that was only ever read is not history either, and one
	// mentioned after its destroy is still described by that destroy.
	destroyed("adopted", true)
	by, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	mention(KindChange, "data_source", "only-read", Delta{})
	mention(KindChange, "cross_stack_orphan_check", "adopted", Delta{})
	all, err := l.Addresses("payments", true)
	if err != nil {
		t.Fatal(err)
	}
	var gone []string
	for _, e := range all {
		if e.Tombstoned {
			gone = append(gone, e.Address.Name)
			if e.TombstonedBy != by || e.ProposalID != by {
				t.Errorf("%s: destroyed by %s, latest %s, want both %s", e.Address, e.TombstonedBy, e.ProposalID, by)
			}
		}
	}
	if strings.Join(gone, " ") != "adopted" {
		t.Errorf("destroyed: %v", gone)
	}
}
