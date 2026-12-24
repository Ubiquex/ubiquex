package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ubxRoot creates an initialized-but-empty ubx root: `.ubx/` holding a
// config file, and no `ledger/` at all -- exactly what `ubx init`
// leaves behind before anything has been accepted.
//
// Needed because a bare t.TempDir() cannot be served: --serve refuses a
// directory that is not a ubx root (resolveStackRoot, cli/mcp.go). A
// scratch directory and a mistyped path would otherwise be
// indistinguishable from each other AND from a real stack that tracks
// nothing, all three returning the same successful total: 0.
func ubxRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ubx", "config.hcl"), []byte("stack = \"payments\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// withFakeProvider rewrites root's .ubx/config.hcl to name stack payments
// and the fake provider, which is now the only way a tool reaches a
// provider: no call can name one (UBI-328).
func withFakeProvider(t *testing.T, root string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, ".ubx", "config.hcl"),
		[]byte("stack = \"payments\"\n\nprovider = {\n  path = "+quoteHCL(fakeProviderBinary)+"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// connectServingFixture names root's stack payments in its .ubx/config,
// as buildFixtureLedger's ledger does not, and connects a client to a
// server serving exactly that root.
func connectServingFixture(t *testing.T, root string) *mcp.ClientSession {
	t.Helper()
	writeConfig(t, root, "stack = \"payments\"\n")
	return connectMCPTestClientServing(t, root)
}

// connectMCPTestClient wires an in-memory (never a real stdio
// subprocess) client to a fresh ubx MCP server -- the same three tools
// `ubx mcp` registers, connected the way mcp.NewInMemoryTransports's own
// doc comment prescribes: server connects first, then client.
func connectMCPTestClient(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	server := newMCPServer(nil, nil)
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { clientSession.Close() })
	return clientSession
}

// callTool is a small test convenience wrapping session.CallTool.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func toolTextContent(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("expected non-empty Content, got none")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

// buildFixtureLedger adopts a resource into a fresh ledger directory via
// the real `ubx scan`/`ubx accept` CLI path (reusing TestMain's own
// fakeProviderBinary), so MCP tool tests exercise the exact same ledger
// shape a real onboarded resource would produce.
func buildFixtureLedger(t *testing.T) (ledgerDir string, addr, proposalID string) {
	t.Helper()
	return buildFixtureLedgerAt(t, t.TempDir())
}

// buildFixtureLedgerAt is buildFixtureLedger parameterized on where the
// ledger goes, for the tilde tests, which need a real ledger at a known
// path underneath a stubbed home directory rather than wherever
// t.TempDir() happens to land.
func buildFixtureLedgerAt(t *testing.T, dir string) (ledgerDir string, addr, proposalID string) {
	t.Helper()
	ledgerDir = dir
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adoptPath := filepath.Join(ledgerDir, "adopt.json")

	if _, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "payments",
		"--type", "fake_widget",
		"--name", "mcp-fixture",
		"--lookup", `{"name":"mcp-fixture","tags":{"env":"prod"}}`,
		"--ledger-dir", ledgerDir,
		"--out", adoptPath,
	); exitCode(err) != 1 {
		t.Fatalf("fixture scan (adopt): %v", err)
	}
	acceptOut, err := runUbx(t, env, "accept", adoptPath, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("fixture accept: %v", err)
	}
	return ledgerDir, "payments.fake_widget.mcp-fixture", mustExtractID(t, acceptOut)
}

