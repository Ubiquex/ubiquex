package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-334, ADR 0011: MCP serves a stack only from a ledger that holds that
// stack and no other. The check is made at startup and again on every
// open, a neighbour's included.

// requireSharedRefusal checks one refusal: it is stack's, it says the CLI
// still works, it says nothing about the other stack, and it suggests no
// way of separating the two, because there is none.
func requireSharedRefusal(t *testing.T, what, msg, stack string, others ...string) {
	t.Helper()
	for _, want := range []string{`the ledger of stack "` + stack + `" holds proposals of another stack`, "ubx mcp serves only single-stack ledgers", "the ubx CLI still works on this ledger"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%s: the refusal does not say %q:\n%s", what, want, msg)
		}
	}
	for _, not := range append(others, "split", "separate", "migrat") {
		if strings.Contains(msg, not) {
			t.Errorf("%s: the refusal says %q:\n%s", what, not, msg)
		}
	}
}

func TestMCPStartup_SharedLedgerIsRefusedBeforeTheHandshake(t *testing.T) {
	payments, _, _, _ := sharedLedger(t)
	renamed, _ := servedFixtureStack(t)
	writeConfig(t, renamed, "stack = \"renamed\"\n")

	refused := func(what, root, stack string, args ...string) {
		t.Helper()
		out, err := runUbx(t, nil, append([]string{"mcp"}, args...)...)
		requireExitCode(t, err, 2, out)
		for _, want := range []string{root, fmt.Sprintf("other than %q", stack), "ubx mcp serves only single-stack ledgers", "The ubx CLI still works on this one"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error does not say %q:\n%s", what, want, err)
			}
		}
		for _, not := range []string{"billing", "split", "separate", "migrat"} {
			if strings.Contains(err.Error(), not) {
				t.Errorf("%s: the error says %q:\n%s", what, not, err)
			}
		}
		if out != "" {
			t.Errorf("%s: something was written before the refusal: %q", what, out)
		}
	}
	refused("--serve", payments, "payments", "--serve", payments)
	refused("a second root", payments, "payments", "--serve", billingStack(t), "--serve", payments)
	refused("a config renamed since", renamed, "renamed", "--serve", renamed)
	withConfigSearchDir(t, payments)
	refused("the working directory", payments, "payments")
}

func TestMCPStartup_TwoRootsWithOneLedgerAreRefused(t *testing.T) {
	config := func(root, stack string) {
		writeConfig(t, root, "stack = \""+stack+"\"\n")
	}
	refused := func(what, a, b string) {
		t.Helper()
		out, err := runUbx(t, nil, "mcp", "--serve", a, "--serve", b)
		requireExitCode(t, err, 2, out)
		for _, want := range []string{a, b, "have the same ledger", "ubx mcp serves only single-stack ledgers", "The ubx CLI still works"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error does not say %q:\n%s", what, want, err)
			}
		}
	}
	payments, _ := servedFixtureStack(t)
	billing := t.TempDir()
	shareLedger(t, payments, billing)
	config(billing, "billing")
	refused("holding payments alone", payments, billing)

	// Nothing in it yet, so nothing but the comparison can tell.
	empty, link := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(empty, "ledger"), filepath.Join(empty, ".ubx")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(empty, ".ubx", "ledger.lock"), "")
	shareLedger(t, empty, link)
	config(empty, "payments")
	config(link, "billing")
	refused("empty", empty, link)

	// Two remote stacks are two ledgers under one base store.
	roots, _ := remoteStacks(t, "payments", "billing")
	if _, err := loadServedSet([]string{roots["payments"], roots["billing"]}, &bytes.Buffer{}); err != nil {
		t.Errorf("two stacks in one remote store: %v", err)
	}
}

// TestMCPStartup_RemoteLedgerHoldingAnotherStackIsRefused: a remote store
// keeps a chain per stack, but nothing in the store enforces what is in it.
func TestMCPStartup_RemoteLedgerHoldingAnotherStackIsRefused(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	putInRemote(t, "payments", "billing")
	_, err := loadServedSet([]string{roots["payments"]}, &bytes.Buffer{})
	if !errors.Is(err, errSharedLedger) || !strings.Contains(err.Error(), roots["payments"]) {
		t.Fatalf("got %v", err)
	}
}

