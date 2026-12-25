package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// The $cross bypass (ADR 0010, finding 2): plan checked the served set,
// then resolved a $cross from the agent's own intent through
// core.OpenRef, with a ledger_dir the agent wrote, and read a value from
// a stack never passed to --serve into a pending proposal. Then the
// approval page's pin check opened whatever directory that proposal's pin
// named (finding 3).

// billingStack is a real second stack, billing, with one adopted
// fake_widget named invoice, at its own root. It is on disk beside the
// served stack and is served only where a test says so.
func billingStack(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adopt := filepath.Join(t.TempDir(), "adopt.json")
	if _, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "billing", "--type", "fake_widget", "--name", "invoice",
		"--lookup", `{"name":"invoice-secret-name","tags":{"env":"prod"}}`,
		"--ledger-dir", root,
		"--out", adopt,
	); exitCode(err) != 1 {
		t.Fatalf("billing scan: %v", err)
	}
	if _, err := runUbx(t, env, "accept", adopt, "--ledger-dir", root); err != nil {
		t.Fatalf("billing accept: %v", err)
	}
	writeConfig(t, root, "stack = \"billing\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
	return root
}

// crossIntent creates a payments widget whose name is read from billing's
// invoice through a $cross naming billing's root.
func crossIntent(billingRoot string) map[string]any {
	return map[string]any{
		"intent": map[string]any{"summary": "a widget named after billing's invoice"},
		"resources": []any{map[string]any{
			"type": "fake_widget", "name": "reader", "op": "create",
			"config": map[string]any{"name": map[string]any{
				"$cross": map[string]any{"ledger_dir": billingRoot, "to": "billing.fake_widget.invoice.name"},
			}},
		}},
	}
}

func planFiles(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, ".ubx", "plans"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestMCPPlan_CrossToAnUnservedStackIsRefused(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	plansBefore := planFiles(t, payments)
	billingBefore := snapshot(t, billing)

	for mode, session := range servedModes(t, payments) {
		msg := callToolError(t, session, "plan", map[string]any{"stack": "payments", "intent": crossIntent(billing)})
		for _, want := range []string{
			"billing.fake_widget.invoice.name", // which reference
			"not a stack this server serves",   // why
			"Served stacks: payments",          // what is served
			"--serve " + billing,               // which root to add
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: the refusal does not say %q:\n%s", mode, want, msg)
			}
		}
		if strings.Contains(msg, "invoice-secret-name") {
			t.Errorf("%s: the refusal carries a value read from the unserved stack:\n%s", mode, msg)
		}
	}
	if got := planFiles(t, payments); strings.Join(got, ",") != strings.Join(plansBefore, ",") {
		t.Fatalf("a refused plan wrote a plan file: before %v, after %v", plansBefore, got)
	}
	if got := changed(billingBefore, snapshot(t, billing)); len(got) != 0 {
		t.Fatalf("the unserved stack's root changed: %v", got)
	}
}

