package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// ADR 0009: apply verifies before it ships. Each tampering case below was
// observed to apply without error before the check existed (UBI-323). Each
// test approves a real change on the real approval page, tampers with the
// ledger the way the observed case did, calls apply, and asserts three
// things: apply refuses with a message that says what is wrong and what to
// do, no apply record is written, and the provider is never started.
//
// "Never started" is literal. The stack's provider is a wrapper script
// that logs each launch before exec'ing fakeprovider, so a refusal that
// happened after a provider process came up, even one that never reached
// ApplyResourceChange, fails the test.

type applyGate struct {
	*changeHarness
	launchLog string
}

func newApplyGate(t *testing.T) *applyGate {
	t.Helper()
	root, addr := servedFixtureStack(t)
	dir := t.TempDir()
	launchLog := filepath.Join(dir, "launches")
	wrapper := filepath.Join(dir, "provider")
	script := "#!/bin/sh\necho launch >> '" + launchLog + "'\nexec '" + fakeProviderBinary + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, root, `stack = "payments"

[provider]
path = "`+wrapper+`"
`)
	return &applyGate{changeHarness: newChangeHarnessFor(t, root, addr), launchLog: launchLog}
}

// approve plans widget b and approves it on the page, returning the plan
// and the rendered_hash the acceptance records.
func (g *applyGate) approve(t *testing.T) (planJSON, string) {
	t.Helper()
	p := g.plan(t, createWidgetB)
	_, body := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, body)
	if status, _ := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status != http.StatusSeeOther {
		t.Fatalf("approving: status %d", status)
	}
	return p, rh
}

func (g *applyGate) launches(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(g.launchLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "launch\n")
}

func (g *applyGate) resetLaunches(t *testing.T) {
	t.Helper()
	if err := os.Remove(g.launchLog); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// editProposal rewrites a proposal file in place, as a hand edit would.
func (g *applyGate) editProposal(t *testing.T, id string, edit func(m map[string]any)) {
	t.Helper()
	path := filepath.Join(g.root, "ledger", "proposals", id+".prop.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (g *applyGate) setAcceptance(t *testing.T, id string, acceptance map[string]any) {
	t.Helper()
	g.editProposal(t, id, func(m map[string]any) { m["acceptance"] = acceptance })
}

// refused calls apply on hash and asserts the refusal: the message holds
// every want, no apply record exists, and the provider never started.
func (g *applyGate) refused(t *testing.T, hash string, wants ...string) string {
	t.Helper()
	g.resetLaunches(t)
	msg := callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash})
	for _, want := range append([]string{"not applied", hash}, wants...) {
		if !strings.Contains(msg, want) {
			t.Errorf("apply refusal does not say %q:\n%s", want, msg)
		}
	}
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s) for a refused apply", n)
	}
	attempts, err := core.Open(g.root).ApplyAttempts(hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Errorf("a refused apply wrote %d apply record(s)", len(attempts))
	}
	return msg
}

// verifyReports runs ubx verify and asserts it exits non-zero and says
// each want: apply refusing a proposal does not stop verify reporting it.
func (g *applyGate) verifyReports(t *testing.T, wants ...string) {
	t.Helper()
	out, err := runUbx(t, nil, "verify", "--ledger-dir", g.root)
	if err == nil {
		t.Errorf("ubx verify exited 0 on a tampered ledger:\n%s", out)
	}
	for _, want := range wants {
		if !strings.Contains(out+errText(err), want) {
			t.Errorf("ubx verify does not say %q:\n%s\n%v", want, out, err)
		}
	}
}

// The observed case that shipped a value nobody approved: the approved
// config rewritten after approval.
func TestMCPApply_RefusesRewrittenConfig(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.editProposal(t, p.ProposalHash, func(m map[string]any) {
		creates := m["delta"].(map[string]any)["creates"].([]any)
		creates[0].(map[string]any)["config"].(map[string]any)["name"] = "TAMPERED-AFTER-APPROVAL"
	})
	g.refused(t, p.ProposalHash,
		"altered after it was written",
		"not to the id it is filed under",
		"git checkout",
		"plan the change and approve it")
	g.verifyReports(t, p.ProposalHash[:12], "hash")
}

// An ancestor edited, not the proposal being applied: the fold would read
// it, so the gate walks the chain before anything starts.
func TestMCPApply_RefusesAlteredAncestor(t *testing.T) {
	g := newApplyGate(t)
	ancestor, err := core.Open(g.root).Head()
	if err != nil {
		t.Fatal(err)
	}
	p, _ := g.approve(t)
	g.editProposal(t, ancestor, func(m map[string]any) {
		m["intent"].(map[string]any)["summary"] = "edited history"
	})
	g.refused(t, p.ProposalHash, ancestor, "altered after it was written")
}