// putInRemote appends a change of stack to chain's ledger in the store
// remoteStacks set up.
func putInRemote(t *testing.T, chain, stack string) {
	t.Helper()
	uri, err := ledgerstore.WithStack(remoteStoreName, chain)
	if err != nil {
		t.Fatal(err)
	}
	store, _, err := openRemoteLedgerStore(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	l := core.OpenStore(store)
	head, err := l.Head()
	if err != nil || head == "" {
		t.Fatalf("fixture: %s has no remote ledger: %q, %v", chain, head, err)
	}
	if _, err := core.Accept(l, stackChange(stack, head, "stray")); err != nil {
		t.Fatal(err)
	}
}

// TestMCPStartup_UnreadableLedgerStillStarts: a ledger that cannot be read
// is not a shared one. The server starts as it did, says so, and the calls
// give the error.
func TestMCPStartup_UnreadableLedgerStillStarts(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	open := openRemoteLedgerStore
	openRemoteLedgerStore = func(context.Context, string) (*ledgerstore.Store, func() error, error) {
		return nil, nil, errors.New("the store is unreachable")
	}
	var warned bytes.Buffer
	served, err := loadServedSet([]string{roots["payments"]}, &warned)
	if err != nil {
		t.Fatalf("a store that does not answer stopped the server: %v", err)
	}
	if !strings.Contains(warned.String(), roots["payments"]) || !strings.Contains(warned.String(), "the store is unreachable") {
		t.Errorf("startup did not say it could not check: %q", warned.String())
	}
	session := connectServed(t, served)
	if msg := callToolError(t, session, "history", map[string]any{"stack": "payments"}); !strings.Contains(msg, "the store is unreachable") {
		t.Errorf("history: %s", msg)
	}
	// Back again, and shared by now: the call checks.
	openRemoteLedgerStore = open
	putInRemote(t, "payments", "billing")
	requireSharedRefusal(t, "history", callToolError(t, session, "history", map[string]any{"stack": "payments"}), "payments", "billing")
}

// becomesShared puts billing's invoice in root's chain while a server is
// already serving it.
func becomesShared(t *testing.T, root string) (billingAddr string) {
	t.Helper()
	billingAddr = seedShippedWidget(t, root, "billing", "invoice")
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	return billingAddr
}

// TestMCP_EveryToolRefusesASharedLedger: the ledger comes to hold a second
// stack after the server started, and every tool the server registers
// refuses, in the same words, with nothing written and no provider
// started. A tool that is registered and not listed here fails the test:
// add its calls with the tool. The approval page is held to the same.
func TestMCP_EveryToolRefusesASharedLedger(t *testing.T) {
	g := newApplyGate(t)
	approved := approveOnLoopback(t, g.root, "payments", "own")
	pending := g.plan(t, createWidgetB)
	_, form := getPage(t, pending.ApprovalURL)
	rh, token, _ := formOf(t, form)
	becomesShared(t, g.root)
	billing := ledgerHead(t, g.root)

	calls := map[string][]map[string]any{
		"stacks":  {{}, {"include_destroyed": true}},
		"state":   {{"stack": "payments"}, {"stack": "payments", "address": g.addr}},
		"history": {{"stack": "payments"}, {"stack": "payments", "before": approved}, {"stack": "payments", "before": billing}},
		"why": {{"stack": "payments", "subject": g.addr}, {"stack": "payments", "subject": approved}, {"stack": "payments", "subject": approved[:12]},
			{"stack": "payments", "subject": pending.ProposalHash}, {"stack": "payments", "subject": billing}, {"stack": "payments", "subject": nobodysID}},
		// The second is refused by the intent alone, before any fold.
		"plan": {{"stack": "payments", "intent": createWidgetB}, {"stack": "payments", "intent": map[string]any{
			"intent":    map[string]any{"summary": "no such type"},
			"resources": []any{map[string]any{"type": "no_such_type", "name": "x", "op": "create", "config": map[string]any{}}}}}},
		"apply": {{"stack": "payments", "proposal_hash": approved}, {"stack": "payments", "proposal_hash": pending.ProposalHash},
			{"stack": "payments", "proposal_hash": billing}, {"stack": "payments", "proposal_hash": nobodysID}},
		"ubx_why":     {{"query": g.addr}, {"stack": "payments", "query": approved}, {"stack": "payments", "query": billing}, {"stack": "payments", "query": nobodysID}},
		"ubx_status":  {{"stack": "payments"}, {"stack": "payments", "drift": true}},
		"ubx_history": {{"stack": "payments"}},
		"ubx_scan":    {{"stack": "payments", "type": "fake_widget", "name": "mcp-fixture", "lookup": `{"name":"mcp-fixture"}`}},
		"scan": {{"stack": "payments"}, {"stack": "payments", "address": g.addr}, {"stack": "payments", "address": "payments.fake_widget.nobody"},
			{"stack": "payments", "type": "fake_widget", "name": "found", "lookup": `{"name":"found"}`}},
		// schema answers from the provider and opens no ledger.
		"schema": nil,
	}
	res, err := g.session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	before, launched := snapshot(t, g.root), g.launches(t)
	for _, tool := range res.Tools {
		cases, ok := calls[tool.Name]
		if !ok {
			t.Errorf("%s has no case here: show that it refuses a ledger holding a second stack", tool.Name)
		}
		for _, args := range cases {
			requireSharedRefusal(t, fmt.Sprintf("%s %v", tool.Name, args), callToolError(t, g.session, tool.Name, args), "payments", "billing", "invoice", billing)
		}
	}
	for _, hash := range []string{pending.ProposalHash, approved, billing, nobodysID} {
		status, body := getPage(t, g.page.URL()+"/approve/payments/"+hash)
		if status == http.StatusOK || strings.Contains(body, "rendered_hash") {
			t.Errorf("the page on %s: status %d\n%s", hash, status, body)
		}
		for _, not := range []string{"billing", "invoice"} {
			if strings.Contains(strings.ReplaceAll(body, hash, "<hash>"), not) {
				t.Errorf("the page on %s says %q:\n%s", hash, not, body)
			}
		}
		if !strings.Contains(body, "single-stack ledgers") {
			t.Errorf("the page on %s does not say why:\n%s", hash, body)
		}
	}
	// The form a human already had open is refused too.
	if status, _ := postApproval(t, pending.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther || status == http.StatusOK {
		t.Errorf("the page took an approval on a shared ledger: status %d", status)
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("refused calls changed the stack root: %v", got)
	}
	if n := g.launches(t) - launched; n != 0 {
		t.Errorf("refused calls started the provider %d time(s)", n)
	}
}

// The four gaps UBI-333 found and left open. Each was a way to learn or
// change something of billing's through payments, and each needed a shared
// ledger.

func refExpr(address string) map[string]any {
	return map[string]any{
		"intent": map[string]any{"summary": "a widget named after another stack's"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "reader", "op": "create",
			"config": map[string]any{"name": map[string]any{"$ref": map[string]any{"to": address + ".name"}}}}},
	}
}

// refusedOnShared makes the call about a resource billing holds and about
// one it does not, and requires the same refusal and no written plan.
func refusedOnShared(t *testing.T, h *changeHarness, tool string, args func(name string) map[string]any) {
	t.Helper()
	before := snapshot(t, h.root)
	requireSharedRefusal(t, tool, refusedAlike(t, h.session, tool, args), "payments", "billing", "invoice")
	if got := changed(before, snapshot(t, h.root)); len(got) != 0 {
		t.Errorf("a refused %s changed the stack root: %v", tool, got)
	}
}

func TestMCPPlan_RefToAnotherStackInASharedLedger(t *testing.T) {
	h := newChangeHarness(t)
	becomesShared(t, h.root)
	refusedOnShared(t, h, "plan", func(name string) map[string]any {
		return map[string]any{"stack": "payments", "intent": refExpr("billing.fake_widget." + name)}
	})
}

func TestMCPPlan_DependsOnAnotherStackInASharedLedger(t *testing.T) {
	h := newChangeHarness(t)
	becomesShared(t, h.root)
	refusedOnShared(t, h, "plan", func(name string) map[string]any {
		return map[string]any{"stack": "payments", "intent": map[string]any{
			"intent": map[string]any{"summary": "a widget after another stack's"},
			"resources": []any{map[string]any{"type": "fake_widget", "name": "reader", "op": "create",
				"config": map[string]any{"name": "reader"}, "depends_on": []any{"billing.fake_widget." + name}}},
		}}
	})
}

// destroysBilling is a payments plan, filed by hand, that destroys address.
func destroysBilling(t *testing.T, root, address string) string {
	t.Helper()
	addr, ok := core.ParseAddress(address)
	if !ok {
		t.Fatalf("%s is not an address", address)
	}
	p := stackChange("payments", ledgerHead(t, root), "x")
	p.Delta = core.Delta{Destroys: []core.DestroyEntry{{Address: addr, State: json.RawMessage(`{"name":"invoice-widget"}`)}}}
	p.BlastRadius = core.BlastRadius{Destroys: 1}
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "destroy_target", Resource: address, ObservedHash: "sha256:01"}}
	return savePlan(t, root, p)
}

