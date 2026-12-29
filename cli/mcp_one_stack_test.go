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
	"html"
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

// requireSharedRefusal checks one refusal: it is stack's, it says what
// still reads the ledger, it says nothing about the other stack, and it suggests no
// way of separating the two, because there is none.
func requireSharedRefusal(t *testing.T, what, msg, stack string, others ...string) {
	t.Helper()
	for _, want := range []string{`the ledger of stack "` + stack + `" holds proposals of another stack`, "ubx mcp serves only single-stack ledgers", "`ubx verify` and `ubx stats` still read this ledger"} {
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
		for _, want := range []string{root, fmt.Sprintf("other than %q", stack), "ubx mcp serves only single-stack ledgers", "`ubx verify` and `ubx stats` still read it"} {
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
		for _, want := range []string{a, b, "have one ledger", "ubx mcp serves only single-stack ledgers", "`ubx verify` and `ubx stats` still read it"} {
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
	if _, err := loadServedSet([]string{roots["payments"], roots["billing"]}, ubxParts(), &bytes.Buffer{}); err != nil {
		t.Errorf("two stacks in one remote store: %v", err)
	}
}

// TestMCPStartup_RemoteLedgerHoldingAnotherStackIsRefused: a remote store
// keeps a chain per stack, but nothing in the store enforces what is in it.
func TestMCPStartup_RemoteLedgerHoldingAnotherStackIsRefused(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	putInRemote(t, "payments", "billing")
	_, err := loadServedSet([]string{roots["payments"]}, ubxParts(), &bytes.Buffer{})
	if !errors.Is(err, errSharedLedger) || !strings.Contains(err.Error(), roots["payments"]) {
		t.Fatalf("got %v", err)
	}
}

// putInRemote appends a change of stack to chain's ledger in the store
// remoteStacks set up.
func putInRemote(t *testing.T, chain, stack string) {
	t.Helper()
	l := openAt(t, remoteBase+"/"+chain+"/")
	head, err := l.Head()
	if err != nil || head == "" {
		t.Fatalf("fixture: %s has no remote ledger: %q, %v", chain, head, err)
	}
	if _, err := core.Accept(l, stackChange(stack, head, "stray")); err != nil {
		t.Fatal(err)
	}
}

// TestMCPStartup_UnreadableLedgerStillStarts: a ledger that cannot be read
// is not a shared one. The server starts if it is told the name, says so, and the
// calls give the error. Without the name it does not know what it serves.
func TestMCPStartup_UnreadableLedgerStillStarts(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	open := openRemoteLedgerStore
	openRemoteLedgerStore = func(context.Context, string) (*ledgerstore.Store, func() error, error) {
		return nil, nil, errors.New("the store is unreachable")
	}
	var warned bytes.Buffer
	if _, err := loadServedSet([]string{roots["payments"]}, ubxParts(), &warned); err == nil {
		t.Error("it starts, and nothing says what it serves")
	} else {
		saysAll(t, "the refusal", err.Error(), []string{"the store is unreachable", "--serve <name>=" + roots["payments"]})
	}
	served, err := loadServedSet([]string{"payments=" + roots["payments"]}, ubxParts(), &warned)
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
		"plan": {planArgs("payments", createWidgetB), planArgs("payments", map[string]any{
			"intent":    map[string]any{"summary": "no such type"},
			"resources": []any{map[string]any{"type": "no_such_type", "name": "x", "op": "create", "config": map[string]any{}}}})},
		"apply": {{"stack": "payments", "proposal_hash": approved}, {"stack": "payments", "proposal_hash": pending.ProposalHash},
			{"stack": "payments", "proposal_hash": billing}, {"stack": "payments", "proposal_hash": nobodysID}},
		"scan": {{"stack": "payments"}, {"stack": "payments", "address": g.addr}, {"stack": "payments", "address": "payments.fake_widget.nobody"},
			{"stack": "payments", "type": "fake_widget", "name": "found", "lookup": `{"name":"found"}`}},
		"schema": {{"stack": "payments"}, {"stack": "payments", "type": "fake_widget"}},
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
		return planArgs("payments", refExpr("billing.fake_widget."+name))
	})
}

func TestMCPPlan_DependsOnAnotherStackInASharedLedger(t *testing.T) {
	h := newChangeHarness(t)
	becomesShared(t, h.root)
	refusedOnShared(t, h, "plan", func(name string) map[string]any {
		return planArgs("payments", map[string]any{
			"intent": map[string]any{"summary": "a widget after another stack's"},
			"resources": []any{map[string]any{"type": "fake_widget", "name": "reader", "op": "create",
				"config": map[string]any{"name": "reader"}, "depends_on": []any{"billing.fake_widget." + name}}},
		})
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
	requireSharedRefusal(t, "state", callToolError(t, h.session, "state", map[string]any{"stack": "payments"}), "payments", "billing", reader)
}

// outsidePayments is a payments proposal for each way to change address, a
// resource of another stack's, written by hand. Each also changes one of
// payments' own, first. What a proposal says is there now is what the
// ledger at root holds, if it holds the resource.
func outsidePayments(t *testing.T, root, own, address string) map[string]*core.Proposal {
	t.Helper()
	parse := func(s string) core.Address {
		addr, ok := core.ParseAddress(s)
		if !ok {
			t.Fatalf("%s is not an address", s)
		}
		return addr
	}
	mine, theirs := parse(own), parse(address)
	l := core.Open(root)
	recorded := func(addr core.Address) (state, name, lookup json.RawMessage) {
		state, name, lookup = json.RawMessage(`{"name":"x"}`), json.RawMessage(`"x"`), json.RawMessage(`{"name":"x"}`)
		held, found, err := l.FoldState(addr)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			var attrs map[string]json.RawMessage
			if err := json.Unmarshal(held, &attrs); err != nil {
				t.Fatal(err)
			}
			state, name = held, attrs["name"]
			if lookup, _, err = l.LastLookup(addr); err != nil {
				t.Fatal(err)
			}
		}
		return state, name, lookup
	}
	input := func(kind string, addr core.Address) core.ResolutionInput {
		state, _, lookup := recorded(addr)
		hash, err := core.ObservedHash(state)
		if err != nil {
			t.Fatal(err)
		}
		return core.ResolutionInput{Kind: kind, Resource: addr.String(), ObservedHash: hash, Lookup: lookup}
	}
	modify := func(addr core.Address) core.Modification {
		_, name, _ := recorded(addr)
		return core.Modification{Target: addr, Before: map[string]json.RawMessage{"name": name}, After: map[string]json.RawMessage{"name": json.RawMessage(`"y"`)}}
	}
	revert := func(addr core.Address) core.Modification {
		m := modify(addr)
		m.Before, m.After = m.After, m.Before
		return m
	}
	destroy := func(addr core.Address) core.DestroyEntry {
		state, _, _ := recorded(addr)
		return core.DestroyEntry{Address: addr, State: state}
	}
	base := func() *core.Proposal { return stackChange("payments", ledgerHead(t, root), "first") }

	creates := base()
	creates.Delta.Creates = append(creates.Delta.Creates, stackChange(theirs.Stack, "", theirs.Name).Delta.Creates...)
	creates.BlastRadius.Creates = 2

	modifies := base()
	modifies.Delta = core.Delta{Modifies: []core.Modification{modify(mine), modify(theirs)}}
	modifies.BlastRadius = core.BlastRadius{Modifies: 2}
	modifies.Resolution.Inputs = []core.ResolutionInput{input("live_state", mine), input("live_state", theirs)}

	reverts := base()
	*reverts = *modifies
	reverts.Kind = core.KindDriftRevert
	reverts.Delta = core.Delta{Modifies: []core.Modification{revert(mine), revert(theirs)}}

	destroys := base()
	destroys.Delta = core.Delta{Destroys: []core.DestroyEntry{destroy(mine), destroy(theirs)}}
	destroys.BlastRadius = core.BlastRadius{Destroys: 2}
	destroys.Resolution.Inputs = []core.ResolutionInput{input("destroy_target", mine), input("destroy_target", theirs)}

	return map[string]*core.Proposal{"creates": creates, "modifies": modifies, "destroys": destroys, "reverts": reverts}
}

// verbOf is the word a refusal uses for a proposal outsidePayments made.
func verbOf(name string) string {
	if name == "reverts" {
		return "modifies"
	}
	return name
}

// TestMCPApproval_ChangeOutsideTheStackIsRefused: on a ledger that is
// payments' alone, a plan that creates, modifies or destroys billing's
// resource is not offered for approval, and why says it cannot be
// (UBI-333, UBI-331).
func TestMCPApproval_ChangeOutsideTheStackIsRefused(t *testing.T) {
	h := newChangeHarness(t)
	for name, p := range outsidePayments(t, h.root, h.addr, "billing.fake_widget.invoice") {
		hash := h.pending(t, p)
		want := verbOf(name) + ` billing.fake_widget.invoice, which is not in stack "payments"`
		status, body := getPage(t, h.page.URL()+"/approve/payments/"+hash)
		if status == http.StatusOK || strings.Contains(body, "rendered_hash") || !strings.Contains(body, html.EscapeString(want)) {
			t.Errorf("%s: the page offered it: status %d\n%s", name, status, body)
		}
		if w := h.why(t, map[string]any{"subject": hash}); w.Verdict != verdictUnapproved || w.ApprovalURL != "" || !strings.Contains(w.VerdictWhy, want) {
			t.Errorf("%s: why: %s %q: %s", name, w.Verdict, w.ApprovalURL, w.VerdictWhy)
		}
	}
	// The same changes to payments' own resources are offered.
	adopt(t, h.root, paymentsAddr("fake_widget", "second"), `{"name":"second"}`, `{"name":"second"}`)
	for name, p := range outsidePayments(t, h.root, h.addr, "payments.fake_widget.second") {
		if name == "creates" {
			p = outsidePayments(t, h.root, h.addr, "payments.fake_widget.free")[name]
		}
		if status, body := getPage(t, h.page.URL()+"/approve/payments/"+h.pending(t, p)); status != http.StatusOK || !strings.Contains(body, "rendered_hash") {
			t.Errorf("%s, payments' own: status %d\n%s", name, status, body)
		}
	}
}

// TestMCPApproval_ChangeOutsideTheStackOpensNoOtherLedger: the refusal
// comes before the pins are checked.
func TestMCPApproval_ChangeOutsideTheStackOpensNoOtherLedger(t *testing.T) {
	roots, opened := remoteStacks(t, "payments", "billing")
	h := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
	head, err := openAt(t, roots["payments"]).Head()
	if err != nil {
		t.Fatal(err)
	}
	p := stackChange("billing", head, "invoice")
	p.Stack = "payments"
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "cross_stack_pin", Resource: "billing.fake_widget.main", ObservedHash: "sha256:01", PinnedHead: nobodysID, LedgerDir: remoteBase + "/billing/"}}
	*opened = nil
	_, body := getPage(t, h.page.URL()+"/approve/payments/"+h.pending(t, p))
	if !strings.Contains(body, "creates billing.fake_widget.invoice") || len(openedOf(opened, "billing")) != 0 {
		t.Errorf("opened %v:\n%s", *opened, body)
	}
}

