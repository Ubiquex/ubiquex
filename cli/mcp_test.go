package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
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
// subprocess) client to a fresh ubx MCP server -- the same tools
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

// TestMCP_ListTools: the server offers exactly these eight tools (ADR
// 0005), the same ones when started with --serve and without it.
func TestMCP_ListTools(t *testing.T) {
	want := []string{"apply", "history", "plan", "scan", "schema", "stacks", "state", "why"}
	root, _ := servedFixtureStack(t)
	for mode, session := range servedModes(t, root) {
		t.Run(mode, func(t *testing.T) { checkToolList(t, session, want) })
	}
}

func checkToolList(t *testing.T, session *mcp.ClientSession, want []string) {
	t.Helper()
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var got []string
	for _, tool := range res.Tools {
		got = append(got, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %q has no description", tool.Name)
		}
	}
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Fatalf("the server offers %v, want exactly %v", got, want)
	}
	// Boundary by omission (ubiquex-knowledge/records/retired/architecture.md -- MCP server): confirm
	// none of the mutating verbs are exposed, not just that the expected
	// tools are present. push_blueprint (UBI-223) gets the identical
	// treatment as accept/ship/writeback -- irreversible, externally
	// consumed, omitted from registration entirely, never gated.
	for _, forbidden := range []string{"ubx_accept", "ubx_ship", "ubx_writeback", "ubx_revert_plan", "ubx_revert-plan", "push_blueprint", "accept", "approve", "ship"} {
		if slices.Contains(want, forbidden) {
			t.Errorf("test setup bug: %q listed as wanted", forbidden)
		}
		if slices.Contains(got, forbidden) {
			t.Errorf("forbidden mutating tool %q is exposed", forbidden)
		}
	}
}

// TestMCP_NothingNamesARemovedTool: the first MCP tools had names starting
// ubx_, and the last of those are gone (UBI-311). Nothing a model or a
// person reads about this server sends them to one.
func TestMCP_NothingNamesARemovedTool(t *testing.T) {
	cmd := newMCPCmd()
	says := map[string]string{"ubx mcp --help": cmd.Short + cmd.Long + cmd.Flags().FlagUsages()}
	res, err := connectMCPTestClient(t).ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		b, err := json.Marshal(tool)
		if err != nil {
			t.Fatal(err)
		}
		says[tool.Name] = string(b)
	}
	for where, text := range says {
		if at := strings.Index(text, "ubx_"); at >= 0 {
			t.Errorf("%s names a removed tool: %.60s", where, text[at:])
		}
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

// TestMCP_OutputIsValidJSON: every read tool's text content is a JSON
// object that says which format it is.
func TestMCP_OutputIsValidJSON(t *testing.T) {
	root, addr := servedFixtureStack(t)
	session := connectMCPTestClientServing(t, root)
	for tool, args := range map[string]map[string]any{
		"stacks":  {},
		"state":   {"stack": "payments"},
		"schema":  {"stack": "payments"},
		"why":     {"stack": "payments", "subject": addr},
		"history": {"stack": "payments"},
		"scan":    {"stack": "payments"},
	} {
		var decoded map[string]any
		callToolJSON(t, session, tool, args, &decoded)
		if decoded["format"] != float64(1) {
			t.Errorf("%s: expected format=1 (UBI-20's contract), got: %v", tool, decoded["format"])
		}
	}
}