func TestMCPApproval_HandWrittenDestroyInASharedLedger(t *testing.T) {
	h := newChangeHarness(t)
	hash := destroysBilling(t, h.root, becomesShared(t, h.root))
	requireSharedRefusal(t, "why", callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": hash}), "payments", "invoice")
	requireSharedRefusal(t, "apply", callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash}), "payments", "invoice")
	if status, body := getPage(t, h.page.URL()+"/approve/payments/"+hash); status == http.StatusOK || strings.Contains(body, "rendered_hash") || !strings.Contains(body, "single-stack ledgers") {
		t.Errorf("the page offered it: status %d\n%s", status, body)
	}
}

func TestMCPState_ProposalOfAnotherStackInASharedLedger(t *testing.T) {
	h := newChangeHarness(t)
	pinAcross(t, h.root, "billing", h.root, h.addr)
	reader := ledgerHead(t, h.root)
	for _, tool := range []string{"state", "ubx_status"} {
		requireSharedRefusal(t, tool, callToolError(t, h.session, tool, map[string]any{"stack": "payments"}), "payments", "billing", reader)
	}
}

// TestMCPApproval_DestroyOutsideTheStackIsRefused: on a ledger that is
// payments' alone, a plan file that destroys billing's resource, as plan
// could write before UBI-333 or as a hand can, is not offered for
// approval, and why says it cannot be.
func TestMCPApproval_DestroyOutsideTheStackIsRefused(t *testing.T) {
	h := newChangeHarness(t)
	hash := destroysBilling(t, h.root, "billing.fake_widget.invoice")
	const want = "destroys billing.fake_widget.invoice, which is not one of stack payments&#39;s resources"
	status, body := getPage(t, h.page.URL()+"/approve/payments/"+hash)
	if status == http.StatusOK || strings.Contains(body, "rendered_hash") || !strings.Contains(body, want) {
		t.Errorf("the page offered it: status %d\n%s", status, body)
	}
	if w := h.why(t, map[string]any{"subject": hash}); w.Verdict != verdictUnapproved || w.ApprovalURL != "" || !strings.Contains(w.VerdictWhy, strings.ReplaceAll(want, "&#39;", "'")) {
		t.Errorf("why: %s %q: %s", w.Verdict, w.ApprovalURL, w.VerdictWhy)
	}
	// Its own resource, filed the same way, is offered.
	own := destroysBilling(t, h.root, h.addr)
	if status, body := getPage(t, h.page.URL()+"/approve/payments/"+own); status != http.StatusOK || !strings.Contains(body, "rendered_hash") {
		t.Errorf("payments' own destroy: status %d\n%s", status, body)
	}
}

