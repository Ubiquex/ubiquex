package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPScan_OutIsRefused is UBI-321. The first scan tool took an out path
// and wrote the proposal it generated there, wherever the model pointed it.
// scan has no such parameter, so a call that sends it is refused, nothing
// is written either outside the stack root or inside it, and the refusal
// does not repeat the path back.
func TestMCPScan_OutIsRefused(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	ledgerDir := withFakeProvider(t, ubxRoot(t))
	session := connectMCPTestClientServing(t, ledgerDir)

	outside := filepath.Join(t.TempDir(), "written-by-scan.json")
	inside := filepath.Join(ledgerDir, "written-by-scan.json")
	for _, target := range []string{outside, inside, "~/written-by-scan.json"} {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "scan", Arguments: map[string]any{
			"stack":  "payments",
			"type":   "fake_widget",
			"name":   "scan-out-fixture",
			"lookup": `{"name":"scan-out-fixture","tags":{"env":"prod"}}`,
			"out":    target,
		}})
		var refusal string
		switch {
		case err != nil:
			refusal = err.Error()
		case res.IsError:
			refusal = toolTextContent(t, res)
		default:
			t.Fatalf("scan with out %s succeeded; it must be refused: %s", target, toolTextContent(t, res))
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
