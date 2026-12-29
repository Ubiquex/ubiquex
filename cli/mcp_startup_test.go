package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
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
	if served.byName["payments"].at.dir != root {
		t.Fatalf("served root = %s, want %s", served.byName["payments"].at.dir, root)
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
	if _, _, err := startServing(nil, "127.0.0.1:0", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "which holds no stack") {
		t.Fatalf("a directory inside a ubx root must not serve the root above it: got %v", err)
	}
}

// TestMCPStartup_TheVariable: UBX_LEDGER names the ledger if --serve doesn't, before
// the working directory, and can have a login that the server doesn't repeat.
func TestMCPStartup_TheVariable(t *testing.T) {
	here := t.TempDir()
	recordSettings(t, core.Open(here), "here")
	withConfigSearchDir(t, here)
	address, _ := remoteStoreFixture(t)
	recordSettings(t, openAt(t, address), "payments")
	web := t.TempDir()
	recordSettings(t, core.Open(web), "web")

	for name, c := range map[string]struct {
		serve    []string
		variable string
		want     string
	}{
		"a store":               {nil, remoteWithLogin, "payments"},
		"a directory":           {nil, web, "web"},
		"with a name":           {nil, "web=" + web, "web"},
		"--serve wins":          {[]string{web}, remoteWithLogin, "web"},
		"the working directory": {nil, "", "here"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ledgerVariable, c.variable)
			var said bytes.Buffer
			served, page, err := startServing(c.serve, "127.0.0.1:0", &said)
			if err != nil {
				t.Fatal(err)
			}
			defer page.Close()
			if got := served.names(); !slices.Equal(got, []string{c.want}) {
				t.Errorf("it serves %q, want %s", got, c.want)
			}
			hasNoLogin(t, "stderr", said.String())
		})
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
		"which holds no stack", // what is wrong
		".ubx/",                // what a stack's directory has
		"--serve <directory or address of its ledger>", // how to name stacks explicitly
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