// TestMCP_NeighbourWithASharedLedgerIsRefused: billing is served from its
// own ledger, and that ledger comes to hold a third stack. A $cross to
// billing and a pin on it are refused; what payments does on its own is
// not.
func TestMCP_NeighbourWithASharedLedgerIsRefused(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	git := billingStack(t)
	remote, _ := remoteStacks(t, "orders", "billing")
	for name, c := range map[string]struct {
		stack string
		roots []string
		cross map[string]any
		share func()
	}{
		"git": {"payments", []string{payments, git}, map[string]any{"ledger_dir": git, "to": "billing.fake_widget.invoice.name"},
			func() { approveOnLoopback(t, git, "audit", "trail") }},
		"remote": {"orders", []string{remote["orders"], remote["billing"]}, map[string]any{"stack": "billing", "to": "billing.fake_widget.main.name"},
			func() { putInRemote(t, "billing", "audit") }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newChangeHarnessForRoots(t, c.roots...)
			crossing := map[string]any{"stack": c.stack, "intent": crossTo(c.cross)}
			var pinned planJSON
			callToolJSON(t, h.session, "plan", crossing, &pinned)
			if status, _ := getPage(t, pinned.ApprovalURL); status != http.StatusOK {
				t.Fatalf("fixture: the page does not offer the plan: %d", status)
			}

			c.share()
			requireSharedRefusal(t, "plan", callToolError(t, h.session, "plan", crossing), "billing", "audit", "trail")
			w := h.why(t, map[string]any{"stack": c.stack, "subject": pinned.ProposalHash})
			if w.Verdict != verdictUnapproved || w.ApprovalURL != "" {
				t.Errorf("why on the pinned plan: %s %q", w.Verdict, w.ApprovalURL)
			}
			requireSharedRefusal(t, "why", w.VerdictWhy, "billing", "audit", "trail")
			status, body := getPage(t, pinned.ApprovalURL)
			if status == http.StatusOK || strings.Contains(body, "rendered_hash") || !strings.Contains(body, "single-stack ledgers") || strings.Contains(body, "audit") {
				t.Errorf("the page on the pinned plan: status %d\n%s", status, body)
			}

			var own planJSON
			callToolJSON(t, h.session, "plan", map[string]any{"stack": c.stack, "intent": createWidgetB}, &own)
			if status, _ := getPage(t, own.ApprovalURL); status != http.StatusOK {
				t.Errorf("a plan that reads no neighbour: status %d", status)
			}
		})
	}
}

