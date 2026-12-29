package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The served set always exists (UBI-302, decided 2026-11-15): with
// --serve it is the roots named, without it the working directory if
// that is a ubx root, and otherwise the server does not start. One test
// per startup case.

func TestMCPStartup_UbxRootWithoutServeServesThatStack(t *testing.T) {
	root, _ := servedFixtureStack(t)
	withConfigSearchDir(t, root)

	var errOut bytes.Buffer
	served, page, err := startServing(nil, "127.0.0.1:0", &errOut)
	if err != nil {
		t.Fatalf("startServing in a ubx root: %v", err)
	}
	defer page.Close()
	if got := strings.Join(served.names(), ","); got != "payments" {
		t.Fatalf("served set = %q, want exactly payments", got)
	}
	if served.byName["payments"].Root != root {
		t.Fatalf("served root = %s, want %s", served.byName["payments"].Root, root)
	}
	if page.URL() == "" || !strings.Contains(errOut.String(), page.URL()) {
		t.Fatalf("approval page did not start in the no --serve mode: %q", errOut.String())
	}
}

func TestMCPStartup_NoWalkUpwardFromASubdirectory(t *testing.T) {
	root, _ := servedFixtureStack(t)
	sub := filepath.Join(root, "modules", "network")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	withConfigSearchDir(t, sub)
	if _, _, err := startServing(nil, "127.0.0.1:0", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not a ubx root") {
		t.Fatalf("a directory inside a ubx root must not serve the root above it: got %v", err)
	}
}

func TestMCPStartup_RootWithNoStackNameIsRefusedTheSameInBothModes(t *testing.T) {
	noStack := t.TempDir()
	writeConfig(t, noStack, "[ledger]\nstore = \"file://"+t.TempDir()+"\"\n")

	_, _, serveErr := startServing([]string{noStack}, "127.0.0.1:0", &bytes.Buffer{})
	if serveErr == nil || !strings.Contains(serveErr.Error(), "names no stack") {
		t.Fatalf("--serve a root with no stack name: got %v", serveErr)
	}

	withConfigSearchDir(t, noStack)
	_, _, cwdErr := startServing(nil, "127.0.0.1:0", &bytes.Buffer{})
	if cwdErr == nil {
		t.Fatal("a working directory whose config names no stack started a server")
	}
	if cwdErr.Error() != serveErr.Error() {
		t.Fatalf("the two modes refuse differently:\n  --serve: %s\n  cwd:     %s", serveErr, cwdErr)
	}
}

func TestMCPStartup_OutsideAUbxRootExitsNonZeroBeforeTheHandshake(t *testing.T) {
	dir := t.TempDir()
	withConfigSearchDir(t, dir)

	out, err := runUbx(t, nil, "mcp")
	if err == nil {
		t.Fatal("ubx mcp outside a ubx root, without --serve, started")
	}
	var exit *ExitCodeError
	if !errors.As(err, &exit) || exit.Code == 0 {
		t.Fatalf("want a non-zero exit, got %#v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		dir,                    // where it was started
		"not a ubx root",       // what is wrong
		".ubx/",                // what a ubx root is
		"stack = ",             // ...including the stack name it must set
		"--serve <stack-root>", // how to name stacks explicitly
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("startup refusal does not say %q:\n%s", want, msg)
		}
	}
	// startServing runs, and refuses, before newMCPServer exists: nothing
	// was written as protocol output and no approval page was announced.
	if strings.Contains(out, "approval page at") {
		t.Fatalf("the approval page started for a server that refused to start: %q", out)
	}
}
