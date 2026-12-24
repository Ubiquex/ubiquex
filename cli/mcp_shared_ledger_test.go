package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-333, ADR 0010: the scope is the stack, not the directory. Each test
// has billing's resources in payments' own git-local ledger, and asks for
// one through payments: by destroying it, by reading it with a $cross, by
// a pin on it, or by why on an address it touched. Unserved, the call is
// refused in words that do not depend on what billing holds.

// shareLedger makes other a second stack root over owner's ledger: one
// ledger, two roots, by symlink.
func shareLedger(t *testing.T, owner, other string) {
	t.Helper()
	if _, err := core.Open(owner).Salt(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(other, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"ledger", filepath.Join(".ubx", "ledger.lock"), filepath.Join(".ubx", "salt")} {
		if err := os.Symlink(filepath.Join(owner, path), filepath.Join(other, path)); err != nil {
			t.Fatal(err)
		}
	}
}

// sharedLedger is payments' root with billing's invoice, really created,
// in the same ledger, and a root of billing's own over that ledger, for
// the tests that serve it.
func sharedLedger(t *testing.T) (payments, paymentsAddr, billing, billingAddr string) {
	t.Helper()
	payments, paymentsAddr = servedFixtureStack(t)
	billingAddr = seedShippedWidget(t, payments, "billing", "invoice")
	billing = t.TempDir()
	shareLedger(t, payments, billing)
	writeConfig(t, billing, "stack = \"billing\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	return payments, paymentsAddr, billing, billingAddr
}

func destroyIntent(addr string) map[string]any {
	return map[string]any{"intent": map[string]any{"summary": "remove it"}, "destroys": []any{addr}}
}

// refusedAlike calls tool twice, with an address billing holds and with
// one it does not, and returns the refusal once both are the same.
func refusedAlike(t *testing.T, session *mcp.ClientSession, tool string, args func(name string) map[string]any) string {
	t.Helper()
	held := strings.ReplaceAll(callToolError(t, session, tool, args("invoice")), "invoice", "<name>")
	unknown := strings.ReplaceAll(callToolError(t, session, tool, args("nothing")), "nothing", "<name>")
	if held != unknown {
		t.Errorf("the refusal says whether billing holds the resource:\n%s\n%s", held, unknown)
	}
	return held
}

func TestMCPPlan_DestroyInAnotherStackIsRefused(t *testing.T) {
	payments, paymentsAddr, billing, billingAddr := sharedLedger(t)
	unserved := newChangeHarnessForRoots(t, payments)
	both := newChangeHarnessForRoots(t, payments, billing)
	before := snapshot(t, payments)

	for served, h := range map[string]*changeHarness{"payments": unserved, "billing, payments": both} {
		msg := refusedAlike(t, h.session, "plan", func(name string) map[string]any {
			return map[string]any{"stack": "payments", "intent": destroyIntent("billing.fake_widget." + name)}
		})
		for _, want := range []string{"can only target its own stack", "Served stacks: " + served + "."} {
			if !strings.Contains(msg, want) {
				t.Errorf("serving %s: the refusal does not say %q:\n%s", served, want, msg)
			}
		}
	}
	if got := changed(before, snapshot(t, payments)); len(got) != 0 {
		t.Errorf("refused plans changed the stack root: %v", got)
	}

	// Each stack still plans its own destroy, on the same ledger.
	for stack, addr := range map[string]string{"payments": paymentsAddr, "billing": billingAddr} {
		var out planJSON
		callToolJSON(t, both.session, "plan", map[string]any{"stack": stack, "intent": destroyIntent(addr)}, &out)
		if out.BlastRadius.Destroys != 1 {
			t.Errorf("%s destroying its own %s: %+v", stack, addr, out.BlastRadius)
		}
	}
}

// TestPlan_DestroyInAnotherStackIsRefused: the CLI resolves the same way.
func TestPlan_DestroyInAnotherStackIsRefused(t *testing.T) {
	payments, _, _, billingAddr := sharedLedger(t)
	path := filepath.Join(t.TempDir(), "intent.json")
	intent := destroyIntent(billingAddr)
	intent["schema_version"], intent["kind"], intent["stack"] = 1, "ubx:intent/v1", "payments"
	writeIntentFile(t, path, intent)
	out, err := runUbx(t, nil, "plan", path, "--provider", fakeProviderBinary, "--ledger-dir", payments)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "can only target its own stack") {
		t.Fatalf("ubx plan: %v", err)
	}
	// terminate takes its stack from the address, so it is not affected.
	if out, err := runUbx(t, nil, "terminate", billingAddr, "--provider", fakeProviderBinary, "--ledger-dir", payments); err != nil {
		t.Fatalf("ubx terminate %s: %v\n%s", billingAddr, err, out)
	}
}

// crossTo is an intent creating a payments widget named after what cross
// reads.
func crossTo(cross map[string]any) map[string]any {
	return map[string]any{
		"intent": map[string]any{"summary": "a widget named after another stack's"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "reader", "op": "create",
			"config": map[string]any{"name": map[string]any{"$cross": cross}}}},
	}
}