// TestMCP_AlteredEntryKeepsItsOwnError: an entry whose stack field was
// rewritten to billing no longer hashes to its id, and one cut short does
// not parse. Neither is called another stack's: the server starts, and the
// tools give the error the ledger gives.
func TestMCP_AlteredEntryKeepsItsOwnError(t *testing.T) {
	for name, edit := range map[string]func(string) string{
		"altered":   func(s string) string { return strings.Replace(s, `"stack": "payments"`, `"stack": "billing"`, 1) },
		"truncated": func(s string) string { return s[:len(s)/2] },
	} {
		t.Run(name, func(t *testing.T) {
			root, addr := servedFixtureStack(t)
			first := ledgerHead(t, root)
			own := approveOnLoopback(t, root, "payments", "own")
			path := filepath.Join(root, "ledger", "proposals", first+".prop.json")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if edit(string(b)) == string(b) {
				t.Fatal("fixture: the edit changed nothing")
			}
			writeFile(t, path, edit(string(b)))
			_, want := core.Open(root).Chain()
			if want == nil {
				t.Fatal("fixture: the chain still reads")
			}

			h := newChangeHarnessFor(t, root, "")
			for tool, args := range map[string]map[string]any{
				"stacks":      {},
				"state":       {"stack": "payments"},
				"history":     {"stack": "payments"},
				"scan":        {"stack": "payments"},
				"plan":        {"stack": "payments", "intent": createWidgetB},
				"apply":       {"stack": "payments", "proposal_hash": own},
				"ubx_why":     {"query": addr},
				"ubx_status":  {"stack": "payments"},
				"ubx_history": {"stack": "payments"},
				"ubx_scan":    {"stack": "payments", "type": "fake_widget", "name": "x", "lookup": `{"name":"x"}`},
			} {
				msg := callToolError(t, h.session, tool, args)
				if !strings.Contains(msg, strings.TrimPrefix(want.Error(), "chain: ")) || strings.Contains(msg, "single-stack") {
					t.Errorf("%s: %s\nwant the ledger's own error: %s", tool, msg, want)
				}
			}
			if w := h.why(t, map[string]any{"subject": addr}); w.Verdict != verdictFailed || w.ChainIntact || len(w.Findings) == 0 {
				t.Errorf("why: %+v", w)
			}
		})
	}
}

