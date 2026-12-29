package cli

import (
	"context"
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
// asks payments for something of billing's: by destroying it, by reading
// it with a $cross, or by a pin on it.
// The call is refused in words that do not depend on what billing holds.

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
	payments, paymentsAddr := servedFixtureStack(t)
	billing, billingAddr := billingStack(t), "billing.fake_widget.invoice"
	unserved := newChangeHarnessForRoots(t, payments)
	both := newChangeHarnessForRoots(t, payments, billing)
	before := snapshot(t, payments)

	for served, h := range map[string]*changeHarness{"payments": unserved, "billing, payments": both} {
		msg := refusedAlike(t, h.session, "plan", func(name string) map[string]any {
			return planArgs("payments", destroyIntent("billing.fake_widget."+name))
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

	// Each stack still plans its own destroy.
	for stack, addr := range map[string]string{"payments": paymentsAddr, "billing": billingAddr} {
		var out planJSON
		callToolJSON(t, both.session, "plan", planArgs(stack, destroyIntent(addr)), &out)
		if out.BlastRadius.Destroys != 1 {
			t.Errorf("%s destroying its own %s: %+v", stack, addr, out.BlastRadius)
		}
	}
}

// TestPlan_DestroyInAnotherStackIsRefused: the CLI resolves the same way.
func TestPlan_DestroyInAnotherStackIsRefused(t *testing.T) {
	payments, paymentsAddr := servedFixtureStack(t)
	path := filepath.Join(t.TempDir(), "intent.json")
	intent := destroyIntent("billing.fake_widget.invoice")
	intent["schema_version"], intent["kind"], intent["stack"] = 1, "ubx:intent/v1", "payments"
	writeIntentFile(t, path, intent)
	out, err := runUbx(t, nil, "plan", path, "--ledger", payments)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "can only target its own stack") {
		t.Fatalf("ubx plan: %v", err)
	}
	// Its own is not affected.
	if out, err := planDestroy(t, nil, payments, paymentsAddr); err != nil {
		t.Fatalf("plan the destroy %s: %v\n%s", paymentsAddr, err, out)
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

// TestMCPPlan_CrossReadsAStackOnlyFromItsOwnLedger: a $cross that reads
// billing's resource out of payments' ledger is refused, whether billing
// is served or not: serving a stack makes its own ledger readable, and no
// other served stack's copy of it.
func TestMCPPlan_CrossReadsAStackOnlyFromItsOwnLedger(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	call := func(name string) map[string]any {
		return planArgs("payments", crossTo(map[string]any{
			"ledger_dir": payments, "to": "billing.fake_widget." + name + ".name"}))
	}
	for _, c := range []struct {
		roots []string
		wants []string
	}{
		{[]string{payments}, []string{`"billing" is not a stack this server serves`, "Served stacks: payments.", "--serve <its ledger>"}},
		{[]string{payments, billing}, []string{"not stack billing's ledger", "Served stacks: billing, payments.", "ledger_dir " + billing}},
	} {
		h := newChangeHarnessForRoots(t, c.roots...)
		before := snapshot(t, payments)
		msg := refusedAlike(t, h.session, "plan", call)
		for _, want := range c.wants {
			if !strings.Contains(msg, want) {
				t.Errorf("serving %v: the refusal does not say %q:\n%s", c.roots, want, msg)
			}
		}
		if got := changed(before, snapshot(t, payments)); len(got) != 0 {
			t.Errorf("serving %v: refused plans changed the stack root: %v", c.roots, got)
		}
	}
}

// openedOf is what was opened of stack.
func openedOf(opened *[]string, stack string) (refs []string) {
	for _, ref := range *opened {
		if strings.Contains(ref, "/"+stack+"/") {
			refs = append(refs, ref)
		}
	}
	return refs
}

// remoteStacks puts each stack's one fake_widget, named main, in one
// shared remote store, and returns the address of each and what was opened
// since (openedOf).
func remoteStacks(t *testing.T, stacks ...string) (roots map[string]string, opened *[]string) {
	t.Helper()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { bucket.Close() })
	opened = &[]string{}
	open := func(ctx context.Context, ref string) (*ledgerstore.Store, func() error, error) {
		*opened = append(*opened, ref)
		address, _, _ := strings.Cut(ref, "?")
		parts := strings.Split(strings.TrimSuffix(address, "/"), "/")
		return ledgerstore.New(blob.PrefixedBucket(bucket, parts[len(parts)-1]+"/")), func() error { return nil }, nil
	}
	orig := openRemoteLedgerStore
	openRemoteLedgerStore = open
	t.Cleanup(func() { openRemoteLedgerStore = orig })
	core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
		return open(ctx, ref)
	})
	t.Cleanup(func() {
		core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
			return ledgerstore.Open(ctx, ref)
		})
	})

	roots = map[string]string{}
	for _, stack := range stacks {
		roots[stack] = remoteBase + "/" + stack + "/"
		l := openAt(t, roots[stack])
		recordSettings(t, l, stack)
		seedLedgerWithPinForTest(t, l, core.Address{Stack: stack, Type: "fake_widget", Name: "main"},
			`{"id":"`+stack+`-main","name":"`+stack+`-name"}`, "", "", "")
	}
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	*opened = nil
	return roots, opened
}