func TestMCPPlan_CrossInASharedLedger(t *testing.T) {
	payments, _, billing, _ := sharedLedger(t)
	call := func(name string) map[string]any {
		return map[string]any{"stack": "payments", "intent": crossTo(map[string]any{
			"ledger_dir": payments, "to": "billing.fake_widget." + name + ".name"})}
	}

	unserved := newChangeHarnessForRoots(t, payments)
	before := snapshot(t, payments)
	msg := refusedAlike(t, unserved.session, "plan", call)
	for _, want := range []string{`"billing" is not a stack this server serves`, "Served stacks: payments.", "--serve <its stack root>"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, msg)
		}
	}
	if got := changed(before, snapshot(t, payments)); len(got) != 0 {
		t.Errorf("refused plans changed the stack root: %v", got)
	}

	// The same call with billing served too is planned.
	both := newChangeHarnessForRoots(t, payments, billing)
	var out planJSON
	callToolJSON(t, both.session, "plan", call("invoice"), &out)
	if !strings.Contains(out.Render, "invoice-widget") {
		t.Errorf("billing's value is not in the plan:\n%s", out.Render)
	}
}

// TestMCPPlan_CrossReadsAStackOnlyFromItsOwnLedger: serving a stack makes
// its own ledger readable, and no other served stack's copy of it.
func TestMCPPlan_CrossReadsAStackOnlyFromItsOwnLedger(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	seedShippedWidget(t, payments, "billing", "invoice")
	billing := billingStack(t)
	h := newChangeHarnessForRoots(t, payments, billing)

	msg := refusedAlike(t, h.session, "plan", func(name string) map[string]any {
		return map[string]any{"stack": "payments", "intent": crossTo(map[string]any{
			"ledger_dir": payments, "to": "billing.fake_widget." + name + ".name"})}
	})
	for _, want := range []string{"not stack billing's ledger", "Served stacks: billing, payments.", "ledger_dir " + billing} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, msg)
		}
	}
}

// remoteStacks puts each stack's one fake_widget, named main, in one
// shared remote store, and returns a root per stack and the refs opened
// to read a neighbour.
func remoteStacks(t *testing.T, stacks ...string) (roots map[string]string, opened *[]string) {
	t.Helper()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { bucket.Close() })
	open := func(ctx context.Context, ref string) (*ledgerstore.Store, func() error, error) {
		parts := strings.Split(strings.TrimSuffix(ref, "/"), "/")
		return ledgerstore.New(blob.PrefixedBucket(bucket, parts[len(parts)-1]+"/")), func() error { return nil }, nil
	}
	orig := openRemoteLedgerStore
	openRemoteLedgerStore = open
	t.Cleanup(func() { openRemoteLedgerStore = orig })
	opened = &[]string{}
	core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
		*opened = append(*opened, ref)
		return open(ctx, ref)
	})
	t.Cleanup(func() {
		core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
			return ledgerstore.Open(ctx, ref)
		})
	})

	roots = map[string]string{}
	for _, stack := range stacks {
		roots[stack] = t.TempDir()
		writeConfig(t, roots[stack], "stack = \""+stack+"\"\n\n[ledger]\nstore = \""+remoteStoreName+"\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
		s, _, err := open(context.Background(), stack)
		if err != nil {
			t.Fatal(err)
		}
		seedLedgerWithPinForTest(t, core.OpenStore(s), core.Address{Stack: stack, Type: "fake_widget", Name: "main"},
			`{"id":"`+stack+`-main","name":"`+stack+`-name"}`, "", "", "")
	}
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	return roots, opened
}

