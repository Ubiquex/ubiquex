package cli

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// shipFakeWidgetCreate hand-builds and accepts+ships a kind:"change"
// create proposal for a fake_widget resource with a real recorded
// provider (fake/widget@0.1.0, the identical source/type/version
// writeMirrorProvider -- cli/sdk_test.go -- already places under
// UBX_PROVIDER_MIRROR), the cli-package equivalent of
// core.shipChangeCreateWithProviderForTest (unexported to core's own
// _test.go files, so re-built here from the same exported primitives).
func shipFakeWidgetCreate(t *testing.T, l *core.Ledger, addr core.Address, id string) *core.Proposal {
	t.Helper()
	node, err := json.Marshal(map[string]interface{}{
		"stack": addr.Stack, "type": addr.Type, "name": addr.Name,
		"provider": &core.ProviderRef{Source: "fake/widget", Version: "0.1.0"},
		"config":   map[string]interface{}{"name": addr.Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         addr.Stack,
		Parent:        head,
		Kind:          core.KindChange,
		Intent:        core.Intent{Summary: "test create " + addr.String()},
		Delta:         core.Delta{Creates: []json.RawMessage{node}},
		Resolution:    core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339)},
		CostDelta:     core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius:   core.BlastRadius{Creates: 1},
		Status:        core.StatusDraft,
	}
	accepted, err := acceptAfter(t, l, p)
	if err != nil {
		t.Fatalf("accept change: %v", err)
	}

	rec, err := l.BeginApply(accepted.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	result := json.RawMessage(`{"id":"` + id + `","name":"` + addr.Name + `"}`)
	ra := &core.ResourceApply{
		Address: addr,
		Transitions: []core.Transition{
			{State: core.ResourcePending, At: now},
			{State: core.ResourceInFlight, At: now},
			{State: core.ResourceApplied, At: now},
		},
		ProviderResult: result,
		Lookup:         core.DeriveLookupFromResult(result, nil),
	}
	rec.Resources = append(rec.Resources, ra)
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save apply progress: %v", err)
	}
	if _, err := l.SealApply(rec, core.ApplySummary{
		Outcome: "applied", StartedAt: now, FinishedAt: now, ResourcesApplied: 1,
	}); err != nil {
		t.Fatalf("seal apply: %v", err)
	}
	return accepted
}

// shipDestroyWith hand-builds, accepts, and ships a destroy of addr, with the
// provider and the lookup that it records.
func shipDestroyWith(t *testing.T, l *core.Ledger, addr core.Address, state json.RawMessage, provider *core.ProviderRef, lookup json.RawMessage) *core.Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         addr.Stack,
		Parent:        head,
		Kind:          core.KindChange,
		Intent:        core.Intent{Summary: "destroy " + addr.String()},
		Delta: core.Delta{Destroys: []core.DestroyEntry{
			{Address: addr, State: state, Provider: provider},
		}},
		Resolution: core.Resolution{
			ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			Inputs: []core.ResolutionInput{
				{Kind: "destroy_target", Resource: addr.String(), ObservedHash: "deadbeef", Lookup: lookup},
			},
		},
		CostDelta:   core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius: core.BlastRadius{Destroys: 1},
		Status:      core.StatusDraft,
	}
	accepted, err := acceptAfter(t, l, p)
	if err != nil {
		t.Fatalf("accept destroy: %v", err)
	}

	rec, err := l.BeginApply(accepted.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec.Resources = append(rec.Resources, &core.ResourceApply{
		Address: addr,
		Transitions: []core.Transition{
			{State: core.ResourcePending, At: now},
			{State: core.ResourceInFlight, At: now},
			{State: core.ResourceApplied, At: now},
		},
		Reconciliation: []core.ReconciliationAttempt{{At: now, Outcome: "destroyed"}},
	})
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save apply progress: %v", err)
	}
	if _, err := l.SealApply(rec, core.ApplySummary{
		Outcome: "applied", StartedAt: now, FinishedAt: now, ResourcesApplied: 1,
	}); err != nil {
		t.Fatalf("seal apply: %v", err)
	}
	return accepted
}

// adoptForTestCLI mirrors core.adoptForTest, re-built from exported
// primitives for the same reason shipFakeWidgetCreate is above.
func adoptForTestCLI(t *testing.T, l *core.Ledger, addr core.Address, state json.RawMessage) *core.Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	node, err := json.Marshal(map[string]interface{}{
		"stack": addr.Stack, "type": addr.Type, "name": addr.Name,
		"state": state,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         addr.Stack,
		Parent:        head,
		Kind:          core.KindAdoption,
		Intent:        core.Intent{Summary: "seed " + addr.String()},
		Delta:         core.Delta{Creates: []json.RawMessage{node}},
		Resolution: core.Resolution{
			ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			Inputs: []core.ResolutionInput{
				{Kind: "live_state", Resource: addr.String(), ObservedHash: "deadbeef", Lookup: core.DeriveLookupFromResult(state, nil)},
			},
		},
		CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		Status:    core.StatusDraft,
	}
	accepted, err := acceptAfter(t, l, p)
	if err != nil {
		t.Fatalf("adopt %s: %v", addr, err)
	}
	return accepted
}

// seedLedgerWithPinForTest hand-builds and accepts an adoption-shaped
// proposal carrying a real cross_stack_pin resolution input alongside
// its own live_state one -- the cli-package mirror of core/resolver/
// pinchain_test.go's own seedLedgerWithPin (unexported there, so
// rebuilt here from the same exported primitives; see that file's own
// doc comment for exactly why an adoption shape, not a real Resolve
// call, is what makes FoldState see the neighbor's resource
// immediately).
func seedLedgerWithPinForTest(t *testing.T, l *core.Ledger, addr core.Address, state, pinResource, pinLedgerDir, pinHead string) *core.Proposal {
	t.Helper()
	node, err := json.Marshal(map[string]interface{}{
		"stack": addr.Stack, "type": addr.Type, "name": addr.Name,
		"state": json.RawMessage(state),
	})
	if err != nil {
		t.Fatal(err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := core.ObservedHash(json.RawMessage(state))
	if err != nil {
		t.Fatal(err)
	}
	lookup := core.DeriveLookupFromResult(json.RawMessage(state), nil)
	inputs := []core.ResolutionInput{
		{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: lookup},
	}
	if pinLedgerDir != "" {
		inputs = append(inputs, core.ResolutionInput{Kind: "cross_stack_pin", Resource: pinResource, LedgerDir: pinLedgerDir, PinnedHead: pinHead})
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         addr.Stack,
		Parent:        head,
		Kind:          core.KindAdoption,
		Intent:        core.Intent{Summary: "seed " + addr.String()},
		Delta:         core.Delta{Creates: []json.RawMessage{node}},
		Resolution:    core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: inputs},
		CostDelta:     core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		Status:        core.StatusDraft,
	}
	accepted, err := acceptAfter(t, l, p)
	if err != nil {
		t.Fatalf("seed ledger with pin: accept: %v", err)
	}
	return accepted
}
