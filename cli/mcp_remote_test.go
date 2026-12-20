package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// UBI-32: the MCP surface (`ubx_why`/`ubx_status`/`ubx_scan`) now reads
// `.ubx/config`'s own `[ledger]` table exactly like the CLI's own --json
// paths do -- a real, if narrow, divergence this session found:
// computeWhyJSON/computeStatusJSON/computeScanJSON had quietly stopped
// being literally shared code with cli/why.go/status.go/scan.go's own
// RunE the moment those grew their own openLedgerForStack call
// (UBI-32, an earlier session), leaving these three MCP-only functions
// as the last unwired git-local-only readers.

// servedRemoteRoot is remoteConfigDir whose config also names the stack,
// as a served root's must, and a client connected to a server serving it.
func servedRemoteRoot(t *testing.T, storeName string) *mcp.ClientSession {
	t.Helper()
	dir := remoteConfigDir(t, storeName)
	writeConfig(t, dir, "stack = \"payments\"\n\n[ledger]\nstore = \""+storeName+"\"\n")
	return connectMCPTestClientServing(t, dir)
}

// A bare proposal ID names no stack, and the old "--stack is required
// for a remote store" error is unreachable now that every call names a
// served stack: the refusal is the served-stack one, listing the names.
func TestMCP_Why_RemoteStore_ProposalID_RequiresStack(t *testing.T) {
	storeName, _ := remoteStoreFixture(t)
	session := servedRemoteRoot(t, storeName)

	res := callTool(t, session, "ubx_why", map[string]any{
		"query": "3ff1769e2c4d2cadc8e492cce9ae5b465b9263b3f39a5aae946617ae8fc028c0",
	})
	if !res.IsError {
		t.Fatal("expected an error -- a bare proposal-id query names no stack")
	}
	if text := toolTextContent(t, res); !strings.Contains(text, "stack is required. Served stacks: payments") {
		t.Fatalf("expected the refusal to name the served stacks, got: %s", text)
	}
}

func TestMCP_Why_RemoteStore_ProposalID_WithStack_ReadsFromStore(t *testing.T) {
	storeName, bucket := remoteStoreFixture(t)
	session := servedRemoteRoot(t, storeName)

	// Accept a real proposal directly against the shared bucket first --
	// ubx_why's own job is reading it back, not creating it. A local
	// accept: this used to seed through `accept --from-merge`, removed in
	// UBI-300, and the proposal's ID does not depend on how it was
	// accepted.
	proposalPath := filepath.Join(t.TempDir(), "proposal.json")
	writeFile(t, proposalPath, draftProposalJSON)
	if _, err := runUbx(t, nil, "accept", proposalPath, "--ledger-dir", "."); err != nil {
		t.Fatalf("seed accept: %v", err)
	}
	_ = bucket

	res := callTool(t, session, "ubx_why", map[string]any{
		"query": "3ac4ad60be63780420495d6f6dc16e06c206ad5960fa0a664facce27e73ec6ae",
		"stack": "payments",
	})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T", res.StructuredContent)
	}
	proposal, ok := payload["proposal"].(map[string]any)
	if !ok || proposal["id"] != "3ac4ad60be63780420495d6f6dc16e06c206ad5960fa0a664facce27e73ec6ae" {
		t.Fatalf("expected the proposal read back from the remote store, got: %v", payload)
	}
}

func TestMCP_Status_RemoteStore_RequiresStack(t *testing.T) {
	storeName, _ := remoteStoreFixture(t)
	session := servedRemoteRoot(t, storeName)

	res := callTool(t, session, "ubx_status", map[string]any{})
	if !res.IsError {
		t.Fatal("expected an error -- ubx_status names the served stack it reports on")
	}
	if text := toolTextContent(t, res); !strings.Contains(text, "stack is required. Served stacks: payments") {
		t.Fatalf("expected the refusal to name the served stacks, got: %s", text)
	}
}

func TestMCP_Scan_RemoteStore_WritesToConfiguredStore(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	storeName, bucket := remoteStoreFixture(t)
	session := servedRemoteRoot(t, storeName)

	res := callTool(t, session, "ubx_scan", map[string]any{
		"stack":         "payments",
		"type":          "fake_widget",
		"name":          "mcp-remote-fixture",
		"lookup":        `{"name":"mcp-remote-fixture","tags":{"env":"prod"}}`,
		"provider_path": fakeProviderBinary,
	})
	if res.IsError {
		t.Fatalf("expected success, got error: %s", toolTextContent(t, res))
	}
	payload := res.StructuredContent.(map[string]any)
	if payload["outcome"] != "new" {
		t.Fatalf("expected outcome=new, got: %v", payload)
	}
	// ubx_scan itself never writes to the ledger (it's read-only), but it
	// does read the salt from the configured store -- confirming this
	// reached the shared bucket at all, not git-local, proves the fix.
	if bucketIsEmpty(t, bucket) {
		t.Fatal("expected ubx_scan to have touched the configured remote store (its own salt object), not git-local")
	}
}
