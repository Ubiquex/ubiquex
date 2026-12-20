package cli

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-322: a tool description is the only thing the model reasons from,
// and it cannot check it. So a description that states a safety property
// (never writes, never accepts, never contacts a provider, only reaches
// certain stacks) is a claim under test. Each such claim is listed below
// with the test that proves it, and this test fails if either goes
// missing. A new tool, or a new claim in an old one, adds its rows here
// in the same change. apply's claims have their own table in
// TestMCPApply_DescriptionClaimsAreTested.
//
// The --serve flag's usage text says what every tool may reach, so it is
// listed here too, as "--serve". Its claims and stacks' "only these
// stacks" ones went under test with UBI-302, which made them true (ADR
// 0010).
func TestMCP_DescriptionClaimsAreTested(t *testing.T) {
	claims := []struct{ tool, phrase, test string }{
		{"plan", "saves the result as a pending plan in the stack's .ubx/plans/ directory", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "deletes this stack's other plan files that the ledger has moved past", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "No infrastructure is changed, nothing is added to the ledger, and no acceptance is created", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "You cannot approve it, and no tool can", "TestMCP_ListTools"},
		{"plan", "You cannot approve it, and no tool can", "TestMCPChange_PageRefusesForgedApprovals"},
		{"state", "Reads the ledger only; it never contacts a provider", "TestMCPState_NeverContactsAProvider"},
		{"why", "It never contacts a provider", "TestMCPWhy_NeverContactsAProvider"},
		{"why", "writes nothing", "TestMCPWhy_WritesNothing"},
		{"ubx_scan", "it never ships or accepts anything and never adds a proposal to the ledger", "TestMCP_Scan_New"},
		{"ubx_scan", "It does write one thing to the stack: the ledger's salt, created on first use", "TestMCP_Scan_WritesOnlyTheSalt"},
		{"stacks", "These are the only stacks any tool here accepts", "TestMCP_UnservedStackIsRefusedByEveryTool"},
		{"stacks", "since no tool takes a path", "TestMCP_LedgerDirIsNeverHonoured"},
		{"stacks", "A $cross in a plan may read only these stacks' ledgers", "TestMCPPlan_CrossToAnUnservedStackIsRefused"},
		{"stacks", "A $cross in a plan may read only these stacks' ledgers", "TestMCPPlan_CrossToAServedStackIsPlanned"},
		{"stacks", "a pending plan whose cross-stack pin names any other ledger cannot be approved", "TestMCPApproval_PlanWithAForeignPinIsRefused"},
		{"stacks", "only to refuse a destroy that would orphan something there", "TestMCPPlan_KnownDependentsExceptionOnlyRefusesAnOrphaningDestroy"},
		{"why", "if that is a served stack's, and otherwise reports the plan unapproved without opening it", "TestMCPWhy_ReportsAForeignPinRatherThanOpeningIt"},
		{"--serve", "Without --serve, the working directory, if it is a stack root", "TestMCPStartup_UbxRootWithoutServeServesThatStack"},
		{"--serve", "Without --serve, the working directory, if it is a stack root", "TestMCPStartup_NoWalkUpwardFromASubdirectory"},
		{"--serve", "Every tool sees only the served stacks", "TestMCP_UnservedStackIsRefusedByEveryTool"},
		{"--serve", "none takes a path", "TestMCP_LedgerDirIsNeverHonoured"},
		{"--serve", "a $cross or cross-stack pin outside them is refused", "TestMCPPlan_CrossToAnUnservedStackIsRefused"},
		{"--serve", "a $cross or cross-stack pin outside them is refused", "TestMCPApproval_PlanWithAForeignPinIsRefused"},
		{"--serve", "a destroy's known_dependents check", "TestMCPPlan_KnownDependentsExceptionOnlyRefusesAnOrphaningDestroy"},
	}

	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	desc := map[string]string{}
	for _, tool := range res.Tools {
		desc[tool.Name] = tool.Description
	}
	desc["--serve"] = newMCPCmd().Flags().Lookup(serveFlagName).Usage
	tests := map[string]bool{}
	files, _ := filepath.Glob("*_test.go")
	decl := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllStringSubmatch(string(b), -1) {
			tests[m[1]] = true
		}
	}
	for _, c := range claims {
		d, ok := desc[c.tool]
		if !ok {
			t.Errorf("%s is not listed; remove its rows with the tool", c.tool)
			continue
		}
		if !strings.Contains(d, c.phrase) {
			t.Errorf("%s's description no longer says %q; update this table with the description", c.tool, c.phrase)
		}
		if !tests[c.test] {
			t.Errorf("%s claims %q, and %s, the test named for it, does not exist", c.tool, c.phrase, c.test)
		}
	}
}

