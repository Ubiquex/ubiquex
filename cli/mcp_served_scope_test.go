package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The served set is the only scope (ADR 0010). These tests stand up a
// served server with a second, real stack root on disk beside it, and
// check that no tool reaches the second one, whether by its stack name or
// by its path. Each runs in both startup modes: --serve, and the working
// directory with no --serve.

// servedModes returns a client per startup mode, each serving exactly
// root's stack.
func servedModes(t *testing.T, root string) map[string]*mcp.ClientSession {
	t.Helper()
	viaServe, err := loadServedSet([]string{root}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("--serve mode: %v", err)
	}
	withConfigSearchDir(t, root)
	viaCwd, err := loadServedSet(nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("working-directory mode: %v", err)
	}
	return map[string]*mcp.ClientSession{
		"--serve":           connectServed(t, viaServe),
		"working directory": connectServed(t, viaCwd),
	}
}

// otherStackRoot is a second real stack root, billing, with a ledger in
// it, that no server here serves.
func otherStackRoot(t *testing.T) string {
	t.Helper()
	root, _, _ := buildFixtureLedger(t)
	writeConfig(t, root, "stack = \"billing\"\n")
	return root
}

func TestMCP_UnservedStackIsRefusedByEveryTool(t *testing.T) {
	served, _ := servedFixtureStack(t)
	otherStackRoot(t)

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"ubx_why", map[string]any{"query": "billing.fake_widget.mcp-fixture"}},
		{"ubx_why", map[string]any{"query": strings.Repeat("a", 64), "stack": "billing"}},
		{"ubx_status", map[string]any{"stack": "billing"}},
		{"ubx_status", map[string]any{"stack": "billing", "drift": true}},
		{"ubx_history", map[string]any{"stack": "billing"}},
		{"ubx_scan", map[string]any{
			"stack": "billing", "type": "fake_widget", "name": "mcp-fixture",
			"lookup": `{"name":"mcp-fixture"}`,
		}},
		{"state", map[string]any{"stack": "billing"}},
		{"schema", map[string]any{"stack": "billing"}},
		{"why", map[string]any{"stack": "billing", "subject": "billing.fake_widget.mcp-fixture"}},
		{"history", map[string]any{"stack": "billing"}},
		{"history", map[string]any{"stack": "billing", "before": strings.Repeat("a", 64)}},
		{"scan", map[string]any{"stack": "billing"}},
		{"scan", map[string]any{"stack": "billing", "address": "billing.fake_widget.mcp-fixture"}},
		{"plan", map[string]any{"stack": "billing", "intent": map[string]any{}}},
		{"apply", map[string]any{"stack": "billing", "proposal_hash": strings.Repeat("a", 64)}},
	}
	for mode, session := range servedModes(t, served) {
		for _, c := range calls {
			msg := callToolError(t, session, c.tool, c.args)
			if !strings.Contains(msg, `stack "billing" is not served here`) || !strings.Contains(msg, "Served stacks: payments") {
				t.Errorf("%s, %s %v: want a refusal naming the served stacks, got: %s", mode, c.tool, c.args, msg)
			}
		}
	}
}

// ledger_dir is never honoured: a call that still sends one, naming the
// other stack's root, is refused before any handler runs, so nothing is
// read from that root.
func TestMCP_LedgerDirIsNeverHonoured(t *testing.T) {
	served, _ := servedFixtureStack(t)
	other := otherStackRoot(t)

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"ubx_why", map[string]any{"query": "billing.fake_widget.mcp-fixture", "ledger_dir": other}},
		{"ubx_status", map[string]any{"stack": "payments", "ledger_dir": other}},
		{"ubx_history", map[string]any{"stack": "payments", "ledger_dir": other}},
		{"history", map[string]any{"stack": "payments", "ledger_dir": other}},
		{"scan", map[string]any{"stack": "payments", "ledger_dir": other}},
		{"ubx_scan", map[string]any{
			"stack": "payments", "type": "fake_widget", "name": "mcp-fixture",
			"lookup":     `{"name":"mcp-fixture"}`,
			"ledger_dir": other,
		}},
	}
	for mode, session := range servedModes(t, served) {
		for _, c := range calls {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
			var refusal string
			switch {
			case err != nil:
				refusal = err.Error()
			case res.IsError:
				refusal = toolTextContent(t, res)
			default:
				t.Fatalf("%s, %s with ledger_dir succeeded; it must be refused: %s", mode, c.tool, toolTextContent(t, res))
			}
			if !strings.Contains(refusal, "ledger_dir") {
				t.Errorf("%s, %s: the refusal does not name ledger_dir: %s", mode, c.tool, refusal)
			}
		}
	}

	// And the input schemas offer no path to a stack at all.
	session := connectMCPTestClientServing(t, served)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "ledger_dir") {
			t.Errorf("%s still advertises ledger_dir: %s", tool.Name, b)
		}
	}
}
