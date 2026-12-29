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

// A served stack's root supplies its config, not just its ledger.
//
// This was once a ledger_dir bug: each handler called LoadConfig from
// os.Getwd(), so the ledger opened at ledger_dir while the config came
// from wherever the server process happened to be started, and a call
// naming one stack ran under another stack's provider identity. No tool
// takes ledger_dir any more (ADR 0010), but the
// property still has to hold for each served root: its config is read
// from it, cascading upward from it, never from the server's cwd.

// rootOfCluster writes a stack root whose .ubx/config names stack payments and a
// Kubernetes cluster, and returns it. Which config a served stack resolved is
// visible in that.
func rootOfCluster(t *testing.T, cluster string) string {
	t.Helper()
	dir := t.TempDir()
	writeConfig(t, dir, "stack = \"payments\"\n[k8s_audit]\ncluster = \""+cluster+"\"\n")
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

// The core claim: a server whose own cwd has another config takes nothing from it.
func TestMCP_ConfigComesFromTheServedRootNotTheServersCwd(t *testing.T) {
	root := rootOfCluster(t, "served")
	withConfigSearchDir(t, rootOfCluster(t, "cwd"))
	requireCluster(t, "served", root)
}

// Without --serve the served root is the server's own working directory,
// and its config is what calls run under.
func TestMCP_ConfigWithoutServeIsTheCwdRoots(t *testing.T) {
	withConfigSearchDir(t, rootOfCluster(t, "cwd"))
	requireCluster(t, "cwd")
}

// The cascade still walks UPWARD from a served root, so a config in a
// parent directory is found exactly as it is from cwd -- the direct
// guard on resolveServed returning an absolute path, since
// filepath.Dir(".") is "." and a relative start would stop at the first
// directory. The nearest one wins.
func TestMCP_ConfigCascadesUpwardFromTheServedRoot(t *testing.T) {
	parent := rootOfCluster(t, "parent")
	child := filepath.Join(parent, "stacks", "payments")
	if err := os.MkdirAll(filepath.Join(child, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	requireCluster(t, "parent", child)
	writeConfig(t, child, "[k8s_audit]\ncluster = \"child\"\n")
	requireCluster(t, "child", child)
}

func requireCluster(t *testing.T, want string, serve ...string) {
	t.Helper()
	served, err := loadServedSet(serve, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if st := served.byName["payments"]; st == nil || st.file.Config.K8sAudit.Cluster != want {
		t.Fatalf("serving %v, the config is %+v, want the one of %s", serve, st, want)
	}
}

// TestMCP_ARemoteStackHasNoConfig: what lies in the server's own directory says
// nothing about a stack whose ledger is in a store.
func TestMCP_ARemoteStackHasNoConfig(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	withConfigSearchDir(t, rootOfCluster(t, "cwd"))
	requireCluster(t, "", roots["payments"])
}
