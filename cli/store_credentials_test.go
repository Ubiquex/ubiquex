package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func writeStoreConfig(t *testing.T, root, stack, store, more string) {
	t.Helper()
	writeConfig(t, root, "stack = \""+stack+"\"\n"+more+"\n[ledger]\nstore = \""+store+"\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
}

// closedPort is an address on this machine nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// TestMCP_NoCredentialsWhenTheStoreFails calls every tool on a stack whose
// store cannot be opened, or opens and then cannot be read. The errors are
// the storage drivers' own.
func TestMCP_NoCredentialsWhenTheStoreFails(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "from-env")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "from-env")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	refused := url.QueryEscape("http://usr1name:pw2word@" + closedPort(t))

	for name, c := range map[string]struct{ store, address, says string }{
		"cannot be opened": {
			"s3://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret",
			"s3://acme-ledger/prod/payments/?region=eu-west-1", "session_token",
		},
		"has no driver": {
			"nope://usr1name:pw2word@acme-ledger/prod?token=sek3ret",
			"nope://acme-ledger/prod/payments/", "no driver registered",
		},
		"cannot be read": {
			"s3://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&use_path_style=true&endpoint=" + refused,
			"", "connection refused",
		},
		"has no slashes": {"s3:usr1name:pw2word@acme-ledger?token=sek3ret", "", "not a valid store URI"},
		"has no scheme":  {"usr1name:pw2word@acme-ledger?token=sek3ret", "", "not a valid store URI"},
		"does not parse": {
			"s3://usr1name:pw2word%zz@acme-ledger/prod?token=sek3ret",
			"", "not a valid store URI",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeStoreConfig(t, root, "payments", c.store, "")
			ensureFakeProviderStateDir(t)
			hash := savePlan(t, root, stackChange("payments", "", "pending"))

			var printed bytes.Buffer
			served, err := loadServedStacks([]string{root}, &printed)
			if err != nil {
				t.Fatalf("the server does not start: %v", err)
			}
			if !strings.Contains(printed.String(), c.says) {
				t.Errorf("starting the server does not say why the store fails: %s", printed.String())
			}
			requireNoCredentials(t, "what the server prints", printed.String())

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
				// schema opens no ledger, so it answers.
				"schema": {{"stack": "payments"}},
			}
			res, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range res.Tools {
				cases := calls[tool.Name]
				if len(cases) == 0 {
					t.Errorf("%s has no case here: show that it returns no credentials when the store fails", tool.Name)
				}
				for _, args := range cases {
					result := callTool(t, session, tool.Name, args)
					raw, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					text := toolTextContent(t, result)
					requireNoCredentials(t, tool.Name, string(raw))
					if tool.Name == "schema" {
						continue
					}
					if !result.IsError || !strings.Contains(text, c.says) || !strings.Contains(text, c.address) {
						t.Errorf("%s %v does not say that %s fails, and why (%s):\n%s", tool.Name, args, c.address, c.says, text)
					}
				}
			}
			_, body := getPage(t, page.URL()+"/approve/payments/"+hash)
			requireNoCredentials(t, "the approval page", body)
		})
	}
}

// secretStacks is remoteStacks with credentials in both stacks' store
// addresses, and a query, which goes after the stack's name.
func secretStacks(t *testing.T) (roots map[string]string, opened *[]string) {
	t.Helper()
	roots, opened = remoteStacks(t, "payments", "billing")
	for stack, root := range roots {
		writeStoreConfig(t, root, stack, "mem://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret", "")
	}
	return roots, opened
}

const (
	billingRecorded = "mem://acme-ledger/prod/billing/?region=eu-west-1"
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

// secretLedger opens stack's ledger the way the CLI does.
func secretLedger(t *testing.T, root, stack string) *core.Ledger {
	t.Helper()
	cfg, err := loadConfigFromDir(root, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	l, closeLedger, err := openLedgerForStack(context.Background(), root, stack, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeLedger() })
	return l
}

// TestMCPPlan_PinHasNoCredentials: from the plan to its approval, for each
// way a $cross can name the ledger. The ledger is still opened with the
// credentials its config has.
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
			draft, err := readPlanFile(roots["payments"], p.ProposalHash)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, draft, billingRecorded)

			h.approve(t, p.ApprovalURL)
			recorded, err := secretLedger(t, roots["payments"], "payments").Read(p.ProposalHash)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, recorded, billingRecorded)
			for _, ref := range *opened {
				if ref != billingOpened {
					t.Errorf("opened %s, not the address in billing's config", ref)
				}
			}
			if len(*opened) == 0 {
				t.Error("billing's ledger was never opened")
			}
		})
	}
}