// snapshot lists every regular file under root with its contents, so a
// test can say exactly what a call wrote, changed or removed.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// changed names every path added, removed or rewritten between two
// snapshots, sorted.
func changed(before, after map[string]string) []string {
	var paths []string
	for p, b := range before {
		if a, ok := after[p]; !ok || a != b {
			paths = append(paths, p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths
}

// TestMCPPlan_WritesOnlyPlanFiles: plan writes its own plan file and
// deletes this stack's stale ones, touches nothing else in the stack, adds
// nothing to the ledger, and says so in next.
func TestMCPPlan_WritesOnlyPlanFiles(t *testing.T) {
	h := newChangeHarness(t)
	ledger := core.Open(h.root)
	head, err := ledger.Head()
	if err != nil {
		t.Fatal(err)
	}

	// A plan the ledger has moved past: made on an older head.
	stale := strings.Repeat("c", 64)
	writeFile(t, planFilePath(h.root, stale), `{"stack": "payments", "parent": "`+strings.Repeat("0", 64)+`"}`)

	before := snapshot(t, h.root)
	// Every plan of this stack the ledger has moved past is due to go,
	// the fixture's own included, and nothing else.
	var stalePaths []string
	for path := range before {
		hash, ok := strings.CutSuffix(strings.TrimPrefix(path, filepath.Join(".ubx", "plans")+string(filepath.Separator)), ".json")
		if !ok || !strings.HasPrefix(path, filepath.Join(".ubx", "plans")) {
			continue
		}
		if draft, err := readPlanFile(h.root, hash); err == nil && draft.Stack == "payments" && draft.Parent != head {
			stalePaths = append(stalePaths, path)
		}
	}
	p := h.plan(t, createWidgetB)
	after := snapshot(t, h.root)

	own := filepath.Join(".ubx", "plans", p.ProposalHash+".json")
	want := append([]string{own}, stalePaths...)
	sort.Strings(want)
	if got := changed(before, after); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("plan changed %v, want exactly its own plan file written and the stale ones removed: %v", got, want)
	}
	if _, ok := after[own]; !ok {
		t.Fatalf("plan file %s was not written", own)
	}
	for _, path := range stalePaths {
		if _, ok := after[path]; ok {
			t.Fatalf("stale plan %s is still there", path)
		}
	}
	if now, _ := ledger.Head(); now != head {
		t.Fatalf("plan moved the ledger head from %s to %s", head, now)
	}
	if _, err := ledger.Read(p.ProposalHash); err == nil {
		t.Fatal("plan put its proposal in the ledger")
	}
	for _, want := range []string{"saved as a file in the stack's .ubx/plans/", fmt.Sprintf("%d older plan file(s)", len(stalePaths)), "deleted",
		"No infrastructure has been changed and nothing has been approved", p.ApprovalURL} {
		if !strings.Contains(p.Next, want) {
			t.Errorf("next does not say %q:\n%s", want, p.Next)
		}
	}

	// With nothing stale, next does not invent a deletion.
	second := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}}},
	})
	if strings.Contains(second.Next, "deleted") {
		t.Errorf("next reports a deletion when there was none:\n%s", second.Next)
	}
}