// TestMCPPlan_CrossByStackName: the "stack" form names a ledger under the
// base store, and "to" names whose resource is read. Both have to be the
// same served stack's.
func TestMCPPlan_CrossByStackName(t *testing.T) {
	roots, opened := remoteStacks(t, "payments", "billing")
	call := func(stack, to string) map[string]any {
		return map[string]any{"stack": "payments", "intent": crossTo(map[string]any{"stack": stack, "to": to + ".fake_widget.main.name"})}
	}

	unserved := newChangeHarnessForRoots(t, roots["payments"])
	both := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
	for _, c := range []struct {
		h                *changeHarness
		stack, to, wants string
	}{
		{unserved, "billing", "billing", `"billing" is not a stack this server serves. Served stacks: payments.`},
		{unserved, "payments", "billing", `"billing" is not a stack this server serves. Served stacks: payments.`},
		{both, "payments", "billing", "not stack billing's ledger. Served stacks: billing, payments."},
	} {
		if msg := callToolError(t, c.h.session, "plan", call(c.stack, c.to)); !strings.Contains(msg, c.wants) {
			t.Errorf("$cross {stack: %s, to: %s...}: the refusal does not say %q:\n%s", c.stack, c.to, c.wants, msg)
		}
	}
	if len(*opened) != 0 {
		t.Fatalf("a refused $cross opened %v", *opened)
	}

	var out planJSON
	callToolJSON(t, both.session, "plan", call("billing", "billing"), &out)
	if !strings.Contains(out.Render, "billing-name") {
		t.Errorf("billing's value is not in the plan:\n%s", out.Render)
	}
}

// TestMCP_PinOnAStackInASharedLedger: a plan file pinning billing through
// payments' own ledger cannot be approved, and why says so, until billing
// is served.
func TestMCP_PinOnAStackInASharedLedger(t *testing.T) {
	payments, _, billing, billingAddr := sharedLedger(t)
	draft := stackChange("payments", ledgerHead(t, payments), "reader")
	draft.Resolution.Inputs = []core.ResolutionInput{{Kind: "cross_stack_pin", Resource: billingAddr, From: "payments.fake_widget.reader",
		ObservedHash: "sha256:01", PinnedHead: ledgerHead(t, payments), LedgerDir: payments}}
	hash := savePlan(t, payments, draft)

	unserved := newChangeHarnessForRoots(t, payments)
	const want = `"billing" is not a stack this server serves. Served stacks: payments.`
	if w := unserved.why(t, map[string]any{"subject": hash}); w.Verdict != verdictUnapproved || !strings.Contains(w.VerdictWhy, want) {
		t.Errorf("why on a plan pinning an unserved stack: %s: %s", w.Verdict, w.VerdictWhy)
	}
	status, body := getPage(t, unserved.page.URL()+"/approve/payments/"+hash)
	if status == http.StatusOK || !strings.Contains(body, "Served stacks: payments") || strings.Contains(body, "rendered_hash") {
		t.Errorf("the page offered a plan pinning an unserved stack: status %d\n%s", status, body)
	}

	both := newChangeHarnessForRoots(t, payments, billing)
	if w := both.why(t, map[string]any{"subject": hash}); w.Verdict != verdictPending {
		t.Errorf("why with billing served: %s: %s", w.Verdict, w.VerdictWhy)
	}
	if status, body := getPage(t, both.page.URL()+"/approve/payments/"+hash); status != http.StatusOK || !strings.Contains(body, "rendered_hash") {
		t.Errorf("the page with billing served: status %d\n%s", status, body)
	}
}

// TestMCPWhy_AddressListsOnlyTheStacksOwnProposals: billing's change that
// read payments' resource is not payments' history, served or not. The
// CLI lists it, as before.
func TestMCPWhy_AddressListsOnlyTheStacksOwnProposals(t *testing.T) {
	payments, paymentsAddr, billing, _ := sharedLedger(t)
	pinAcross(t, payments, "billing", payments, paymentsAddr)
	reader := ledgerHead(t, payments)

	unserved := newChangeHarnessForRoots(t, payments)
	both := newChangeHarnessForRoots(t, payments, billing)
	for served, h := range map[string]*changeHarness{"payments": unserved, "both": both} {
		w := h.why(t, map[string]any{"subject": paymentsAddr})
		if len(w.Records) != 1 || w.Records[0].Kind != core.KindAdoption || w.Verdict != verdictNotReverifiable || !strings.Contains(w.VerdictWhy, "approved by") {
			t.Errorf("serving %s: why %s: %+v", served, paymentsAddr, w)
		}
		res := callTool(t, h.session, "ubx_why", map[string]any{"stack": "payments", "query": paymentsAddr})
		var chain whyJSON
		if err := json.Unmarshal([]byte(toolTextContent(t, res)), &chain); err != nil || len(chain.Chain) != 1 || chain.Chain[0].Stack != "payments" {
			t.Errorf("serving %s: ubx_why %s: %v\n%s", served, paymentsAddr, err, toolTextContent(t, res))
		}
		if text := toolTextContent(t, res); strings.Contains(text, reader) {
			t.Errorf("serving %s: ubx_why names billing's change", served)
		}
	}

	// billing, served, sees its own change under its own address.
	if w := both.why(t, map[string]any{"stack": "billing", "subject": "billing.fake_widget.consumer"}); len(w.Records) != 1 || w.Records[0].Proposal != reader {
		t.Errorf("why on billing's own resource: %+v", w)
	}
	out, err := runUbx(t, nil, "why", paymentsAddr, "--ledger-dir", payments, "--json")
	if err != nil || !strings.Contains(out, reader) {
		t.Errorf("ubx why no longer lists billing's change: %v\n%s", err, out)
	}
}

