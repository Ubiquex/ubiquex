package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A served root, and the two ways a path once lied to a caller.
//
// Both were reported from a real Claude Desktop session against the
// live server, back when every tool took a ledger_dir. No tool
// takes a path now (ADR 0010); the only paths are the --serve roots, and
// both properties still have to hold for them.
//
// First: a wrong path came back as a successful empty result. core.Open
// is a pure constructor that stats nothing (core/ledger.go), so a
// ledger "opened" at a directory that does not exist walks an absent
// tree, finds no proposals, and reports total: 0 with no error. A
// served root that is not a ubx root is refused at startup instead.
//
// Second: a leading tilde was not expanded. An MCP client launches the
// server from a JSON config with no shell in front of it, so
// "--serve ~/stacks/payments" arrives with the tilde intact.

// A path that is wrong is refused by what is wrong with it. A directory that is
// there and is no stack is a new one, and every tool says so
// (TestNewStack_WaysToStart).
func TestMCPServeRoot_ADirectoryThatIsNotThereIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-such-directory")
	_, err := loadServedStacks([]string{path}, ubxParts(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), path+" does not exist") {
		t.Fatalf("%v", err)
	}
}

// A stack that nobody has begun does not answer as one that has no resources. An
// agent would take a wrong path for an empty stack.
func TestMCPServeRoot_FreshlyInitializedRootIsNew(t *testing.T) {
	session := connectMCPTestClientServing(t, ubxRoot(t))
	if got := callToolError(t, session, "state", map[string]any{"stack": "payments"}); !strings.Contains(got, newStackWords) {
		t.Errorf("%s", got)
	}
}

// A ledger that `ubx accept --ledger <dir>` made has no config file. Its
// entries say which stack it is.
func TestMCPServeRoot_ALedgerWithoutAConfigNamesItsStack(t *testing.T) {
	root, addr, _ := buildFixtureLedger(t)
	served, err := loadServedStacks([]string{root}, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	res := callTool(t, connectServed(t, served), "why", map[string]any{"stack": "payments", "subject": addr})
	if res.IsError {
		t.Errorf("%s", toolTextContent(t, res))
	}
}

// A leading tilde in a --serve root resolves against the server's home
// and serves the real ledger there.
func TestMCPServeRoot_TildeExpandsToTheRealLedger(t *testing.T) {
	home := t.TempDir()
	orig := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { userHomeDir = orig })

	stackDir := filepath.Join(home, "payments")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, addr, _ := buildFixtureLedgerAt(t, stackDir)
	writeConfig(t, stackDir, "stack = \"payments\"\n")

	served, err := loadServedStacks([]string{"~/payments"}, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("a tilde root was not expanded: %v", err)
	}
	if got := served.byName["payments"].at.dir; got != stackDir {
		t.Fatalf("~/payments resolved to %s, want %s", got, stackDir)
	}
	session := connectServed(t, served)
	res := callTool(t, session, "why", map[string]any{"stack": "payments", "subject": addr})
	if res.IsError {
		t.Fatalf("why against a tilde-served root: %s", toolTextContent(t, res))
	}
	served, err = loadServedStacks([]string{"payments=~/payments"}, ubxParts(), &bytes.Buffer{})
	if err != nil || served.byName["payments"].at.dir != stackDir {
		t.Fatalf("with a name before it: %v", err)
	}
}

// A bare "~" is the home directory itself, not a directory named "~".
func TestMCPServeRoot_BareTildeIsHome(t *testing.T) {
	home := t.TempDir()
	orig := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { userHomeDir = orig })
	buildFixtureLedgerAt(t, home)
	writeConfig(t, home, "stack = \"payments\"\n")

	served, err := loadServedStacks([]string{"~"}, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("a bare ~ was not treated as the home directory: %v", err)
	}
	if got := served.byName["payments"].at.dir; got != home {
		t.Fatalf("~ resolved to %s, want %s", got, home)
	}
}

// ~user is refused rather than guessed at. Resolving another user's
// home is not portably available here, and a wrong guess yields a
// real-looking absolute path.
func TestMCPServeRoot_TildeUserIsRefused(t *testing.T) {
	_, err := loadServedStacks([]string{"~someoneelse/stacks/payments"}, ubxParts(), &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected ~user to be refused")
	}
	if !strings.Contains(err.Error(), "~user") {
		t.Fatalf("expected the error to explain that ~user is what it cannot resolve, got: %v", err)
	}
	if strings.Contains(err.Error(), "not a ubx root") {
		t.Fatalf("~user must be refused as unresolvable, not silently expanded and then reported as a bad path: %v", err)
	}
}

func TestExpandTilde(t *testing.T) {
	home := t.TempDir()
	orig := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { userHomeDir = orig })

	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: ""},
		{in: ".", want: "."},
		{in: "/abs/path", want: "/abs/path"},
		{in: "relative/path", want: "relative/path"},
		{in: "~", want: home},
		{in: "~/", want: home},
		{in: "~/stacks/payments", want: filepath.Join(home, "stacks/payments")},
		// Only a LEADING tilde is special: "~" anywhere else is an
		// ordinary, legal character in a path.
		{in: "stacks/~backup", want: "stacks/~backup"},
		{in: "~someoneelse/stacks", wantErr: true},
		{in: "~root", wantErr: true},
	} {
		got, err := expandTilde(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("expandTilde(%q) = %q, want an error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("expandTilde(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("expandTilde(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
