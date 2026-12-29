package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-340: a store address can have credentials in it. They are used to
// open the ledger, and appear in nothing an agent sees and nothing the
// ledger records.

// The credentials in every address here, made up.
var madeUp = []string{"usr1name", "pw2word", "sek3ret"}

func requireNoCredentials(t *testing.T, what, text string) {
	t.Helper()
	for _, c := range madeUp {
		if strings.Contains(text, c) {
			t.Errorf("%s has %q in it:\n%s", what, c, text)
		}
	}
}

// closedPort is an address on this machine nothing listens on. A port that was
// just free will not do: the system can give it to somebody else.
const closedPort = "127.0.0.1:1"

// TestMCP_NoCredentialsWhenTheStoreFails calls every tool on a stack whose
// store cannot be opened, or opens and then cannot be read. The errors are
// the storage drivers' own.
func TestMCP_NoCredentialsWhenTheStoreFails(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "from-env")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "from-env")
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	refused := url.QueryEscape("http://usr1name:pw2word@" + closedPort)

	for name, c := range map[string]struct{ given, address, says string }{
		"cannot be opened": {
			"s3://usr1name:pw2word@acme-ledger/prod/payments/?region=eu-west-1&session_token=sek3ret",
			"s3://acme-ledger/prod/payments/?region=eu-west-1", "session_token",
		},
		"has no driver": {
			"nope://usr1name:pw2word@acme-ledger/prod/payments/?token=sek3ret",
			"nope://acme-ledger/prod/payments/", "no driver registered",
		},
		"cannot be read": {
			"s3://usr1name:pw2word@acme-ledger/prod/payments/?region=eu-west-1&use_path_style=true&endpoint=" + refused,
			"", "connection refused",
		},
		"has no slashes": {"s3:usr1name:pw2word@acme-ledger?token=sek3ret", "", "nor a valid store URI"},
		"has no scheme":  {"usr1name:pw2word@acme-ledger?token=sek3ret", "", "nor a valid store URI"},
		"does not parse": {
			"s3://usr1name:pw2word%zz@acme-ledger/prod?token=sek3ret",
			"", "not a valid store URI",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ensureFakeProviderStateDir(t)
			var printed bytes.Buffer
			served, err := loadServedStacks([]string{"payments=" + c.given}, ubxParts(), &printed)
			if strings.Contains(c.says, "valid store URI") {
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("got %v", err)
				}
				requireNoCredentials(t, "the refusal to start", printed.String()+err.Error())
				return
			}
			if err != nil {
				t.Fatalf("the server does not start: %v", err)
			}
			if !strings.Contains(printed.String(), c.says) {
				t.Errorf("starting the server does not say why the store fails: %s", printed.String())
			}
			requireNoCredentials(t, "what the server prints", printed.String())

			draft := stackChange("payments", "", "pending")
			data, err := json.Marshal(draft)
			if err != nil {
				t.Fatal(err)
			}
			hash := draftID(t, draft)
			served.byName["payments"].addPlan(t, hash, data)

			page, err := approval.NewLoopback("127.0.0.1:0", pendingLookup(served), servedPlanConsumed(served), servedPlanDeclined(served))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { page.Close() })
			ctx := context.Background()
			serverTransport, clientTransport := mcp.NewInMemoryTransports()
			serverSession, err := newMCPServer(served, page).Connect(ctx, serverTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { serverSession.Close() })
			session, err := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil).Connect(ctx, clientTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { session.Close() })

			calls := map[string][]map[string]any{
				"stacks":  {{}, {"include_destroyed": true}},
				"state":   {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"}},
				"history": {{"stack": "payments"}, {"stack": "payments", "before": nobodysID}},
				"why":     {{"stack": "payments", "subject": "payments.fake_widget.a"}, {"stack": "payments", "subject": nobodysID}, {"stack": "payments", "subject": hash}},
				"plan":    {planArgs("payments", createWidgetB)},
				"apply":   {{"stack": "payments", "proposal_hash": nobodysID}, {"stack": "payments", "proposal_hash": hash}},
				"scan": {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"},
					{"stack": "payments", "type": "fake_widget", "name": "found", "lookup": `{"name":"found"}`}},
				"schema": {{"stack": "payments"}},
			}
			res, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil {
				t.Fatal(err)
			}
			// All at once: the driver tries each request to the store again, and
			// waits a while in between.
			type call struct {
				tool   string
				args   map[string]any
				result *mcp.CallToolResult
				err    error
			}
			var made []*call
			for _, tool := range res.Tools {
				if len(calls[tool.Name]) == 0 {
					t.Errorf("%s has no case here: show that it returns no credentials when the store fails", tool.Name)
				}
				for _, args := range calls[tool.Name] {
					made = append(made, &call{tool: tool.Name, args: args})
				}
			}
			var wg sync.WaitGroup
			for _, m := range made {
				wg.Go(func() {
					m.result, m.err = session.CallTool(ctx, &mcp.CallToolParams{Name: m.tool, Arguments: m.args})
				})
			}
			wg.Wait()
			for _, m := range made {
				if m.err != nil {
					t.Fatalf("%s %v: %v", m.tool, m.args, m.err)
				}
				raw, err := json.Marshal(m.result)
				if err != nil {
					t.Fatal(err)
				}
				text := toolTextContent(t, m.result)
				requireNoCredentials(t, m.tool, string(raw))
				if !m.result.IsError || !strings.Contains(text, c.says) || !strings.Contains(text, c.address) {
					t.Errorf("%s %v does not say that %s fails, and why (%s):\n%s", m.tool, m.args, c.address, c.says, text)
				}
			}
			_, body := getPage(t, page.URL()+"/approve/payments/"+hash)
			requireNoCredentials(t, "the approval page", body)
		})
	}
}