// The same $cross with billing served too is planned, and pins billing's
// head as before: the refusal above is the scope and nothing else.
func TestMCPPlan_CrossToAServedStackIsPlanned(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	served, err := loadServedSet([]string{payments, billing}, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	session := connectServed(t, served)

	var out planJSON
	callToolJSON(t, session, "plan", map[string]any{"stack": "payments", "intent": crossIntent(billing)}, &out)
	draft, err := readPlanFile(payments, out.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	var pin *core.ResolutionInput
	for i, in := range draft.Resolution.Inputs {
		if in.Kind == "cross_stack_pin" {
			pin = &draft.Resolution.Inputs[i]
		}
	}
	if pin == nil || pin.LedgerDir != billing {
		t.Fatalf("expected a pin on billing's root, got %+v", draft.Resolution.Inputs)
	}
	if !strings.Contains(out.Render, "invoice-secret-name") {
		t.Fatalf("the served $cross value is not in the plan:\n%s", out.Render)
	}
}

// foreignPinPlan files a plan in payments whose resolution carries a
// cross_stack_pin on billing's real ledger at its real head: the shape
// the $cross bypass used to leave behind, or anyone can write into
// .ubx/plans/ by hand. Unscoped, it passes the pin check.
func foreignPinPlan(t *testing.T, h *changeHarness, billing string) string {
	t.Helper()
	planned := h.plan(t, createWidgetB)
	draft, err := readPlanFile(h.root, planned.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	head, err := core.Open(billing).Head()
	if err != nil {
		t.Fatal(err)
	}
	draft.Resolution.Inputs = append(draft.Resolution.Inputs, core.ResolutionInput{
		Kind: "cross_stack_pin", Resource: "billing.fake_widget.invoice", From: "payments.fake_widget.b",
		PinnedHead: head, LedgerDir: billing,
	})
	if err := resolver.VerifyPinsWithin(draft, allowAllLedgers{core.Open(h.root)}); err != nil {
		t.Fatalf("precondition: unscoped, this pin should verify: %v", err)
	}
	hash, err := core.Hash(draft)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writePlanFile(h.root, hash, data); err != nil {
		t.Fatal(err)
	}
	return hash
}

func TestMCPApproval_PlanWithAForeignPinIsRefused(t *testing.T) {
	billing := billingStack(t)
	h := newChangeHarness(t)
	hash := foreignPinPlan(t, h, billing)

	served, err := loadServedStacks([]string{h.root}, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pendingLookup(served)(context.Background(), "payments", hash)
	if !errors.Is(err, resolver.ErrCrossOutsideScope) {
		t.Fatalf("the approval page's lookup accepted a plan with a pin outside the served set: %v", err)
	}

	handle, err := h.page.Request("payments", hash)
	if err != nil {
		t.Fatal(err)
	}
	status, body := getPage(t, handle.URL)
	if status == 200 || !strings.Contains(body, "Served stacks: payments") {
		t.Fatalf("the approval page offered a plan with a foreign pin (status %d):\n%s", status, body)
	}
	if strings.Contains(body, "rendered_hash") {
		t.Fatalf("the approval page rendered an approval form for it:\n%s", body)
	}
}

func TestMCPWhy_ReportsAForeignPinRatherThanOpeningIt(t *testing.T) {
	billing := billingStack(t)
	h := newChangeHarness(t)
	hash := foreignPinPlan(t, h, billing)

	out := h.why(t, map[string]any{"subject": hash})
	if out.Verdict != verdictUnapproved {
		t.Fatalf("verdict = %s, want unapproved for a plan whose pin is outside the served set", out.Verdict)
	}
	if !strings.Contains(out.VerdictWhy, "not a stack this server serves") || !strings.Contains(out.VerdictWhy, "billing.fake_widget.invoice") {
		t.Fatalf("why does not report the foreign pin: %s", out.VerdictWhy)
	}
	if out.ApprovalURL != "" {
		t.Fatalf("why offered an approval URL for it: %s", out.ApprovalURL)
	}
}

// ADR 0010: existing entries whose resolution records a $cross from an
// unserved directory are history. They still read and verify; the rule
// is for what is resolved from now on.
func TestMCP_HistoryWithAnUnservedCrossStillReadsAndVerifies(t *testing.T) {
	billing := billingStack(t)
	payments := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	// Made by a person at the CLI, which is not scoped, before any of
	// this: payments reads billing's invoice name.
	intent := crossIntent(billing)
	intent["schema_version"] = 1
	intent["kind"] = "ubx:intent/v1"
	intent["stack"] = "payments"
	intentPath := filepath.Join(t.TempDir(), "intent.json")
	b, _ := json.Marshal(intent)
	writeFile(t, intentPath, string(b))
	planOut, err := runUbx(t, env, "plan", intentPath, "--provider", fakeProviderBinary, "--ledger-dir", payments)
	if err != nil {
		t.Fatalf("ubx plan: %v\n%s", err, planOut)
	}
	hash := mustExtractPlanHash(t, payments, planOut)
	if out, err := runUbx(t, env, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", payments, "--yes"); err != nil {
		t.Fatalf("ubx ship: %v\n%s", err, out)
	}
	writeConfig(t, payments, "stack = \"payments\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")

	// Served alone, billing not.
	h := newChangeHarnessFor(t, payments, "payments.fake_widget.reader")
	out := h.why(t, map[string]any{"subject": hash})
	if !out.ChainIntact || out.Verdict == verdictFailed || len(out.Records) != 1 {
		t.Fatalf("an entry pinning an unserved stack no longer reads: verdict %s, chain_intact %v, %d records: %s",
			out.Verdict, out.ChainIntact, len(out.Records), out.VerdictWhy)
	}
	var hist map[string]any
	callToolJSON(t, h.session, "history", map[string]any{"stack": "payments"}, &hist)
	if entries, _ := hist["entries"].([]any); len(entries) != 1 {
		t.Fatalf("history: want the one entry, got %v", hist)
	}
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": "payments.fake_widget.reader"}, &st)

	if out, err := runUbx(t, nil, "verify", "--ledger-dir", payments); err != nil {
		t.Fatalf("ubx verify on a ledger holding the entry: %v\n%s", err, out)
	}
}

// ownsLedger compares what would be opened, not how it is spelled, and
// answers for one stack: a ledger that is another served stack's is not
// this one's.
func TestServedStack_OwnsLedger(t *testing.T) {
	gitRoot := t.TempDir()
	writeConfig(t, gitRoot, "stack = \"payments\"\n")
	remoteRoot := t.TempDir()
	writeConfig(t, remoteRoot, "stack = \"orders\"\n\n[ledger]\nstore = \"mem://acme-ledger/prod\"\n")
	approveOnLoopback(t, gitRoot, "payments", "a")

	// Two more roots holding payments' ledger/ by symlink. Only the one
	// that has its head too is the same ledger.
	shared, entriesOnly := t.TempDir(), t.TempDir()
	shareLedger(t, gitRoot, shared)
	if err := os.Symlink(filepath.Join(gitRoot, "ledger"), filepath.Join(entriesOnly, "ledger")); err != nil {
		t.Fatal(err)
	}

	served, err := loadServedStacks([]string{gitRoot, remoteRoot}, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(gitRoot, link); err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	rel, err := filepath.Rel(cwd, gitRoot)
	if err != nil {
		t.Fatal(err)
	}

	for ref, want := range map[string]string{
		gitRoot:                                  "payments",
		gitRoot + "/":                            "payments",
		link:                                     "payments", // a symlink to a served root
		rel:                                      "payments", // relative to the process cwd, as core.OpenRef reads it
		shared:                                   "payments", // another root with the same ledger files
		entriesOnly:                              "",         // the same entries under a different head
		filepath.Join(gitRoot, "child"):          "",
		remoteRoot:                               "", // a remote stack's ledger is not in its root
		t.TempDir():                              "",
		"mem://acme-ledger/prod/orders/":         "orders",
		"mem://ACME-ledger/prod/orders":          "orders",
		"MEM://acme-ledger/prod/orders/":         "orders",
		"mem://acme-ledger/prod/orders/?prefix=": "orders",
		"mem://acme-ledger/prod/payments/":       "", // payments is git-local
		"mem://acme-ledger/prod/billing/":        "",
		"mem://acme-ledger/prod/":                "",
		"mem://other-ledger/prod/orders/":        "",
		"mem://acme-ledger/prod/orders/x/":       "",
	} {
		for _, stack := range []string{"payments", "orders"} {
			if got := served.byName[stack].ownsLedger(ref); got != (stack == want) {
				t.Errorf("%s.ownsLedger(%q) = %v", stack, ref, got)
			}
		}
	}
}

// The address in the config has credentials. It and the one stacks returns
// are both the stack's ledger; one with other credentials is not.
func TestServedStack_OwnsLedgerWithoutItsCredentials(t *testing.T) {
	st := &servedStack{Name: "orders", Cfg: &Config{Ledger: LedgerConfig{Store: "s3://key:secret@acme-ledger/prod?region=eu-west-1"}}}
	for ref, want := range map[string]bool{
		"s3://key:secret@acme-ledger/prod/orders/?region=eu-west-1": true,
		"s3://acme-ledger/prod/orders/?region=eu-west-1":            true,
		"s3://key:other@acme-ledger/prod/orders/?region=eu-west-1":  false,
		"s3://acme-ledger/prod/orders/":                             false,
		"s3://acme-ledger/prod/orders/?region=eu-west-1&x=1":        false,
	} {
		if got := st.ownsLedger(ref); got != want {
			t.Errorf("ownsLedger(%q) = %v", ref, got)
		}
	}
}

// The exception ADR 0010 states rather than assumes: known_dependents in
// the served stack's own .ubx/config is opened even when it is not
// served, and only to refuse a destroy that would orphan a dependant.
func TestMCPPlan_KnownDependentsExceptionOnlyRefusesAnOrphaningDestroy(t *testing.T) {
	producer := t.TempDir()
	consumer := t.TempDir()
	target := seedShippedWidget(t, producer, "payments", "target")
	pinAcross(t, consumer, "networking", producer, target)
	writeConfig(t, producer, "stack = \"payments\"\nknown_dependents = [\""+consumer+"\"]\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")

	consumerBefore := snapshot(t, consumer)
	h := newChangeHarnessFor(t, producer, target)
	msg := callToolError(t, h.session, "plan", map[string]any{"stack": "payments", "intent": map[string]any{
		"intent":   map[string]any{"summary": "remove the target"},
		"destroys": []any{target},
	}})
	if !strings.Contains(msg, "pinned by a cross-stack reference") {
		t.Fatalf("the configured, unserved dependant did not refuse the orphaning destroy: %s", msg)
	}
	if got := planFiles(t, producer); len(got) != 0 {
		t.Fatalf("a refused destroy left a plan: %v", got)
	}
	if got := changed(consumerBefore, snapshot(t, consumer)); len(got) != 0 {
		t.Fatalf("the dependant's root changed: %v", got)
	}
}