// TestPlan_PinHasNoCredentials: the same from the CLI, through
// [ledger.external] as well.
func TestPlan_PinHasNoCredentials(t *testing.T) {
	const external = "mem://usr1name:pw2word@other-ledger?region=us-east-1&session_token=sek3ret"
	for name, c := range map[string]struct {
		more           string
		cross          map[string]any
		pin, openedRef string
	}{
		"stack": {"", map[string]any{"stack": "billing"}, billingRecorded, billingOpened},
		"stack in ledger.external": {"\n[ledger.external]\nbilling = \"" + external + "\"\n", map[string]any{"stack": "billing"},
			"mem://other-ledger/billing/?region=us-east-1", "mem://usr1name:pw2word@other-ledger/billing/?region=us-east-1&session_token=sek3ret"},
		"ledger_dir": {"", map[string]any{"ledger_dir": billingOpened}, billingRecorded, billingOpened},
	} {
		t.Run(name, func(t *testing.T) {
			roots, opened := secretStacks(t)
			root := roots["payments"]
			writeStoreConfig(t, root, "payments", "mem://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret", "")
			if c.more != "" {
				config := filepath.Join(root, ".ubx", "config")
				b, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, config, string(b)+c.more)
			}
			withConfigSearchDir(t, root)
			c.cross["to"] = "billing.fake_widget.main.name"
			intent := crossTo(c.cross)
			intent["schema_version"], intent["kind"], intent["stack"] = 1, "ubx:intent/v1", "payments"
			path := filepath.Join(t.TempDir(), "intent.json")
			writeIntentFile(t, path, intent)
			ensureFakeProviderStateDir(t)

			out, err := runUbx(t, nil, "plan", path, "--ledger-dir", root)
			if err != nil {
				t.Fatalf("plan: %v\n%s", err, out)
			}
			requireNoCredentials(t, "ubx plan", out)
			hash := mustExtractPlanHash(t, root, out)
			draft, err := readPlanFile(root, hash)
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, draft, c.pin)
			if out, err := runUbx(t, nil, "ship", hash, "--ledger-dir", root, "--yes"); err != nil {
				t.Fatalf("ship: %v\n%s", err, out)
			}
			recorded, err := secretLedger(t, root, "payments").Read(draftID(t, draft))
			if err != nil {
				t.Fatal(err)
			}
			requirePin(t, recorded, c.pin)
			// Planned and verified through the address in the config.
			if len(*opened) < 2 {
				t.Errorf("opened %v", *opened)
			}
			for _, ref := range *opened {
				if ref != c.openedRef {
					t.Errorf("opened %s, not the configured %s", ref, c.openedRef)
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

// record puts p in l as an earlier ubx would have: accepting it now refuses
// credentials.
func record(t *testing.T, l *core.Ledger, p *core.Proposal) string {
	t.Helper()
	p.ID = draftID(t, p)
	p.Status = core.StatusAccepted
	p.Acceptance = &core.Acceptance{Method: core.MethodLocal, Approvers: []string{"someone"}, AcceptedAt: "2026-01-01T00:00:00Z"}
	if err := l.Append(p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// TestRecordedPin_KeepsWorking: a pin recorded with credentials, or
// without, is still walked, and its proposal is what it was.
func TestRecordedPin_KeepsWorking(t *testing.T) {
	for _, address := range []string{billingOpened, billingRecorded} {
		roots, opened := secretStacks(t)
		payments, billing := secretLedger(t, roots["payments"], "payments"), secretLedger(t, roots["billing"], "billing")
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
			From: "payments.fake_widget.reader", ObservedHash: "sha256:01", PinnedHead: pinned, LedgerDir: address})
		id := record(t, payments, p)
		before, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}

		// As plan, accept and ship read a neighbour in the terminal.
		withConfigSearchDir(t, roots["payments"])
		hops, err := resolver.WalkPinChain(context.Background(), p, allowAllLedgers{payments})
		if err != nil || len(hops) != 1 || hops[0].Stale {
			t.Errorf("a pin on %s: %v %+v", address, err, hops)
		}
		// Through the address in payments' config, whichever was recorded.
		if !slices.Equal(*opened, []string{billingOpened}) {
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
}

// TestPendingPlan_WithCredentialsIsRefused: a plan an earlier ubx made can
// have them. Neither the approval page nor the CLI accepts it.
func TestPendingPlan_WithCredentialsIsRefused(t *testing.T) {
	roots, _ := secretStacks(t)
	root := roots["payments"]
	payments, billing := secretLedger(t, root, "payments"), secretLedger(t, roots["billing"], "billing")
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

	withConfigSearchDir(t, root)
	out, err := runUbx(t, nil, "ship", hash, "--ledger-dir", root, "--yes")
	if err == nil || !strings.Contains(err.Error(), "Plan the change again") {
		t.Fatalf("ubx ship: %v\n%s", err, out)
	}
	requireNoCredentials(t, "ubx ship", out+err.Error())
	if now, err := payments.Head(); err != nil || now != head {
		t.Errorf("the ledger moved: %v", err)
	}
}

// TestKnownDependents_NoCredentials: known_dependents names ledgers a
// destroy checks, and which it checked is recorded.
func TestKnownDependents_NoCredentials(t *testing.T) {
	roots, opened := secretStacks(t)
	root := roots["payments"]
	const store = "mem://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret"
	writeStoreConfig(t, root, "payments", store, "known_dependents = [\""+billingOpened+"\"]\n")
	h := newChangeHarnessForRoots(t, root)
	p := h.plan(t, destroyIntent("payments.fake_widget.main"))
	requireNoCredentials(t, "the render", p.Render)
	draft, err := readPlanFile(root, p.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(draft)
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
	writeStoreConfig(t, root, "payments", store, "known_dependents = [\"s3://usr1name:pw2word@acme/billing/?region=r&session_token=sek3ret\"]\n")
	msg := callToolError(t, newChangeHarnessForRoots(t, root).session, "plan", planArgs("payments", destroyIntent("payments.fake_widget.main")))
	requireNoCredentials(t, "the refusal", msg)
	if !strings.Contains(msg, "s3://acme/billing/?region=r") {
		t.Errorf("the refusal does not name the ledger: %s", msg)
	}
}

// TestPromotion_NoCredentialsInBase: a promotion records the source
// stack's store. One recorded earlier with credentials is returned without.
func TestPromotion_NoCredentialsInBase(t *testing.T) {
	const store = "mem://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret"
	const safe = "mem://acme-ledger/prod?region=eu-west-1"
	if base, err := sourceStackBase(core.OpenStoreForStack(nil, store, nil), "x"); err != nil || base != safe {
		t.Errorf("a remote source: %q, %v", base, err)
	}
	if base, err := sourceStackBase(core.Open(t.TempDir()), "../staging"); err != nil || base != "../staging" {
		t.Errorf("a git-local source: %q, %v", base, err)
	}

	roots, _ := secretStacks(t)
	payments := secretLedger(t, roots["payments"], "payments")
	head, err := payments.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := stackChange("payments", head, "promoted")
	p.Intent.Sources = []core.IntentSource{{Kind: "promotion", Ref: nobodysID, Base: store}}
	id := record(t, payments, p)
	text := toolTextContent(t, callTool(t, newChangeHarnessForRoots(t, roots["payments"]).session, "why", map[string]any{"stack": "payments", "subject": id}))
	requireNoCredentials(t, "why", text)
	if !strings.Contains(text, safe) {
		t.Errorf("why does not name the source stack's store: %s", text)
	}
}

// TestAddresses_CrossStack_StoreWithAQuery: --stack finds the neighbour's
// ledger where a $cross with "stack" does.
func TestAddresses_CrossStack_StoreWithAQuery(t *testing.T) {
	_, opened := remoteStacks(t, "billing")
	local := t.TempDir()
	withConfigSearchDir(t, local)
	writeConfig(t, local, "stack = \"payments\"\n\n[ledger.external]\nbilling = \"mem://usr1name:pw2word@acme-ledger/prod?region=eu-west-1&session_token=sek3ret\"\n")
	_, env := addressesMirrorEnv(t)
	out, err := runUbx(t, env, "addresses", "--ledger-dir", local, "--stack", "billing")
	if err != nil || !strings.Contains(out, "billing.fake_widget.main") {
		t.Fatalf("ubx addresses --stack billing: %v\n%s", err, out)
	}
	if len(*opened) != 1 || (*opened)[0] != billingOpened {
		t.Errorf("opened %v", *opened)
	}
}