// secretStacks is remoteStacks with a login in both stacks' addresses, and a
// query.
func secretStacks(t *testing.T) (roots map[string]string, opened *[]string) {
	t.Helper()
	_, opened = remoteStacks(t, "payments", "billing")
	return map[string]string{"payments": paymentsOpened, "billing": billingOpened}, opened
}

const (
	billingRecorded = "mem://acme-ledger/prod/billing/?region=eu-west-1"
	paymentsOpened  = "mem://usr1name:pw2word@acme-ledger/prod/payments/?region=eu-west-1&session_token=sek3ret"
	billingOpened   = "mem://usr1name:pw2word@acme-ledger/prod/billing/?region=eu-west-1&session_token=sek3ret"
)

func requirePin(t *testing.T, p *core.Proposal, want string) {
	t.Helper()
	i := slices.IndexFunc(p.Resolution.Inputs, func(in core.ResolutionInput) bool { return in.Kind == "cross_stack_pin" })
	if i < 0 || p.Resolution.Inputs[i].LedgerDir != want {
		t.Errorf("want a pin on %s, got %+v", want, p.Resolution.Inputs)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	requireNoCredentials(t, "the proposal", string(b))
}

// TestMCPPlan_PinHasNoCredentials: from the plan to its approval, for each
// way a $cross can name the ledger. The ledger is still opened with the
// credentials that its own address has.
func TestMCPPlan_PinHasNoCredentials(t *testing.T) {
	for name, cross := range map[string]map[string]any{
		"stack":                           {"stack": "billing"},
		"ledger_dir from stacks":          {"ledger_dir": billingRecorded},
		"ledger_dir with credentials":     {"ledger_dir": billingOpened},
		"ledger_dir with an old password": {"ledger_dir": strings.Replace(billingOpened, "pw2word", "old", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			roots, opened := secretStacks(t)
			h := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
			cross["to"] = "billing.fake_widget.main.name"
			res := callTool(t, h.session, "plan", planArgs("payments", crossTo(cross)))
			requireNoCredentials(t, "plan's result", toolTextContent(t, res))
			if res.IsError {
				t.Fatal(toolTextContent(t, res))
			}
			var p planJSON
			if err := json.Unmarshal([]byte(toolTextContent(t, res)), &p); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(p.Render, "billing-name") {
				t.Errorf("billing's value is not in the plan:\n%s", p.Render)
			}
			draft := h.waiting(t, "payments", p.ProposalHash)
			requirePin(t, draft, billingRecorded)

			h.approve(t, p.ApprovalURL)
			recorded, err := openAt(t, roots["payments"]).Read(p.ProposalHash)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, recorded, billingRecorded)
			for _, ref := range openedOf(opened, "billing") {
				if ref != billingOpened {
					t.Errorf("opened %s, not billing's address as it was given", ref)
				}
			}
			if len(openedOf(opened, "billing")) == 0 {
				t.Error("billing's ledger was never opened")
			}
		})
	}
}