// brokenProviderStack serves a stack whose only provider path does not
// exist, so any call that tried to reach a provider would fail.
func brokenProviderStack(t *testing.T, root, stack string) *changeHarness {
	t.Helper()
	writeConfig(t, root, `stack = "`+stack+`"

[provider]
path = "`+filepath.Join(t.TempDir(), "no-such-provider")+`"
`)
	return newChangeHarnessFor(t, root, "")
}

func TestMCPState_NeverContactsAProvider(t *testing.T) {
	root, addr := servedFixtureStack(t)
	h := brokenProviderStack(t, root, "payments")
	var out stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": addr}, &out)
	if out.Address != addr || len(out.State) == 0 {
		t.Fatalf("state without a reachable provider: %+v", out)
	}
	// The same server's schema does need the provider, which is what
	// makes the state call above evidence rather than luck.
	if msg := callToolError(t, h.session, "schema", map[string]any{"stack": "payments"}); msg == "" {
		t.Fatal("schema succeeded with no provider")
	}
}

func TestMCPWhy_NeverContactsAProvider(t *testing.T) {
	dir, mergeID, _ := writeRemovedMethodLedger(t)
	h := brokenProviderStack(t, dir, "demo")
	w := h.why(t, map[string]any{"stack": "demo", "subject": mergeID})
	if w.Verdict != verdictNotReverifiable || len(w.Records) != 1 {
		t.Fatalf("why without a reachable provider: %+v", w)
	}
}

// TestMCPWhy_WritesNothing: why across every kind of subject leaves the
// stack root byte-for-byte as it found it.
func TestMCPWhy_WritesNothing(t *testing.T) {
	h := newChangeHarness(t)
	pending := h.plan(t, createWidgetB)
	approved := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}}},
	})
	h.approve(t, approved.ApprovalURL)

	before := snapshot(t, h.root)
	for _, args := range []map[string]any{
		{"subject": pending.ProposalHash},
		{"subject": approved.ProposalHash[:10]},
		{"subject": h.addr},
		{"subject": h.addr, "attribute": "name"},
	} {
		h.why(t, args)
	}
	if got := changed(before, snapshot(t, h.root)); len(got) != 0 {
		t.Fatalf("why changed files in the stack root: %v", got)
	}
}

// TestMCP_Scan_WritesOnlyTheSalt: on a stack with no salt yet, ubx_scan
// creates it, and that is the only change to the stack root.
func TestMCP_Scan_WritesOnlyTheSalt(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	ledgerDir := ubxRoot(t)
	session := connectMCPTestClientServing(t, ledgerDir)

	before := snapshot(t, ledgerDir)
	if _, ok := before[filepath.Join(".ubx", "salt")]; ok {
		t.Fatal("precondition: the fixture already has a salt")
	}
	res := callTool(t, session, "ubx_scan", map[string]any{
		"stack": "payments", "type": "fake_widget", "name": "salt-fixture",
		"lookup":        `{"name":"salt-fixture","tags":{"env":"prod"}}`,
		"provider_path": fakeProviderBinary,
	})
	if res.IsError {
		t.Fatalf("ubx_scan: %s", toolTextContent(t, res))
	}
	got := changed(before, snapshot(t, ledgerDir))
	want := []string{".gitignore", filepath.Join(".ubx", "salt")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ubx_scan changed %v, want only the salt and its .gitignore line: %v", got, want)
	}
}

