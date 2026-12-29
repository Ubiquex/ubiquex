package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
)

// remoteStoreName is what remoteStoreFixture returns.
const remoteStoreName = "mem://acme-ledger"

// A served stack's root supplies its config, not just its ledger.
//
// This was once a ledger_dir bug: each handler called LoadConfig from
// os.Getwd(), so the ledger opened at ledger_dir while the config came
// from wherever the server process happened to be started, and a call
// naming one stack ran under another stack's provider identity and
// ledger store. No tool takes ledger_dir any more (ADR 0010), but the
// property still has to hold for each served root: its config is read
// from it, cascading upward from it, never from the server's cwd.

// remoteStoreRoot writes a stack root whose .ubx/config names stack
// payments and a remote ledger store, and returns it. Which config a
// served stack resolved is visible in its Cfg.Ledger.Store.
//
// The store name comes from remoteStoreFixture, which redirects the
// openRemoteLedgerStore seam at an in-memory bucket. A literal
// "s3://..." here would be a real bucket address: an earlier draft of
// this file used one and a test run made a genuine AWS GetObject with
// the machine's own credentials. Every remote open in these tests must
// be unable to leave the process even when the code under test is
// broken, since a test for "did it open the WRONG ledger" is exactly
// the one that opens it.
func remoteStoreRoot(t *testing.T) string {
	t.Helper()
	storeName, _ := remoteStoreFixture(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "stack = \"payments\"\nledger = { store = \"" + storeName + "\" }\n"
	if err := os.WriteFile(filepath.Join(dir, ".ubx", "config.hcl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// connectServed connects a client to a server over an already-loaded
// served set, with the approval page started as `ubx mcp` starts it.
func connectServed(t *testing.T, served *servedStacks) *mcp.ClientSession {
	t.Helper()
	page, err := approval.NewLoopback("127.0.0.1:0", pendingLookup(served), servedPlanConsumed(served), servedPlanDeclined(served))
	if err != nil {
		t.Fatalf("approval page: %v", err)
	}
	t.Cleanup(func() { page.Close() })
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := newMCPServer(served, page).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// The core claim: with the server's own cwd configured for a remote
// store and --serve naming a plain git ledger root, calls read the git
// ledger the root holds.
func TestMCP_ConfigComesFromTheServedRootNotTheServersCwd(t *testing.T) {
	// The fixture ledger is built first, on purpose: buildFixtureLedger
	// runs real ubx commands that read the cascade themselves, so seeding
	// it after the cwd was pointed at a remote store would have the
	// fixture write into that store rather than into its own directory.
	stackRoot, addr, _ := buildFixtureLedger(t)
	writeConfig(t, stackRoot, "stack = \"payments\"\n")

	withConfigSearchDir(t, remoteStoreRoot(t))

	session := connectMCPTestClientServing(t, stackRoot)
	res := callTool(t, session, "state", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", toolTextContent(t, res))
	}
	resources, _ := res.StructuredContent.(map[string]any)["resources"].([]any)
	if len(resources) != 1 {
		t.Fatalf("expected the one resource in the served root's own ledger, got: %v", res.StructuredContent)
	}

	whyRes := callTool(t, session, "why", map[string]any{"stack": "payments", "subject": addr})
	if whyRes.IsError {
		t.Fatalf("why did not read the served root's own config: %s", toolTextContent(t, whyRes))
	}
}

// Without --serve the served root is the server's own working directory,
// and its config is what calls run under.
func TestMCP_ConfigWithoutServeIsTheCwdRoots(t *testing.T) {
	cwdRoot := remoteStoreRoot(t)
	withConfigSearchDir(t, cwdRoot)

	served, err := loadServedSet(nil, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("loadServedSet: %v", err)
	}
	st := served.byName["payments"]
	if st == nil || st.Root != cwdRoot || st.file.Config.Ledger.Store != remoteStoreName {
		t.Fatalf("the cwd root's own config was not the served stack's: %+v", st)
	}
	session := connectServed(t, served)
	res := callTool(t, session, "state", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("state against the cwd root's remote store: %s", toolTextContent(t, res))
	}
}

// The cascade still walks UPWARD from a served root, so a config in a
// parent directory is found exactly as it is from cwd -- the direct
// guard on resolveStackRoot returning an absolute path, since
// filepath.Dir(".") is "." and a relative start would stop at the first
// directory.
func TestMCP_ConfigCascadesUpwardFromTheServedRoot(t *testing.T) {
	parent := remoteStoreRoot(t)
	child := filepath.Join(parent, "stacks", "payments")
	if err := os.MkdirAll(filepath.Join(child, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}

	served, err := loadServedStacks([]string{child}, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("loadServedStacks: %v", err)
	}
	if st := served.byName["payments"]; st == nil || st.file.Config.Ledger.Store != remoteStoreName {
		t.Fatalf("the cascade did not walk upward from the served root, so the parent's config was missed: %+v", st)
	}
}

// A served root whose own config differs from a parent's still wins:
// nearest-directory-wins is the cascade's existing rule.
func TestMCP_ConfigAtTheServedRootBeatsItsParent(t *testing.T) {
	parent := remoteStoreRoot(t)
	child := filepath.Join(parent, "stacks", "payments")
	if err := os.MkdirAll(filepath.Join(child, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, ".ubx", "config.hcl"), []byte("ledger = { store = \"git\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	session := connectMCPTestClientServing(t, child)
	res := callTool(t, session, "state", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("the nearer config declaring a git store was not honoured: %s", toolTextContent(t, res))
	}
	summary := res.StructuredContent.(map[string]any)["summary"].(map[string]any)
	if summary["total"] != float64(0) {
		t.Fatalf("expected an empty git ledger at the child root, got: %v", summary)
	}
}
