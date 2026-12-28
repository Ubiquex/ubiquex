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

// notARoot is a real, readable directory that has nothing to do with
// ubx -- the "wrong path" case, distinct from a path that is simply
// absent.
func notARoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("unrelated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMCPServeRoot_NotAUbxRootIsRefused(t *testing.T) {
	for _, dir := range []struct{ name, path string }{
		{"nonexistent", filepath.Join(t.TempDir(), "no-such-directory")},
		{"real directory, never a ubx root", notARoot(t)},
	} {
		t.Run(dir.name, func(t *testing.T) {
			_, err := loadServedStacks([]string{dir.path}, ubxParts(), &bytes.Buffer{})
			if err == nil {
				t.Fatal("a path that is not a ubx root was served")
			}
			if !strings.Contains(err.Error(), "not a ubx root") {
				t.Errorf("expected the error to say the path is not a ubx root, got: %v", err)
			}
			if !strings.Contains(err.Error(), dir.path) {
				t.Errorf("the error must name the path it rejected, got: %v", err)
			}
		})
	}
}

// A stack that genuinely tracks nothing still answers. `ubx init` writes
// .ubx/config.hcl and no ledger/ at all (ledger/ is created lazily on
// the first accept), so this is the exact shape a freshly initialized
// stack has.
func TestMCPServeRoot_FreshlyInitializedRootReportsZero(t *testing.T) {
	dir := ubxRoot(t)
	if _, err := os.Stat(filepath.Join(dir, "ledger")); !os.IsNotExist(err) {
		t.Fatalf("precondition failed: a freshly initialized root has no ledger/ yet, stat said: %v", err)
	}

	session := connectMCPTestClientServing(t, dir)
	res := callTool(t, session, "state", map[string]any{"stack": "payments"})
	if res.IsError {
		t.Fatalf("a freshly initialized stack must report zero resources, not an error: %s", toolTextContent(t, res))
	}
	summary := res.StructuredContent.(map[string]any)["summary"].(map[string]any)
	if summary["total"] != float64(0) {
		t.Fatalf("expected total: 0, got: %v", summary)
	}
}

// The root check is for `.ubx/`, not for a config file. A ledger built by
// `ubx accept --ledger-dir <dir>` holds .ubx/ but no config, so it is a
// ubx root; it cannot be served only because nothing names its stack,
// and the refusal says that rather than calling it not a root.
func TestMCPServeRoot_AcceptedLedgerWithoutConfigIsARootWithNoStackName(t *testing.T) {
	ledgerDir, _, _ := buildFixtureLedger(t)
	if pickConfigFile(ledgerDir) != "" {
		t.Fatalf("precondition failed: this fixture is meant to have no config file of its own, found %q", pickConfigFile(ledgerDir))
	}
	_, err := loadServedStacks([]string{ledgerDir}, ubxParts(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "names no stack") || strings.Contains(err.Error(), "not a ubx root") {
		t.Fatalf("want the no-stack-name refusal, got %v", err)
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
	if got := served.byName["payments"].Root; got != stackDir {
		t.Fatalf("~/payments resolved to %s, want %s", got, stackDir)
	}
	session := connectServed(t, served)
	res := callTool(t, session, "why", map[string]any{"stack": "payments", "subject": addr})
	if res.IsError {
		t.Fatalf("why against a tilde-served root: %s", toolTextContent(t, res))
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
	if got := served.byName["payments"].Root; got != home {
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
