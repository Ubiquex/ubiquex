package cli

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// TestWhy_AlreadyAbsentDestroy confirms the OTHER destroy outcome is told
// apart too -- a destroy target already gone before ubx ever
// attempted anything reads already_absent, never conflated with a
// destroy ubx itself actually performed. Hand-built directly via core
// (rather than a real `ubx ship` run): each CLI invocation launches its
// own fresh fakeprovider subprocess, so there is no way to make a REAL
// ship's own precheck observe "already absent" for a resource that
// specific subprocess never itself destroyed first -- this is purely a
// rendering test, and core/executor's own hermetic
// TestShipDestroy_AlreadyAbsent_ResolvesWithoutInFlight (session 3)
// already proves the state machine produces this outcome correctly for
// real.
func TestWhy_AlreadyAbsentDestroy(t *testing.T) {
	ledgerDir := t.TempDir()
	l := core.Open(ledgerDir)
	addr := core.Address{Stack: "payments", Type: "aws_db_instance", Name: "ghost-db"}
	state := json.RawMessage(`{"id":"ghost-db"}`)

	adoptNode, _ := json.Marshal(map[string]interface{}{
		"stack": addr.Stack, "type": addr.Type, "name": addr.Name, "state": json.RawMessage(state),
	})
	hash, err := core.ObservedHash(state)
	if err != nil {
		t.Fatalf("observed hash: %v", err)
	}
	adopt := &core.Proposal{
		SchemaVersion: core.SchemaVersion, Stack: addr.Stack, Kind: core.KindAdoption,
		Intent: core.Intent{Summary: "seed " + addr.String()},
		Delta:  core.Delta{Creates: []json.RawMessage{adoptNode}},
		Resolution: core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: []core.ResolutionInput{
			{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: json.RawMessage(`{"id":"ghost-db"}`)},
		}},
		CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage(`0`)}, Status: core.StatusDraft,
	}
	if _, err := acceptAfter(t, l, adopt); err != nil {
		t.Fatalf("accept adoption: %v", err)
	}

	head, err := l.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	destroyProp := &core.Proposal{
		SchemaVersion: core.SchemaVersion, Stack: addr.Stack, Parent: head, Kind: core.KindChange,
		Intent: core.Intent{Summary: "decommission the ghost db"},
		Delta:  core.Delta{Destroys: []core.DestroyEntry{{Address: addr, State: state}}},
		Resolution: core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: []core.ResolutionInput{
			{Kind: "destroy_target", Resource: addr.String(), ObservedHash: hash, Lookup: json.RawMessage(`{"id":"ghost-db"}`)},
		}},
		CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage(`0`)}, BlastRadius: core.BlastRadius{Destroys: 1}, Status: core.StatusDraft,
	}
	accepted, err := acceptAfter(t, l, destroyProp)
	if err != nil {
		t.Fatalf("accept destroy: %v", err)
	}

	rec, err := l.BeginApply(accepted.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	ra := &core.ResourceApply{
		Address:        addr,
		Transitions:    []core.Transition{{State: core.ResourcePending, At: now}, {State: core.ResourceApplied, At: now}},
		Reconciliation: []core.ReconciliationAttempt{{At: now, Outcome: "already_absent"}},
	}
	rec.Resources = append(rec.Resources, ra)
	if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "applied", StartedAt: now, FinishedAt: now, ResourcesApplied: 1}); err != nil {
		t.Fatalf("seal apply: %v", err)
	}

	why, text := whyOf(t, ledgerDir, accepted.ID)
	reads := why.Records[0].Applied.Steps[0].ReadBacks
	if len(reads) != 1 || reads[0].Outcome != "already_absent" {
		t.Fatalf("expected already_absent, got: %s", text)
	}
}