func TestMCP_ListTools(t *testing.T) {
	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	want := map[string]bool{
		"ubx_why": true, "ubx_status": true, "ubx_scan": true, "ubx_history": true,
		"stacks": true, "state": true, "schema": true, "plan": true, "apply": true,
		"why": true, "history": true, "scan": true,
	}
	if len(res.Tools) != len(want) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(want))
	}
	for _, tool := range res.Tools {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %q", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("tool %q has no description", tool.Name)
		}
	}
	// Boundary by omission (ubiquex-knowledge/records/retired/architecture.md -- MCP server): confirm
	// none of the mutating verbs are exposed, not just that the expected
	// tools are present. push_blueprint (UBI-223) gets the identical
	// treatment as accept/ship/writeback -- irreversible, externally
	// consumed, omitted from registration entirely, never gated.
	for _, forbidden := range []string{"ubx_accept", "ubx_ship", "ubx_writeback", "ubx_revert_plan", "ubx_revert-plan", "push_blueprint", "accept", "approve", "ship"} {
		if want[forbidden] {
			t.Errorf("test setup bug: %q listed as wanted", forbidden)
		}
		for _, tool := range res.Tools {
			if tool.Name == forbidden {
				t.Errorf("forbidden mutating tool %q is exposed", forbidden)
			}
		}
	}
	// The five blueprint tools went with blueprints (ADR 0008, UBI-320).
	// Registration takes no mode, so this one list is every mode's.
	for _, removed := range []string{"draft_ubxfile", "validate_ubxfile", "build_blueprint", "list_blueprints", "describe_blueprint"} {
		for _, tool := range res.Tools {
			if tool.Name == removed {
				t.Errorf("removed blueprint tool %q is still registered", removed)
			}
		}
	}
}

func TestMCP_Why_ResourceAddress(t *testing.T) {
	ledgerDir, addr, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)

	res := callTool(t, session, "ubx_why", map[string]any{"query": addr})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T", res.StructuredContent)
	}
	chain, ok := payload["chain"].([]any)
	if !ok || len(chain) != 1 {
		t.Fatalf("expected a 1-entry chain, got: %v", payload)
	}
}

func TestMCP_Why_ProposalID(t *testing.T) {
	ledgerDir, _, proposalID := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)

	res := callTool(t, session, "ubx_why", map[string]any{"query": proposalID, "stack": "payments"})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T", res.StructuredContent)
	}
	proposal, ok := payload["proposal"].(map[string]any)
	if !ok || proposal["id"] != proposalID {
		t.Fatalf("expected proposal.id = %q, got: %v", proposalID, payload)
	}
}

// TestMCP_Why_UnknownAddress is the adversarial "unknown address" case
// (UBI-25's own test list): ubx_why must surface this as an MCP tool
// error, not a silent empty/zero result.
func TestMCP_Why_UnknownAddress(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)

	res := callTool(t, session, "ubx_why", map[string]any{"query": "payments.fake_widget.does-not-exist"})
	if !res.IsError {
		t.Fatal("expected an error result for an unknown address")
	}
	if text := toolTextContent(t, res); text == "" {
		t.Fatal("expected a non-empty error message")
	}
}

// TestMCP_Why_UnservedStack is what the old "no ledger" case became once
// no tool takes a path: an address in a stack the server does not serve
// must surface as a refusal naming the served stacks, not as the "no
// proposals found" answer a served ledger gives for a proposal it simply
// does not hold. That second answer would read as "the stack exists and
// tracks nothing".
func TestMCP_Why_UnservedStack(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)
	res := callTool(t, session, "ubx_why", map[string]any{"query": "billing.fake_widget.anything"})
	if !res.IsError {
		t.Fatal("expected an error result for a stack this server does not serve")
	}
	text := toolTextContent(t, res)
	if !strings.Contains(text, `stack "billing" is not served here`) || !strings.Contains(text, "Served stacks: payments") {
		t.Fatalf("expected a refusal naming the served stacks, got: %s", text)
	}
	if strings.Contains(text, "no proposals found") {
		t.Fatalf("an unserved stack answered as though its ledger opened fine and simply held nothing: %s", text)
	}
}

func TestMCP_Status_LedgerOnly(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)

	res := callTool(t, session, "ubx_status", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T", res.StructuredContent)
	}
	if payload["drift_checked"] != false {
		t.Errorf("expected drift_checked=false for a ledger-only status call, got: %v", payload["drift_checked"])
	}
	resources, ok := payload["resources"].([]any)
	if !ok || len(resources) != 1 {
		t.Fatalf("expected exactly one resource, got: %v", payload["resources"])
	}
}

