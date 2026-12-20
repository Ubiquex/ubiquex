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

// TestMCP_Scan_OutIsRefused is UBI-321. ubx_scan used to take an out path
// and write the generated proposal there, wherever the model pointed it.
// The parameter is gone, so a call that still sends it is refused, nothing
// is written either outside the stack root or inside it, and the refusal
// does not repeat the path back.
func TestMCP_Scan_OutIsRefused(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	ledgerDir := ubxRoot(t)
	session := connectMCPTestClient(t)

	outside := filepath.Join(t.TempDir(), "written-by-scan.json")
	inside := filepath.Join(ledgerDir, "written-by-scan.json")
	for _, target := range []string{outside, inside, "~/written-by-scan.json"} {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ubx_scan", Arguments: map[string]any{
			"stack":         "payments",
			"type":          "fake_widget",
			"name":          "scan-out-fixture",
			"lookup":        `{"name":"scan-out-fixture","tags":{"env":"prod"}}`,
			"provider_path": fakeProviderBinary,
			"ledger_dir":    ledgerDir,
			"out":           target,
		}})
		var refusal string
		switch {
		case err != nil:
			refusal = err.Error()
		case res.IsError:
			refusal = toolTextContent(t, res)
		default:
			t.Fatalf("ubx_scan with out %s succeeded; it must be refused: %s", target, toolTextContent(t, res))
		}
		if !strings.Contains(refusal, "out") {
			t.Errorf("the refusal does not name the parameter it refused: %s", refusal)
		}
		if strings.Contains(refusal, target) {
			t.Errorf("the refusal echoes the path back: %s", refusal)
		}
	}
	for _, p := range []string{outside, inside} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("a refused scan created %s (stat err %v)", p, err)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(filepath.Join(home, "written-by-scan.json")); !os.IsNotExist(err) {
			t.Fatalf("a refused scan created a file in the home directory (stat err %v)", err)
		}
	}
}

// TestMCP_Scan_SchemaHasNoWriteParameter: the tool's advertised input
// names no path to write to, so a model is never offered one.
func TestMCP_Scan_SchemaHasNoWriteParameter(t *testing.T) {
	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name != "ubx_scan" {
			continue
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties           map[string]json.RawMessage `json:"properties"`
			AdditionalProperties json.RawMessage            `json:"additionalProperties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema.Properties["out"]; ok {
			t.Fatalf("ubx_scan still advertises out: %s", b)
		}
		if string(schema.AdditionalProperties) != "false" {
			t.Fatalf("ubx_scan's schema allows arguments it does not name, so out would be silently accepted: %s", b)
		}
		for _, desc := range []string{tool.Description, string(b)} {
			if strings.Contains(desc, "--out") || strings.Contains(desc, "path on disk") {
				t.Fatalf("ubx_scan still describes writing to disk: %s", desc)
			}
		}
		return
	}
	t.Fatal("ubx_scan is not registered")
}
