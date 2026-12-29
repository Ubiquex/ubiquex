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

// A server reads the name of a stack once and serves it from one place. Which
// ledger is in that place can change while it runs, so every open looks at whose it
// is.

const anothersLedger = "there is the ledger of another stack now"

// requireOtherStackRefusal checks one refusal: it is stack's, and it says nothing
// about the other stack.
func requireOtherStackRefusal(t *testing.T, what, msg, stack string, others ...string) {
	t.Helper()
	if want := `where stack "` + stack + `" is served from ` + anothersLedger; !strings.Contains(msg, want) {
		t.Errorf("%s: the refusal does not say %q:\n%s", what, want, msg)
	}
	for _, not := range others {
		if strings.Contains(msg, not) {
			t.Errorf("%s: the refusal says %q:\n%s", what, not, msg)
		}
	}
}

// becomesAnothers puts the ledger of stack, with a widget called name, where root's
// is. Its salt and the plans that wait stay.
func becomesAnothers(t *testing.T, root, stack, name string) {
	t.Helper()
	other := stackIn(t, stack)
	approveOnLoopback(t, other, stack, name)
	for _, part := range []string{"ledger", filepath.Join(".ubx", "ledger.lock")} {
		if err := os.RemoveAll(filepath.Join(root, part)); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(other, part), filepath.Join(root, part)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
}

func TestMCPStartup_TwoRootsWithOneLedgerAreRefused(t *testing.T) {
	refused := func(what, a, b string) {
		t.Helper()
		out, err := runUbx(t, nil, "mcp", "--serve", a, "--serve", b)
		requireExitCode(t, err, 2, out)
		for _, want := range []string{strings.TrimPrefix(a, "payments="), strings.TrimPrefix(b, "billing="), "have one ledger, and a ledger is one stack's"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error does not say %q:\n%s", what, want, err)
			}
		}
	}
	// Nothing in it yet, so nothing but the comparison can tell.
	empty, link := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(empty, "ledger"), filepath.Join(empty, ".ubx")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(empty, ".ubx", "ledger.lock"), "")
	shareLedger(t, empty, link)
	refused("empty", "payments="+empty, "billing="+link)

	// Two remote stacks are two ledgers under one base store.
	roots, _ := remoteStacks(t, "payments", "billing")
	if _, err := loadServedSet([]string{roots["payments"], roots["billing"]}, ubxParts(), &bytes.Buffer{}); err != nil {
		t.Errorf("two stacks in one remote store: %v", err)
	}
}

// TestMCPStartup_UnreadableLedgerStillStarts: a ledger that cannot be read
// does not stop the server if it is told the name. It says so, and the calls give the
// error. Without the name it does not know what it serves.
func TestMCPStartup_UnreadableLedgerStillStarts(t *testing.T) {
	roots, _ := remoteStacks(t, "billing")
	open := openRemoteLedgerStore
	openRemoteLedgerStore = func(context.Context, string) (*ledgerstore.Store, func() error, error) {
		return nil, nil, errors.New("the store is unreachable")
	}
	var warned bytes.Buffer
	if _, err := loadServedSet([]string{roots["billing"]}, ubxParts(), &warned); err == nil {
		t.Error("it starts, and nothing says what it serves")
	} else {
		saysAll(t, "the refusal", err.Error(), []string{"the store is unreachable", "--serve <name>=" + roots["billing"]})
	}
	served, err := loadServedSet([]string{"payments=" + roots["billing"]}, ubxParts(), &warned)
	if err != nil {
		t.Fatalf("a store that does not answer stopped the server: %v", err)
	}
	if !strings.Contains(warned.String(), roots["billing"]) || !strings.Contains(warned.String(), "the store is unreachable") {
		t.Errorf("startup did not say it could not check: %q", warned.String())
	}
	session := connectServed(t, served)
	if msg := callToolError(t, session, "history", map[string]any{"stack": "payments"}); !strings.Contains(msg, "the store is unreachable") {
		t.Errorf("history: %s", msg)
	}
	// Back again, and it was the wrong name: the call checks.
	openRemoteLedgerStore = open
	requireOtherStackRefusal(t, "history", callToolError(t, session, "history", map[string]any{"stack": "payments"}), "payments", "billing")
}