// TestMCPWhy_ValueSetUnderAnotherStackIsNotApproved: a shared ledger can
// hold a billing proposal that destroyed or changed payments' resource,
// from before destroys were held to their stack. It is not listed, and
// why must not give the verdict of a record that did not decide the value.
func TestMCPWhy_ValueSetUnderAnotherStackIsNotApproved(t *testing.T) {
	const want = "was not made under stack payments"
	check := func(t *testing.T, h *changeHarness, foreign string, args map[string]any) {
		t.Helper()
		w := h.why(t, args)
		if w.Verdict != verdictNotReverifiable || !strings.Contains(w.VerdictWhy, want) || strings.Contains(w.VerdictWhy, foreign) || len(w.Records) != 1 {
			t.Errorf("why %v: %s: %s (%d records)", args, w.Verdict, w.VerdictWhy, len(w.Records))
		}
	}
	setup := func(t *testing.T, edit func(p *core.Proposal, addr core.Address)) (*changeHarness, *core.Ledger, *core.Proposal, core.Address) {
		root, a := servedFixtureStack(t)
		addr, _ := core.ParseAddress(a)
		l := core.Open(root)
		p := stackChange("billing", ledgerHead(t, root), "x")
		p.Delta, p.BlastRadius = core.Delta{}, core.BlastRadius{}
		edit(p, addr)
		accepted, err := core.Accept(l, p)
		if err != nil {
			t.Fatal(err)
		}
		return newChangeHarnessFor(t, root, a), l, accepted, addr
	}
	input := func(kind string, addr core.Address) []core.ResolutionInput {
		return []core.ResolutionInput{{Kind: kind, Resource: addr.String(), ObservedHash: "sha256:01", Lookup: json.RawMessage(`{"name":"mcp-fixture"}`)}}
	}

	t.Run("changed", func(t *testing.T) {
		h, _, foreign, addr := setup(t, func(p *core.Proposal, addr core.Address) {
			p.Kind = core.KindDriftAdopt
			p.Delta.Modifies = []core.Modification{{Target: addr,
				Before: map[string]json.RawMessage{"name": json.RawMessage(`"mcp-fixture"`)}, After: map[string]json.RawMessage{"name": json.RawMessage(`"renamed"`)}}}
			p.Resolution.Inputs = input("live_state", addr)
		})
		check(t, h, foreign.ID, map[string]any{"subject": addr.String()})
		check(t, h, foreign.ID, map[string]any{"subject": addr.String(), "attribute": "name"})
	})
	t.Run("destroyed", func(t *testing.T) {
		h, l, foreign, addr := setup(t, func(p *core.Proposal, addr core.Address) {
			p.Delta.Destroys = []core.DestroyEntry{{Address: addr, State: json.RawMessage(`{"name":"mcp-fixture"}`)}}
			p.BlastRadius.Destroys = 1
			p.Resolution.Inputs = input("destroy_target", addr)
		})
		rec, err := l.BeginApply(foreign.ID)
		if err != nil {
			t.Fatal(err)
		}
		const now = "2026-12-20T00:00:00Z"
		rec.Resources = append(rec.Resources, &core.ResourceApply{Address: addr,
			Transitions:    []core.Transition{{State: core.ResourcePending, At: now}, {State: core.ResourceApplied, At: now}},
			Reconciliation: []core.ReconciliationAttempt{{At: now, Outcome: "destroyed"}}})
		if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "applied", StartedAt: now, FinishedAt: now, ResourcesApplied: 1}); err != nil {
			t.Fatal(err)
		}
		check(t, h, foreign.ID, map[string]any{"subject": addr.String()})
		msg := callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": addr.String(), "attribute": "name"})
		if !strings.Contains(msg, "was destroyed") || strings.Contains(msg, foreign.ID) {
			t.Errorf("why with attribute on it: %s", msg)
		}
	})
}