// TestMCP_Status_DriftWithoutProvider is the "drift without provider"
// adversarial case: drift:true with no provider identity at all must
// surface ubx's own teaching-error message as a tool error, never
// silently fall back to ledger-only behavior.
func TestMCP_Status_DriftWithoutProvider(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)

	res := callTool(t, session, "ubx_status", map[string]any{"stack": "payments", "drift": true})
	if !res.IsError {
		t.Fatal("expected an error result when drift is requested on a stack that configures no provider")
	}
	if text := toolTextContent(t, res); !strings.Contains(text, "configures no provider") || !strings.Contains(text, ".ubx/config") {
		t.Fatalf("the refusal should say the stack configures no provider and where to set one, got %q", text)
	}
}

func TestMCP_Status_Drift_Clean(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	session := connectMCPTestClientServing(t, withFakeProvider(t, ledgerDir))

	res := callTool(t, session, "ubx_status", map[string]any{
		"stack": "payments",
		"drift": true,
	})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload := res.StructuredContent.(map[string]any)
	if payload["drift_checked"] != true {
		t.Fatalf("expected drift_checked=true, got: %v", payload)
	}
	summary := payload["summary"].(map[string]any)
	if summary["drifted"] != float64(0) {
		t.Fatalf("expected 0 drifted (fixture wasn't mutated), got: %v", summary)
	}
}

func TestMCP_Scan_New(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	session := connectMCPTestClientServing(t, withFakeProvider(t, ubxRoot(t)))

	res := callTool(t, session, "ubx_scan", map[string]any{
		"stack":  "payments",
		"type":   "fake_widget",
		"name":   "scan-tool-fixture",
		"lookup": `{"name":"scan-tool-fixture","tags":{"env":"prod"}}`,
	})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload := res.StructuredContent.(map[string]any)
	if payload["outcome"] != "new" {
		t.Fatalf("expected outcome=new, got: %v", payload)
	}
	proposals, ok := payload["proposals"].([]any)
	if !ok || len(proposals) != 1 {
		t.Fatalf("expected exactly one generated proposal, got: %v", payload["proposals"])
	}
	// ubx_scan must never accept anything -- confirm nothing was
	// appended to the ledger by re-checking via ubx_status.
	statusRes := callTool(t, session, "ubx_status", map[string]any{"stack": "payments"})
	statusPayload := statusRes.StructuredContent.(map[string]any)
	if resources, _ := statusPayload["resources"].([]any); len(resources) != 0 {
		t.Fatalf("ubx_scan must never accept a proposal, but the ledger now has: %v", resources)
	}
}

func TestMCP_Scan_MissingRequiredFields(t *testing.T) {
	// A served stack on purpose: without one this passes on the
	// served-stack refusal instead of on the missing type/name it names.
	session := connectMCPTestClientServing(t, ubxRoot(t))
	res := callTool(t, session, "ubx_scan", map[string]any{"stack": "payments"})
	if !res.IsError {
		t.Fatal("expected an error result when type/name are missing")
	}
	if text := toolTextContent(t, res); !strings.Contains(text, "type") || !strings.Contains(text, "name") {
		t.Fatalf("expected the error to name the missing fields, got: %s", text)
	}
}

// TestMCP_ToolDescriptions_MentionWhatTheyAnswer is a light content
// check on the "tool descriptions are the model's UX" design goal
// (ubiquex-knowledge/records/retired/architecture.md -- MCP server) -- not exhaustive, just confirms
// each description actually explains the tool's purpose in plain
// language rather than being a bare mechanical restatement of its name.
func TestMCP_ToolDescriptions_MentionWhatTheyAnswer(t *testing.T) {
	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	minLen := 80
	for _, tool := range res.Tools {
		if len(tool.Description) < minLen {
			t.Errorf("tool %q description is only %d chars, expected a substantive explanation (>= %d)", tool.Name, len(tool.Description), minLen)
		}
	}
}

func TestMCP_OutputIsValidJSON(t *testing.T) {
	ledgerDir, addr, _ := buildFixtureLedger(t)
	session := connectServingFixture(t, ledgerDir)
	res := callTool(t, session, "ubx_why", map[string]any{"query": addr})
	var decoded map[string]any
	if err := json.Unmarshal([]byte(toolTextContent(t, res)), &decoded); err != nil {
		t.Fatalf("tool text content is not valid JSON: %v", err)
	}
	if decoded["format"] != float64(1) {
		t.Fatalf("expected format=1 (UBI-20's contract), got: %v", decoded["format"])
	}
}