// TestMCP_EveryToolRefusesAnotherStacksLedger: another stack's ledger comes to be
// where the server reads payments', and every tool the server registers refuses, in
// the same words, with nothing written and no provider started. A tool that is
// registered and not listed here fails the test: add its calls with the tool. The
// approval page is held to the same.
func TestMCP_EveryToolRefusesAnotherStacksLedger(t *testing.T) {
	g := newApplyGate(t)
	approved := approveOnLoopback(t, g.root, "payments", "own")
	pending := g.plan(t, createWidgetB)
	_, form := getPage(t, pending.ApprovalURL)
	rh, token, _ := formOf(t, form)
	becomesAnothers(t, g.root, "billing", "invoice")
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
			t.Errorf("%s has no case here: show that it refuses the ledger of another stack", tool.Name)
		}
		for _, args := range cases {
			requireOtherStackRefusal(t, fmt.Sprintf("%s %v", tool.Name, args), callToolError(t, g.session, tool.Name, args), "payments", "billing", "invoice", billing)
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
		if !strings.Contains(body, anothersLedger) {
			t.Errorf("the page on %s does not say why:\n%s", hash, body)
		}
	}
	// The form a human already had open is refused too.
	if status, _ := postApproval(t, pending.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther || status == http.StatusOK {
		t.Errorf("the page took an approval for the ledger of another stack: status %d", status)
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("refused calls changed the stack root: %v", got)
	}
	if n := g.launches(t) - launched; n != 0 {
		t.Errorf("refused calls started the provider %d time(s)", n)
	}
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
	made := &core.ProviderRef{Source: fakeSource, Version: fakeVersion}
	input := func(kind string, addr core.Address) core.ResolutionInput {
		state, _, lookup := recorded(addr)
		hash, err := core.ObservedHash(state)
		if err != nil {
			t.Fatal(err)
		}
		return core.ResolutionInput{Kind: kind, Resource: addr.String(), ObservedHash: hash, Lookup: lookup, Provider: made}
	}
	modify := func(addr core.Address) core.Modification {
		_, name, _ := recorded(addr)
		return core.Modification{Target: addr, Before: map[string]json.RawMessage{"name": name}, After: map[string]json.RawMessage{"name": json.RawMessage(`"y"`)}, Provider: made}
	}
	revert := func(addr core.Address) core.Modification {
		m := modify(addr)
		m.Before, m.After, m.Provider = m.After, m.Before, nil
		return m
	}
	destroy := func(addr core.Address) core.DestroyEntry {
		state, _, _ := recorded(addr)
		return core.DestroyEntry{Address: addr, State: state, Provider: made}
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

// TestMCPApply_ChangeOutsideTheStackIsRefused: one that somebody
// wrote into the ledger by hand is not applied, and no provider is started (UBI-331).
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

// TestMCP_NeighbourWithAnotherStacksLedgerIsRefused: billing is served from its own
// place, and another stack's ledger comes to be there. A $cross to billing and a pin
// on it are refused. What payments does on its own is not.
func TestMCP_NeighbourWithAnotherStacksLedgerIsRefused(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	h := newChangeHarnessForRoots(t, payments, billing)
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	crossing := planArgs("payments", crossTo(map[string]any{"ledger_dir": billing, "to": "billing.fake_widget.invoice.name"}))
	var pinned planJSON
	callToolJSON(t, h.session, "plan", crossing, &pinned)
	if status, _ := getPage(t, pinned.ApprovalURL); status != http.StatusOK {
		t.Fatalf("fixture: the page does not offer the plan: %d", status)
	}

	becomesAnothers(t, billing, "audit", "trail")
	requireOtherStackRefusal(t, "plan", callToolError(t, h.session, "plan", crossing), "billing", "audit", "trail")
	w := h.why(t, map[string]any{"subject": pinned.ProposalHash})
	if w.Verdict != verdictUnapproved || w.ApprovalURL != "" {
		t.Errorf("why on the pinned plan: %s %q", w.Verdict, w.ApprovalURL)
	}
	requireOtherStackRefusal(t, "why", w.VerdictWhy, "billing", "audit", "trail")
	status, body := getPage(t, pinned.ApprovalURL)
	if status == http.StatusOK || strings.Contains(body, "rendered_hash") || !strings.Contains(body, anothersLedger) || strings.Contains(body, "audit") {
		t.Errorf("the page on the pinned plan: status %d\n%s", status, body)
	}

	var own planJSON
	callToolJSON(t, h.session, "plan", planArgs("payments", createWidgetB), &own)
	if status, _ := getPage(t, own.ApprovalURL); status != http.StatusOK {
		t.Errorf("a plan that reads no neighbour: status %d", status)
	}
}

// TestMisplacedEntry_EveryCommandAndTool: an entry of another stack that somebody
// put between payments' own. No command and no tool goes by a ledger that has one,
// and `ubx verify` says which entry it is.
func TestMisplacedEntry_EveryCommandAndTool(t *testing.T) {
	g := newApplyGate(t)
	pending := g.plan(t, createWidgetB)
	alsoIn(t, g.root, "billing", "invoice")
	billing := ledgerHead(t, g.root)
	writeHandWrittenEntry(t, g.root, strings.NewReplacer("PARENT", billing, "billing", "payments", "invoice", "own").Replace(billingEntry), "2026-08-01T09:06:00Z", "own")
	own := ledgerHead(t, g.root)
	h := newChangeHarnessForRoots(t, "payments="+g.root)
	before, launched := snapshot(t, g.root), g.launches(t)

	for tool, args := range map[string]map[string]any{
		"stacks": {}, "state": {"stack": "payments"}, "history": {"stack": "payments"}, "scan": {"stack": "payments"},
		"plan": planArgs("payments", createWidgetB), "apply": {"stack": "payments", "proposal_hash": own}, "schema": {"stack": "payments"},
	} {
		if msg := callToolError(t, h.session, tool, args); !strings.Contains(msg, core.ErrMisplacedEntry.Error()) || !strings.Contains(msg, billing) {
			t.Errorf("%s: %s", tool, msg)
		}
	}
	if w := h.why(t, map[string]any{"subject": g.addr}); w.Verdict != verdictFailed || w.ChainIntact || len(w.Findings) != 1 || w.Findings[0].Kind != core.FindingMisplacedEntry {
		t.Errorf("why: %+v", w)
	}
	if status, body := getPage(t, h.page.URL()+"/approve/payments/"+pending.ProposalHash); status == http.StatusOK || strings.Contains(body, "rendered_hash") {
		t.Errorf("the page offers a plan: status %d\n%s", status, body)
	}
	for _, args := range [][]string{{"stats"}, {"scan"}, {"ship", own, "--yes"}, {"revert-plan", own}, {"promote", own, "--to", t.TempDir()}, {"plan", intentOf(t, "payments", vaultAs("c", "create", obj{"note": "one"}))}} {
		flag := "--ledger"
		if args[0] == "promote" {
			flag = "--from"
		}
		out, err := runUbx(t, nil, append(args, flag, g.root)...)
		if exitCode(err) != 2 || !strings.Contains(errText(err), core.ErrMisplacedEntry.Error()) || !strings.Contains(errText(err), "Run `ubx verify`") {
			t.Errorf("ubx %v: exit %d, %v\n%s", args, exitCode(err), err, out)
		}
	}
	out, err := runUbx(t, nil, "verify", "--ledger", g.root)
	if exitCode(err) != 1 || !strings.Contains(out, core.FindingMisplacedEntry) || !strings.Contains(out, "of another stack than the first entry") {
		t.Errorf("ubx verify: exit %d, %v\n%s", exitCode(err), err, out)
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("this changed the ledger: %v", got)
	}
	if n := g.launches(t) - launched; n != 0 {
		t.Errorf("this started the provider %d time(s)", n)
	}
}

// TestSettingsWithoutSettings_VerifyAndWhy: a settings entry without settings, which
// only a hand can write, and later settings after it. ubx verify and why say which
// entry it is.
func TestSettingsWithoutSettings_VerifyAndWhy(t *testing.T) {
	for name, before := range map[string]func(*testing.T, *core.Ledger) string{
		"the first entry": func(*testing.T, *core.Ledger) string { return "" },
		"a later entry":   func(t *testing.T, l *core.Ledger) string { return begun(t, l, "payments") },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"ledger/proposals", ".ubx"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			parent := before(t, core.Open(root))
			var empty string
			for _, settings := range []*core.SettingsChange{nil, {Before: &core.StackSettings{}, After: core.StackSettings{Secrets: []string{"db"}}}} {
				p := acceptedOf(t, named(t, core.Open(root), &core.Proposal{
					SchemaVersion: core.SchemaVersion, Stack: "payments", Parent: parent, Kind: core.KindSettings, Settings: settings,
					Resolution: core.Resolution{ResolvedAt: "2026-12-20T00:00:00Z"}, CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage("0")},
				}))
				writeFile(t, filepath.Join(root, "ledger", "proposals", p.ID+".prop.json"), asJSON(t, p))
				writeFile(t, filepath.Join(root, ".ubx", "ledger.lock"), p.ID+"\n")
				if parent = p.ID; settings == nil {
					empty = p.ID
				}
			}

			out, err := runUbx(t, nil, "verify", "--ledger", root)
			if exitCode(err) != 1 || !strings.Contains(out, empty+": "+core.FindingMisplacedEntry) {
				t.Errorf("ubx verify: exit %d, %v\n%s", exitCode(err), err, out)
			}
			h := newChangeHarnessForRoots(t, "payments="+root)
			w := h.why(t, map[string]any{"subject": parent})
			if w.ChainIntact || w.Verdict != verdictFailed || len(w.Findings) == 0 || w.Findings[0].Kind != core.FindingMisplacedEntry || w.Findings[0].ProposalID != empty {
				t.Errorf("why: %+v", w)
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

			h := newChangeHarnessFor(t, "payments="+root, "")
			for tool, args := range map[string]map[string]any{
				"stacks":  {},
				"state":   {"stack": "payments"},
				"history": {"stack": "payments"},
				"scan":    {"stack": "payments"},
				"plan":    planArgs("payments", createWidgetB),
				"apply":   {"stack": "payments", "proposal_hash": own},
			} {
				msg := callToolError(t, h.session, tool, args)
				if !strings.Contains(msg, strings.TrimPrefix(want.Error(), "chain: ")) || strings.Contains(msg, anothersLedger) {
					t.Errorf("%s: %s\nwant the ledger's own error: %s", tool, msg, want)
				}
			}
			if w := h.why(t, map[string]any{"subject": addr}); w.Verdict != verdictFailed || w.ChainIntact || len(w.Findings) == 0 {
				t.Errorf("why: %+v", w)
			}
		})
	}
}

// TestMCP_LedgersAreOpenedInOnePlace: mcp_ledger.go is the only MCP file,
// the approval package included, that opens a ledger. Everything else goes
// through servedStack.openLedger or the served scope, so a new tool gets the check without knowing of it. What a tool answers is
// TestMCP_EveryToolRefusesAnotherStacksLedger's.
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
			t.Errorf("%s uses %s: an MCP ledger is opened only in %s, which checks whose it is. Use st.openLedger", fset.Position(n.Pos()), name, place)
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
	becomesAnothers(t, payments, "billing", "invoice")
	var scope resolver.LedgerScope = served.ledgerScope()
	if _, _, err := scope.OpenNeighbour(context.Background(), "payments", payments); err == nil || !strings.Contains(err.Error(), anothersLedger) {
		t.Errorf("got %v", err)
	}
}