// TestMCPPlan_CrossByStackName: the "stack" form names a ledger under the
// base store, and "to" names whose resource is read. Both have to be the
// same served stack's.
func TestMCPPlan_CrossByStackName(t *testing.T) {
	roots, opened := remoteStacks(t, "payments", "billing")
	call := func(stack, to string) map[string]any {
		return planArgs("payments", crossTo(map[string]any{"stack": stack, "to": to + ".fake_widget.main.name"}))
	}

	unserved := newChangeHarnessForRoots(t, roots["payments"])
	both := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
	*opened = nil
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
	if got := openedOf(opened, "billing"); len(got) != 0 {
		t.Fatalf("a refused $cross opened %v", got)
	}

	var out planJSON
	callToolJSON(t, both.session, "plan", call("billing", "billing"), &out)
	if !strings.Contains(out.Render, "billing-name") {
		t.Errorf("billing's value is not in the plan:\n%s", out.Render)
	}
}

// TestMCP_PinReadsAStackOnlyFromItsOwnLedger: a plan pinning billing
// through payments' own ledger cannot be approved, and why says so, served
// or not. The same pin on billing's own ledger can be once it is served.
func TestMCP_PinReadsAStackOnlyFromItsOwnLedger(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	unserved := newChangeHarnessForRoots(t, payments)
	both := newChangeHarnessForRoots(t, payments, billing)
	pinnedTo := func(root string) string {
		draft := stackChange("payments", ledgerHead(t, payments), "reader")
		draft.Resolution.Inputs = []core.ResolutionInput{{Kind: "cross_stack_pin", Resource: "billing.fake_widget.invoice", From: "payments.fake_widget.reader",
			ObservedHash: "sha256:01", PinnedHead: ledgerHead(t, root), LedgerDir: root}}
		unserved.pending(t, draft)
		return both.pending(t, draft)
	}
	wrong, right := pinnedTo(payments), pinnedTo(billing)

	for _, c := range []struct {
		h          *changeHarness
		hash, want string
	}{
		{unserved, wrong, `"billing" is not a stack this server serves. Served stacks: payments.`},
		{unserved, right, `"billing" is not a stack this server serves. Served stacks: payments.`},
		{both, wrong, "not stack billing's ledger. Served stacks: billing, payments."},
	} {
		if w := c.h.why(t, map[string]any{"subject": c.hash}); w.Verdict != verdictUnapproved || !strings.Contains(w.VerdictWhy, c.want) {
			t.Errorf("why: %s: %s, want unapproved: %s", w.Verdict, w.VerdictWhy, c.want)
		}
		status, body := getPage(t, c.h.page.URL()+"/approve/payments/"+c.hash)
		if status == http.StatusOK || !strings.Contains(body, "Served stacks: ") || strings.Contains(body, "rendered_hash") {
			t.Errorf("the page offered it: status %d\n%s", status, body)
		}
	}
	if w := both.why(t, map[string]any{"subject": right}); w.Verdict != verdictPending {
		t.Errorf("why on a pin on served billing's own ledger: %s: %s", w.Verdict, w.VerdictWhy)
	}
	if status, body := getPage(t, both.page.URL()+"/approve/payments/"+right); status != http.StatusOK || !strings.Contains(body, "rendered_hash") {
		t.Errorf("the page on a pin on served billing's own ledger: status %d\n%s", status, body)
	}
}