// TestMCP_ServedToolsAgreeWhetherAnythingIsServed: `ubx mcp` never starts
// with nothing served (TestMCPStartup_*), so no client can reach this
// state. A server built with an empty set anyway still has every tool say
// nothing is served, stacks included: there is no mode where stacks lists
// nothing while the others refuse.
func TestMCP_ServedToolsAgreeWhetherAnythingIsServed(t *testing.T) {
	calls := map[string]map[string]any{
		"ubx_why":     {"query": "payments.fake_widget.a"},
		"ubx_status":  {"stack": "payments"},
		"ubx_history": {"stack": "payments"},
		"ubx_scan":    {"stack": "payments", "type": "fake_widget", "name": "a", "lookup": `{"name":"a"}`},
		"stacks":      {},
		"state":       {"stack": "payments"},
		"schema":      {"stack": "payments"},
		"why":         {"stack": "payments", "subject": "payments.fake_widget.a"},
		"plan":        {"stack": "payments", "intent": map[string]any{}},
		"apply":       {"stack": "payments", "proposal_hash": strings.Repeat("a", 64)},
	}

	unserved := connectMCPTestClient(t)
	for tool, args := range calls {
		if msg := callToolError(t, unserved, tool, args); !strings.Contains(msg, "serves no stacks") || !strings.Contains(msg, "--serve") {
			t.Errorf("%s on a server with nothing served: %s", tool, msg)
		}
	}

	// And served: stacks lists the stack, and none of the others says
	// nothing is served.
	h := newChangeHarness(t)
	var listed stacksJSON
	callToolJSON(t, h.session, "stacks", map[string]any{}, &listed)
	if len(listed.Stacks) != 1 || listed.Stacks[0].Name != "payments" {
		t.Fatalf("stacks on a served server: %+v", listed)
	}
	for tool, args := range calls {
		res := callTool(t, h.session, tool, args)
		if text := toolTextContent(t, res); strings.Contains(text, "serves no stacks") {
			t.Errorf("%s on a served server says nothing is served: %s", tool, text)
		}
	}
}

const billingEntry = `{
  "schema_version": 2, "id": "ID", "stack": "billing", "parent": "PARENT", "kind": "change",
  "intent": {"summary": "a billing widget in the same ledger"},
  "delta": {"creates": [{"stack": "billing", "type": "fake_widget", "name": "invoice", "config": {"name": "invoice"}}]},
  "resolution": {"resolved_at": "2026-08-01T09:00:00Z"},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-08-01T09:05:00Z"},
  "status": "accepted"
}`

// TestMCPState_ProposalsTotalCountsOnlyTheStack: on a ledger holding two
// stacks, state's proposals_total is the named stack's count, and so is
// ubx_status's when it is given a stack.
func TestMCPState_ProposalsTotalCountsOnlyTheStack(t *testing.T) {
	root, _ := servedFixtureStack(t)
	head, err := core.Open(root).Head()
	if err != nil {
		t.Fatal(err)
	}
	writeHandWrittenEntry(t, root, strings.Replace(billingEntry, "PARENT", head, 1), "2026-08-01T09:06:00Z", "invoice")
	chain, err := core.Open(root).Chain()
	if err != nil || len(chain) != 2 {
		t.Fatalf("fixture: want a two-proposal, two-stack chain, got %d (%v)", len(chain), err)
	}

	h := newChangeHarnessFor(t, root, "")
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &st)
	if st.Summary.ProposalsTotal != 1 {
		t.Fatalf("state(payments).proposals_total = %d, want 1: the billing proposal is not payments'", st.Summary.ProposalsTotal)
	}

	res := callTool(t, h.session, "ubx_status", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("ubx_status payments: %s", toolTextContent(t, res))
	}
	if got := res.StructuredContent.(map[string]any)["summary"].(map[string]any)["proposals_total"].(float64); got != 1 {
		t.Errorf("ubx_status payments: proposals_total = %v, want 1", got)
	}
	// billing's proposal sits in payments' ledger, but billing is not
	// served, so ubx_status will not report on it; nor, with no stack
	// named, on the ledger as a whole (ADR 0010).
	for _, stack := range []string{"billing", ""} {
		msg := callToolError(t, h.session, "ubx_status", map[string]any{"stack": stack})
		if !strings.Contains(msg, "Served stacks: payments") {
			t.Errorf("ubx_status stack %q: want a refusal naming the served stacks, got %s", stack, msg)
		}
	}
}