func TestMCPApply_RefusesRewrittenRenderedHash(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.editProposal(t, p.ProposalHash, func(m map[string]any) {
		m["acceptance"].(map[string]any)["rendered_hash"] = strings.Repeat("0", 64)
	})
	g.refused(t, p.ProposalHash, "no such render is stored", "acceptance cannot be executed", "approve it on the approval page")
}

func TestMCPApply_RefusesLoopbackWithoutRenderedHash(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.editProposal(t, p.ProposalHash, func(m map[string]any) {
		delete(m["acceptance"].(map[string]any), "rendered_hash")
	})
	g.refused(t, p.ProposalHash, "carries no rendered_hash")
}

func TestMCPApply_RefusesOverwrittenStoredRender(t *testing.T) {
	g := newApplyGate(t)
	p, rh := g.approve(t)
	path := filepath.Join(g.root, "ledger", "rendered", rh+".render")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "widget-b", "widget-x", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	g.refused(t, p.ProposalHash, "no longer hashes to that name", "not what the approver was shown")
}

func TestMCPApply_RefusesUnknownMethod(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.setAcceptance(t, p.ProposalHash, map[string]any{"method": "nonsense", "approvers": []any{"someone"}})
	g.refused(t, p.ProposalHash, `acceptance method is "nonsense"`, "executes only loopback and local", "written or edited by hand")
}

func TestMCPApply_RefusesEmptyAcceptance(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.setAcceptance(t, p.ProposalHash, map[string]any{})
	g.refused(t, p.ProposalHash, "acceptance method is empty")
}

// A fabricated acceptance of a removed method. The refusal names the
// removal in RemovedAcceptanceMethod's own words, and ubx verify still
// reads the record as history.
func TestMCPApply_RefusesFabricatedPRMerge(t *testing.T) {
	g := newApplyGate(t)
	p, _ := g.approve(t)
	g.setAcceptance(t, p.ProposalHash, map[string]any{
		"method":      "pr_merge",
		"platform":    "github",
		"merge_sha":   strings.Repeat("1", 40),
		"pr_number":   7,
		"approvers":   []any{"someone"},
		"accepted_at": "2026-12-20T00:00:00Z",
	})
	g.refused(t, p.ProposalHash, core.RemovedAcceptanceMethod("pr_merge"), "never executed")

	out, err := runUbx(t, nil, "verify", "--ledger-dir", g.root)
	if !strings.Contains(out+errText(err), "removed acceptance method") {
		t.Errorf("ubx verify no longer reports a removed-method record:\n%s\n%v", out, err)
	}
}