// TestPlan_PinHasNoCredentials: the same from the CLI.
func TestPlan_PinHasNoCredentials(t *testing.T) {
	for name, cross := range map[string]map[string]any{
		"stack":      {"stack": "billing"},
		"ledger_dir": {"ledger_dir": billingOpened},
	} {
		t.Run(name, func(t *testing.T) {
			roots, opened := secretStacks(t)
			root := roots["payments"]
			cross["to"] = "billing.fake_widget.main.name"
			intent := crossTo(cross)
			intent["schema_version"], intent["kind"], intent["stack"] = 1, "ubx:intent/v1", "payments"
			path, plan := filepath.Join(t.TempDir(), "intent.json"), filepath.Join(t.TempDir(), "plan.json")
			writeIntentFile(t, path, intent)
			ensureFakeProviderStateDir(t)

			out, err := runUbx(t, nil, "plan", path, "--ledger", root, "--out", plan, "--full-hashes")
			if err != nil {
				t.Fatalf("plan: %v\n%s", err, out)
			}
			requireNoCredentials(t, "ubx plan", out)
			draft, _, err := readProposalArg(placeFor(t, root), plan)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, draft, billingRecorded)
			hash := draftID(t, draft)
			for _, args := range [][]string{{"accept", plan}, {"ship", hash}} {
				out, err := runUbx(t, nil, append(args, "--ledger", root)...)
				if err != nil {
					t.Fatalf("%s: %v\n%s", args[0], err, out)
				}
				requireNoCredentials(t, "ubx "+args[0], out)
			}
			recorded, err := openAt(t, root).Read(hash)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, recorded, billingRecorded)
			// Planned and verified with the login that payments' own address has.
			if len(openedOf(opened, "billing")) < 2 {
				t.Errorf("opened %v", *opened)
			}
			for _, ref := range openedOf(opened, "billing") {
				if ref != billingOpened {
					t.Errorf("opened %s, not %s", ref, billingOpened)
				}
			}
		})
	}
}