// TestCLI_StillWorksOnASharedLedger: ADR 0011 is about MCP. The refusals
// send a person to the CLI, so it has to work there.
func TestCLI_StillWorksOnASharedLedger(t *testing.T) {
	payments, paymentsAddr, _, billingAddr := sharedLedger(t)
	for _, args := range [][]string{
		{"status", "--stack", "payments"},
		{"history", "--stack", "payments"},
		{"why", paymentsAddr},
		{"why", billingAddr},
		{"verify"},
	} {
		if out, err := runUbx(t, nil, append(args, "--ledger-dir", payments)...); err != nil {
			t.Errorf("ubx %v: %v\n%s", args, err, out)
		}
	}
	// A plan, its approval and its ship, in each of the two stacks.
	for _, stack := range []string{"payments", "billing"} {
		seedShippedWidget(t, payments, stack, "later")
	}
	// And a $ref across the two, which only MCP refuses.
	path := filepath.Join(t.TempDir(), "intent.json")
	intent := refExpr(billingAddr)
	intent["schema_version"], intent["kind"], intent["stack"] = 1, "ubx:intent/v1", "payments"
	writeIntentFile(t, path, intent)
	if out, err := runUbx(t, nil, "plan", path, "--provider", fakeProviderBinary, "--ledger-dir", payments); err != nil {
		t.Errorf("ubx plan with a $ref to billing: %v\n%s", err, out)
	}
}

// TestMCP_LedgersAreOpenedInOnePlace: mcp_ledger.go is the only MCP file,
// the approval package included, that opens a ledger. Everything else goes
// through servedStack.openLedger, openLedgerToFold or the served scope, so
// a new tool gets the check without knowing of it. What a tool answers is
// TestMCP_EveryToolRefusesASharedLedger's.
func TestMCP_LedgersAreOpenedInOnePlace(t *testing.T) {
	const place = "mcp_ledger.go"
	openers := map[string]bool{
		"openLedgerForStack": true, "openRemoteLedgerStore": true,
		"core.Open": true, "core.OpenRef": true, "core.OpenStore": true, "core.OpenStoreForStack": true,
		"ledgerstore.Open": true, "ledgerstore.New": true,
	}
	files, err := filepath.Glob("mcp*.go")
	if err != nil {
		t.Fatal(err)
	}
	page, err := filepath.Glob(filepath.Join("..", "approval", "*.go"))
	if err != nil || len(page) == 0 {
		t.Fatalf("approval package: %v, %v", page, err)
	}
	seen := map[string]bool{}
	for _, f := range append(files, page...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			var name string
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if pkg, ok := n.X.(*ast.Ident); ok {
					name = pkg.Name + "." + n.Sel.Name
				}
			case *ast.Ident:
				name = n.Name
			}
			if !openers[name] {
				return true
			}
			if f == place {
				seen[name] = true
				return true
			}
			t.Errorf("%s uses %s: an MCP ledger is opened only in %s, which checks that it holds one stack. Use st.openLedger", fset.Position(n.Pos()), name, place)
			return true
		})
	}
	if !seen["openLedgerForStack"] || !seen["core.OpenRef"] {
		t.Errorf("%s no longer opens a served stack's ledger and a neighbour's (%v); this test is looking for the wrong names", place, seen)
	}
}

// The served scope refuses before it opens: OpenNeighbour is only asked
// for what Allow allowed, and holds it to the stack either way.
func TestServedScope_OpenNeighbourHoldsTheLedgerToItsStack(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	served, err := loadServedStacks([]string{payments}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	becomesShared(t, payments)
	var scope resolver.LedgerScope = served.ledgerScope()
	if _, _, err := scope.OpenNeighbour(context.Background(), "payments", payments, false); !errors.Is(err, errSharedLedger) {
		t.Errorf("a caller that does not fold: %v", err)
	}
	l, closeLedger, err := scope.OpenNeighbour(context.Background(), "payments", payments, true)
	if err != nil {
		t.Fatalf("a caller that folds is checked by its fold: %v", err)
	}
	defer closeLedger()
	if _, _, err := l.FoldState(core.Address{Stack: "payments", Type: "fake_widget", Name: "x"}); !errors.Is(err, errSharedLedger) {
		t.Errorf("its fold: %v", err)
	}
}