// TestMCPApply_ChangeOutsideTheStackIsRefused: one that is already in the
// ledger, accepted before the page refused it or with `ubx accept`, is not
// applied, and no provider is started (UBI-331).
func TestMCPApply_ChangeOutsideTheStackIsRefused(t *testing.T) {
	for _, name := range []string{"creates", "modifies", "destroys", "reverts"} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			l := core.Open(g.root)
			accepted := acceptedUnchecked(t, l, outsidePayments(t, g.root, g.addr, "billing.fake_widget.invoice")[name])
			g.refused(t, accepted.ID, verbOf(name)+` billing.fake_widget.invoice, which is not in stack "payments"`)
		})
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
			crossing := planArgs(c.stack, crossTo(c.cross))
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
			callToolJSON(t, h.session, "plan", planArgs(c.stack, createWidgetB), &own)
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
				"stacks":  {},
				"state":   {"stack": "payments"},
				"history": {"stack": "payments"},
				"scan":    {"stack": "payments"},
				"plan":    planArgs("payments", createWidgetB),
				"apply":   {"stack": "payments", "proposal_hash": own},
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
	payments, _, _, billingAddr := sharedLedger(t)
	for _, args := range [][]string{
		{"verify"},
		{"verify"},
		{"stats"},
		{"scan", "--provider", fakeProviderBinary},
		{"scan", "--provider", fakeProviderBinary},
	} {
		if out, err := runUbx(t, nil, append(args, "--ledger", payments)...); err != nil {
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
	if out, err := runUbx(t, nil, "plan", path, "--provider", fakeProviderBinary, "--ledger", payments); err != nil {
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
		".open": true, "openLedgerNamed": true, "openStack": true, "openStackAt": true, "openStackAnyway": true, "openStackFor": true, "openRemoteLedgerStore": true,
		"core.Open": true, "core.OpenRef": true, "core.OpenStore": true, "core.OpenStoreAt": true,
		"ledgerstore.Open": true, "ledgerstore.New": true,
		// The CLI's scope, which allows an agent any ledger (UBI-331).
		"allowAllLedgers": true, "verifyPins": true,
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
				if n.Sel.Name == "open" { // ledgerPlace.open
					name = ".open"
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
	if !seen[".open"] || !seen["core.OpenStoreAt"] {
		t.Errorf("%s no longer opens a ledger (%v); this test is looking for the wrong names", place, seen)
	}
}

// The served scope refuses before it opens: OpenNeighbour is only asked
// for what Allow allowed, and holds it to the stack either way.
func TestServedScope_OpenNeighbourHoldsTheLedgerToItsStack(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	served, err := loadServedStacks([]string{payments}, ubxParts(), &bytes.Buffer{})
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
