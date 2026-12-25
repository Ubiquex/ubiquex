package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// misdirectedPlan files, in g's stack, a plan an ubx before UBI-339 could
// have made: a data source with the fixture's address was read, and the
// change to the fixture carries that data source's lookup. The plan is
// made by the plan tool and then given the wrong lookup, so everything
// else about it is right.
func misdirectedPlan(t *testing.T, g *applyGate) (planJSON, *core.Proposal, string) {
	t.Helper()
	read := stackChange("payments", ledgerHead(t, g.root), "unused")
	read.Delta, read.BlastRadius = core.Delta{}, core.BlastRadius{}
	read.Resolution.Inputs = []core.ResolutionInput{{Kind: "data_source", Resource: g.addr, ObservedHash: "x", Lookup: json.RawMessage(`{"name":"theirs"}`)}}
	if _, err := core.Accept(core.Open(g.root), read); err != nil {
		t.Fatal(err)
	}

	good := g.plan(t, map[string]any{
		"intent": map[string]any{"summary": "retag"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "mcp-fixture", "op": "modify",
			"config": map[string]any{"name": "mcp-fixture", "tags": map[string]any{"env": "staging"}}}},
	})
	raw, err := os.ReadFile(planFilePath(g.root, good.ProposalHash))
	if err != nil {
		t.Fatal(err)
	}
	var p core.Proposal
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Resolution.Inputs) != 1 || !core.SameLookup(p.Resolution.Inputs[0].Lookup, json.RawMessage(`{"name":"mcp-fixture","tags":{"env":"prod"}}`)) {
		t.Fatalf("plan gave %s the lookup %+v, want its own", g.addr, p.Resolution.Inputs)
	}
	p.Resolution.Inputs[0].Lookup = json.RawMessage(`{"name":"theirs"}`)
	return good, &p, savePlan(t, g.root, &p)
}

var misdirectedWants = []string{"a data source's lookup", "payments.fake_widget.mcp-fixture", "Plan the change again"}

func wantSays(t *testing.T, what, got string) {
	t.Helper()
	for _, want := range misdirectedWants {
		if !strings.Contains(got, want) {
			t.Errorf("%s does not say %q:\n%s", what, want, got)
		}
	}
}

// TestMCPApply_RefusesADataSourcesLookup: one that was approved before the
// upgrade is not applied, and no provider starts (UBI-339).
func TestMCPApply_RefusesADataSourcesLookup(t *testing.T) {
	g := newApplyGate(t)
	good, p, _ := misdirectedPlan(t, g)
	accepted, err := core.Accept(core.Open(g.root), p)
	if err != nil {
		t.Fatal(err)
	}
	g.refused(t, accepted.ID, misdirectedWants...)

	// What plan makes now applies.
	next := g.plan(t, map[string]any{
		"intent": map[string]any{"summary": "retag"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "mcp-fixture", "op": "modify",
			"config": map[string]any{"name": "mcp-fixture", "tags": map[string]any{"env": "staging"}}}},
	})
	if next.ProposalHash == good.ProposalHash {
		t.Fatal("the change was not planned again")
	}
	g.changeHarness.approve(t, next.ApprovalURL)
	var out applyJSON
	callToolJSON(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": next.ProposalHash}, &out)
	if out.Outcome != "applied" {
		t.Errorf("outcome %q, want applied: %+v", out.Outcome, out.ApplyRecord)
	}
}

// TestDataSourcesLookup_NobodyIsAskedToApprove: a pending plan like that
// is refused wherever it could be accepted, before it is, and nothing
// reaches the ledger.
func TestDataSourcesLookup_NobodyIsAskedToApprove(t *testing.T) {
	g := newApplyGate(t)
	good, p, hash := misdirectedPlan(t, g)
	head := ledgerHead(t, g.root)
	provider := filepath.Join(filepath.Dir(g.launchLog), "provider")
	g.resetLaunches(t)

	status, body := getPage(t, strings.Replace(good.ApprovalURL, good.ProposalHash, hash, 1))
	if status == 200 || renderedHashField.MatchString(body) {
		t.Errorf("the approval page offers it: status %d\n%s", status, body)
	}
	w := g.why(t, map[string]any{"subject": hash})
	if w.Verdict != verdictUnapproved || w.ApprovalURL != "" {
		t.Errorf("why says %s, %q", w.Verdict, w.ApprovalURL)
	}
	wantSays(t, "why", w.VerdictWhy)

	file := filepath.Join(t.TempDir(), "plan.json")
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	for what, args := range map[string][]string{
		"ubx ship":   {"ship", hash, "--yes", "--provider", provider, "--ledger-dir", g.root},
		"ubx accept": {"accept", file, "--ledger-dir", g.root},
	} {
		out, err := runUbx(t, nil, args...)
		if exitCode(err) != 1 {
			t.Errorf("%s: exit code %d, want 1: %v", what, exitCode(err), err)
		}
		wantSays(t, what, errText(err))
		if strings.Contains(out, "Ship  payments") {
			t.Errorf("%s asked for confirmation first:\n%s", what, out)
		}
	}
	if got := ledgerHead(t, g.root); got != head {
		t.Errorf("the ledger moved from %s to %s", head, got)
	}
	if n := g.launches(t); n != 0 {
		t.Errorf("a provider was started %d time(s)", n)
	}
}

// TestShip_RefusesAnAcceptedPlanWithADataSourcesLookup: ubx ship on one
// already in the ledger.
func TestShip_RefusesAnAcceptedPlanWithADataSourcesLookup(t *testing.T) {
	g := newApplyGate(t)
	_, p, _ := misdirectedPlan(t, g)
	accepted, err := core.Accept(core.Open(g.root), p)
	if err != nil {
		t.Fatal(err)
	}
	g.resetLaunches(t)
	_, err = runUbx(t, nil, "ship", accepted.ID, "--provider", filepath.Join(filepath.Dir(g.launchLog), "provider"), "--ledger-dir", g.root)
	if exitCode(err) != 1 {
		t.Errorf("exit code %d, want 1: %v", exitCode(err), err)
	}
	wantSays(t, "ubx ship", errText(err))
	if n := g.launches(t); n != 0 {
		t.Errorf("a provider was started %d time(s)", n)
	}
	if attempts, err := core.Open(g.root).ApplyAttempts(accepted.ID); err != nil || len(attempts) != 0 {
		t.Errorf("%d apply records, %v; want none", len(attempts), err)
	}
}