func draftID(t *testing.T, p *core.Proposal) string {
	t.Helper()
	id, err := core.Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestRecordedPin_KeepsWorking: a pin is recorded without credentials, and the
// ledger it names is opened with those of the stack's own.
func TestRecordedPin_KeepsWorking(t *testing.T) {
	roots, opened := secretStacks(t)
	payments, billing := openAt(t, roots["payments"]), openAt(t, roots["billing"])
	*opened = nil
	head, err := payments.Head()
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := billing.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := stackChange("payments", head, "reader")
	p.Resolution.Inputs = append(p.Resolution.Inputs, core.ResolutionInput{Kind: "cross_stack_pin", Resource: "billing.fake_widget.main",
		From: "payments.fake_widget.reader", ObservedHash: "sha256:01", PinnedHead: pinned, LedgerDir: billingRecorded})
	accepted, err := acceptAfter(t, payments, p)
	if err != nil {
		t.Fatal(err)
	}
	id := accepted.ID
	before, err := json.Marshal(accepted)
	if err != nil {
		t.Fatal(err)
	}

	// As plan, accept and ship read a neighbour in the terminal.
	hops, err := resolver.WalkPinChain(context.Background(), p, allowAllLedgers{payments})
	if err != nil || len(hops) != 1 || hops[0].Stale {
		t.Errorf("%v %+v", err, hops)
	}
	// With the login of payments' own address.
	if !slices.Equal(openedOf(opened, "billing"), []string{billingOpened}) {
		t.Errorf("opened %v", *opened)
	}

	h := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
	for tool, args := range map[string]map[string]any{
		"why": {"stack": "payments", "subject": id}, "history": {"stack": "payments"}, "state": {"stack": "payments"},
	} {
		res := callTool(t, h.session, tool, args)
		if res.IsError {
			t.Errorf("%s: %s", tool, toolTextContent(t, res))
		}
		requireNoCredentials(t, tool, toolTextContent(t, res))
	}
	got, err := payments.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(got); string(after) != string(before) {
		t.Errorf("the recorded proposal changed:\n%s\n%s", before, after)
	}
}

// TestPendingPlan_WithCredentialsIsRefused: a plan that somebody edited can have
// them. Neither the approval page nor the CLI accepts it.
func TestPendingPlan_WithCredentialsIsRefused(t *testing.T) {
	roots, _ := secretStacks(t)
	root := roots["payments"]
	payments, billing := openAt(t, root), openAt(t, roots["billing"])
	head, err := payments.Head()
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := billing.Head()
	if err != nil {
		t.Fatal(err)
	}
	draft := stackChange("payments", head, "reader")
	draft.Resolution.Inputs = append(draft.Resolution.Inputs, core.ResolutionInput{Kind: "cross_stack_pin", Resource: "billing.fake_widget.main",
		From: "payments.fake_widget.reader", ObservedHash: "sha256:01", PinnedHead: pinned, LedgerDir: billingOpened})
	h := newChangeHarnessForRoots(t, root, roots["billing"])
	hash := h.pending(t, draft)
	_, body := getPage(t, h.page.URL()+"/approve/payments/"+hash)
	if !strings.Contains(body, "Plan the change again") || strings.Contains(body, "rendered_hash") {
		t.Errorf("the approval page: %s", body)
	}
	requireNoCredentials(t, "the approval page", body)
	why := toolTextContent(t, callTool(t, h.session, "why", map[string]any{"stack": "payments", "subject": hash}))
	if !strings.Contains(why, "Plan the change again") {
		t.Errorf("why: %s", why)
	}
	requireNoCredentials(t, "why", why)
	// apply sends the reader to the page, as for any plan not approved.
	requireNoCredentials(t, "apply", callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash}))

	out, err := runUbx(t, nil, "accept", jsonFile(t, draft), "--ledger", root)
	if err == nil || !strings.Contains(err.Error(), "lan the change again") {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}
	requireNoCredentials(t, "ubx accept", out+err.Error())
	if now, err := payments.Head(); err != nil || now != head {
		t.Errorf("the ledger moved: %v", err)
	}
}

// TestKnownDependents_NoCredentials: the settings name ledgers a destroy checks,
// and which it checked is recorded. They have no login, so one beside the stack's
// own is opened with that one's.
func TestKnownDependents_NoCredentials(t *testing.T) {
	roots, opened := secretStacks(t)
	depends := func(ref string) {
		recordSettings(t, openAt(t, roots["payments"]), "payments", func(s *core.StackSettings) { s.KnownDependents = []string{ref} })
	}
	depends(billingRecorded)
	h := newChangeHarnessForRoots(t, roots["payments"])
	p := h.plan(t, destroyIntent("payments.fake_widget.main"))
	requireNoCredentials(t, "the render", p.Render)
	b, _ := json.Marshal(h.waiting(t, "payments", p.ProposalHash))
	requireNoCredentials(t, "the plan", string(b))
	if want, _ := json.Marshal(billingRecorded); !bytes.Contains(b, want) {
		t.Errorf("the plan does not say which ledger was checked: %s", b)
	}
	if !slices.Contains(*opened, billingOpened) {
		t.Errorf("opened %v", *opened)
	}

	// One that cannot be opened.
	core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
		return ledgerstore.Open(ctx, ref)
	})
	depends("nope://acme/billing/?region=r")
	msg := callToolError(t, h.session, "plan", planArgs("payments", destroyIntent("payments.fake_widget.main")))
	requireNoCredentials(t, "the refusal", msg)
	if !strings.Contains(msg, "nope://acme/billing/?region=r") {
		t.Errorf("the refusal does not name the ledger: %s", msg)
	}
	// The flag of a command can have a login.
	out, err := runUbx(t, nil, "plan", intentOfDestroy(t, "payments.fake_widget.main"), "--ledger", roots["payments"],
		"--known-dependent", "nope://usr1name:pw2word@acme/web/?session_token=sek3ret")
	if err == nil {
		t.Fatalf("it was planned:\n%s", out)
	}
	requireNoCredentials(t, "ubx plan", out+err.Error())
}