// Untampered approvals still apply, on both executable methods, and the
// apply record names the tier.
func TestMCPApply_LoopbackStillApplies(t *testing.T) {
	g := newApplyGate(t)
	p, rh := g.approve(t)
	g.resetLaunches(t)
	var applied applyJSON
	callToolJSON(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": p.ProposalHash}, &applied)
	if applied.Outcome != "applied" || applied.Acceptance.RenderedHash != rh {
		t.Fatalf("apply result: %+v", applied)
	}
	if applied.ApplyRecord.AcceptanceTier != core.AcceptanceTierLoopback {
		t.Errorf("acceptance_tier = %q, want %q", applied.ApplyRecord.AcceptanceTier, core.AcceptanceTierLoopback)
	}
	if g.launches(t) == 0 {
		t.Error("the launch log saw no provider start on a real apply, so its silence elsewhere proves nothing")
	}
	out, err := runUbx(t, nil, "verify", "--ledger-dir", g.root)
	if err != nil || !strings.Contains(out, "(loopback): VERIFIED") {
		t.Fatalf("ubx verify: %v\n%s", err, out)
	}
}

func TestMCPApply_LocalStillApplies_RecordsConvenienceTier(t *testing.T) {
	g := newApplyGate(t)
	p := g.plan(t, createWidgetB)
	if _, err := runUbx(t, nil, "accept", planFilePath(g.root, p.ProposalHash), "--ledger-dir", g.root); err != nil {
		t.Fatalf("ubx accept: %v", err)
	}
	var applied applyJSON
	callToolJSON(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": p.ProposalHash}, &applied)
	if applied.Outcome != "applied" || applied.Acceptance.Method != core.MethodLocal {
		t.Fatalf("apply result: %+v", applied)
	}
	if applied.ApplyRecord.AcceptanceTier != core.AcceptanceTierConvenience {
		t.Errorf("acceptance_tier = %q, want %q", applied.ApplyRecord.AcceptanceTier, core.AcceptanceTierConvenience)
	}
	// On disk, sealed into the record's own hash, not only in the reply.
	attempts, err := core.Open(g.root).ApplyAttempts(p.ProposalHash)
	if err != nil || len(attempts) != 1 || attempts[0].AcceptanceTier != core.AcceptanceTierConvenience {
		t.Fatalf("apply record on disk: %+v (err %v)", attempts, err)
	}
	if id, err := core.ApplyHash(attempts[0]); err != nil || id != attempts[0].ID {
		t.Fatalf("apply record does not hash to its id: %s vs %s (%v)", id, attempts[0].ID, err)
	}
}

// TestMCPApply_DescriptionClaimsAreTested holds apply's description to
// what it claims (UBI-322): each safety claim in it is listed with the
// test that proves it, and both must exist. Changing the description
// without a test for the new claim fails here.
func TestMCPApply_DescriptionClaimsAreTested(t *testing.T) {
	claims := []struct{ phrase, test string }{
		{"Refuses, and changes nothing, until the stack's ledger holds an acceptance for exactly this proposal_hash", "TestMCPChange_PlanRefuseApproveApply"},
		{"Before starting the provider", "TestMCPApply_RefusesRewrittenConfig"},
		{"every proposal the change builds on, this one included, still hashes to its own id", "TestMCPApply_RefusesAlteredAncestor"},
		{"every resource it creates, modifies or destroys is in the named stack", "TestMCPApply_ChangeOutsideTheStackIsRefused"},
		{"nothing it creates is at an address the ledger held as live when the change was planned", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"no create states what the resource is, which only an adoption does", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"never a removed or unknown method", "TestMCPApply_RefusesFabricatedPRMerge"},
		{"never a removed or unknown method", "TestMCPApply_RefusesUnknownMethod"},
		{"the stored page the human was shown still hashes to the acceptance's rendered_hash", "TestMCPApply_RefusesOverwrittenStoredRender"},
		{"the stored page the human was shown still hashes to the acceptance's rendered_hash", "TestMCPApply_RefusesRewrittenRenderedHash"},
		{"what the change says is there now agrees with the ledger as it was when the change was planned", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"the lookup that finds it, its observed_hash, the before values of a modify or the state of a destroy", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"the lookup that finds it", "TestMCPApply_RefusesADataSourcesLookup"},
		{"as it was when the change was planned", "TestMCPApply_ResumesWhatWentThrough"},
		{"and its provider source, unless the ledger recorded no provider or the stack no longer declares that one", "TestPlan_ProviderSourceIsTheLedgers"},
		{"The ledger has to hold the resource as live", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"the refusal names the resource and what differs, but no values: call plan again", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"it is the lookup and the values it puts back; its before values are what a scan read, and are not checked", "TestMCPApply_AppliesAPlanThatAgrees"},
		{`acceptance_tier says "convenience"`, "TestMCPApply_LocalStillApplies_RecordsConvenienceTier"},
		{`"loopback_render_checked" otherwise`, "TestMCPApply_LoopbackStillApplies"},
		{"a change already applied is reported, not applied twice", "TestMCPChange_PlanRefuseApproveApply"},
		{"a change with a create whose result is unknown is refused before the provider is started", "TestMCPApply_UnknownCreateIsNotToBeRepeated"},
		{"The refusal names the resource and says what the human has to find out and what to do then. note names it too", "TestMCPApply_UnknownCreateIsNotToBeRepeated"},
		{"One apply of a stack runs at a time, `ubx ship` included, and a second one changes nothing", "TestApply_OneAtATime"},
		{"If this call is cancelled, or the client goes away, it still finishes and records each resource whose change it has sent to the provider, however long the provider needs. It starts no other", "TestApplyCancelled"},
		{"or the client goes away", "TestApplyCancelled_WithTheServer"},
		{"This call takes as long as the provider needs", "TestSlowApply"},
		{"ubx gives up on a change it has sent only after 3 hours, and its result is then unknown", "TestSlowApply_NeverEnds"},
		{"each resource has 5 minutes for starting the provider, reading and planning. One that needs longer is recorded as not started", "TestSlowApply_AReadThatHangs"},
		{"this one waits for that to end, and then goes on with what is left", "TestSlowApply_CalledAgain"},
		{"The refusal names each resource in progress, what is being done to it and for how long already, and says when to call again", "TestSlowApply_WhatIsInProgress"},
		{"The apply record says which were not started and why, and the next apply goes on with them", "TestApplyCancelled"},
		{"A call that is cancelled before it has sent anything changes no resource", "TestApplyCancelled_BeforeTheFirst"},
	}

	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "apply" {
			desc = tool.Description
		}
	}
	if desc == "" {
		t.Fatal("apply is not listed")
	}
	var sources strings.Builder
	for _, f := range []string{"mcp_apply_verify_test.go", "mcp_change_test.go", "mcp_one_stack_test.go", "datasource_lookup_test.go", "plan_agrees_test.go", "interrupted_apply_test.go", "apply_in_order_test.go", "mcp_cancel_test.go", "slow_apply_test.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sources.Write(b)
	}
	for _, c := range claims {
		if !strings.Contains(desc, c.phrase) {
			t.Errorf("apply's description no longer says %q; update the claim table with the description", c.phrase)
		}
		if !strings.Contains(sources.String(), "func "+c.test+"(t *testing.T)") {
			t.Errorf("claim %q names test %s, which does not exist", c.phrase, c.test)
		}
	}
}