// TestPromote_RefusesALoginInASource: the program that promote runs again can
// name sources too.
func TestPromote_RefusesALoginInASource(t *testing.T) {
	requireDeno(t)
	dir := filepath.Dir(sdkResolveTSEntryPath)
	program, err := os.ReadFile(sdkResolveTSEntryPath)
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := os.ReadFile(filepath.Join(dir, "bindings.ts"))
	if err != nil {
		t.Fatal(err)
	}
	const summary = `intent({ summary: "add widget1, authored in TypeScript" });`
	if !strings.Contains(string(program), summary) {
		t.Fatalf("no intent in\n%s", program)
	}
	at := t.TempDir()
	entry := filepath.Join(at, "create_widget.ts")
	text := strings.Replace(string(program), summary, fmt.Sprintf(`intent({ summary: "add widget1", sources: [{ kind: "issue", ref: "PAY-1", base: %q }] });`, billingOpened), 1)
	for path, data := range map[string]string{entry: text, filepath.Join(at, "bindings.ts"): string(bindings)} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := newRecordedStack(t)
	source := t.TempDir()
	sum := sha256.Sum256([]byte(text))
	id := appendAcceptedProposal(t, source, "payments", []core.IntentSource{{Kind: "document", Ref: entry, ContentHash: "sha256:" + hex.EncodeToString(sum[:])}}).ID
	s.approve(t, s.settings("1.5.0", "1.4.0", nil))
	before := snapshot(t, s.root)

	out, err := runUbx(t, nil, "promote", id, "--from", source, "--to", s.root, "--timeout", "60s")
	if exitCode(err) != 2 || !strings.Contains(errText(err), "has credentials in a ledger address") {
		t.Errorf("%v\n%s", err, out)
	}
	requireNoCredentials(t, "ubx promote", out+errText(err))
	if after := snapshot(t, s.root); !maps.Equal(after, before) {
		t.Errorf("files before %q, and after %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}

// TestPlan_RefusesALoginInASource: an author can write a ledger's address with its
// login into a source, of the change or of one resource. Nothing is planned then,
// and no file and no answer has the login.
func TestPlan_RefusesALoginInASource(t *testing.T) {
	root, addr := servedFixtureStack(t)
	h := newChangeHarnessFor(t, root, addr)
	source := []any{obj{"kind": "promotion", "ref": nobodysID, "base": billingOpened}}
	widget := func(name, op string) obj {
		return obj{"type": "fake_widget", "name": name, "op": op, "config": obj{"name": name + "-2"}, "sources": source}
	}
	for what, c := range map[string]obj{
		"the change": {"intent": obj{"summary": "add b", "sources": source}, "resources": []any{obj{"type": "fake_widget", "name": "b", "op": "create", "config": obj{"name": "b"}}}},
		"a create":   {"intent": obj{"summary": "add b"}, "resources": []any{widget("b", "create")}},
		"a modify":   {"intent": obj{"summary": "change it"}, "resources": []any{widget(addr[strings.LastIndex(addr, ".")+1:], "modify")}},
	} {
		t.Run(what, func(t *testing.T) {
			before := snapshot(t, root)
			said := callToolError(t, h.session, "plan", planArgs("payments", c))
			saysAll(t, "plan", said, []string{"the source promotion", "has credentials in a ledger address"})
			requireNoCredentials(t, "plan", said)

			c["stack"], c["kind"], c["schema_version"] = "payments", "ubx:intent/v1", 1
			for _, verb := range []string{"plan", "resolve"} {
				out, err := runUbx(t, nil, verb, jsonFile(t, c), "--ledger", root)
				if exitCode(err) != 2 || !strings.Contains(errText(err), "has credentials in a ledger address") {
					t.Errorf("ubx %s: %v\n%s", verb, err, out)
				}
				requireNoCredentials(t, "ubx "+verb, out+errText(err))
			}
			if after := snapshot(t, root); !maps.Equal(after, before) {
				t.Errorf("files before %q, and after %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
			}
		})
	}
}
