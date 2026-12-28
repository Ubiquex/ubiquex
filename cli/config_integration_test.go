package cli

import (
	"strings"
	"testing"
)

// setUpConfig writes a .ubx/config with the given content into a fresh
// directory and points configSearchStartDir at it for the calling test.
func setUpConfig(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	writeConfig(t, dir, content)
	withConfigSearchDir(t, dir)
}

func TestScan_HonorsConfigStack(t *testing.T) {
	setUpConfig(t, `stack = "payments"`)
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	out, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--type", "fake_widget",
		"--name", "config-stack-widget",
		"--lookup", `{"name":"config-stack-widget"}`,
		"--ledger-dir", t.TempDir(),
		"--no-attribution",
	)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "payments.fake_widget.config-stack-widget") {
		t.Fatalf("expected the config-supplied stack applied, got: %s", out)
	}
}

func TestScan_CLIStackOverridesConfig(t *testing.T) {
	setUpConfig(t, `stack = "config-stack"`)
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	out, err := runUbx(t, env, "scan",
		"--stack", "cli-stack",
		"--provider", fakeProviderBinary,
		"--type", "fake_widget",
		"--name", "override-widget",
		"--lookup", `{"name":"override-widget"}`,
		"--ledger-dir", t.TempDir(),
		"--no-attribution",
	)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "cli-stack.fake_widget.override-widget") {
		t.Fatalf("expected the explicit --stack to win over config, got: %s", out)
	}
	if strings.Contains(out, "config-stack.") {
		t.Fatalf("config's stack must not have been used, got: %s", out)
	}
}

func TestScan_MissingStackErrorsWhenNeitherCLINorConfigSupplyOne(t *testing.T) {
	setUpConfig(t, "[k8s_audit]\ncluster = \"acme\"\n") // present, but no stack key
	_, err := runUbx(t, nil, "scan",
		"--provider", fakeProviderBinary,
		"--type", "fake_widget",
		"--name", "no-stack-widget",
		"--ledger-dir", t.TempDir(),
	)
	if err == nil {
		t.Fatal("expected an error: no --stack given and config has none either")
	}
	if !strings.Contains(err.Error(), "scan requires --stack") {
		t.Fatalf("expected the usual required-flags error, got: %v", err)
	}
}

func TestScan_HonorsConfigProviderPath(t *testing.T) {
	setUpConfig(t, `
[provider]
path = "`+fakeProviderBinary+`"
`)
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	out, err := runUbx(t, env, "scan",
		"--stack", "payments",
		"--type", "fake_widget",
		"--name", "config-provider-widget",
		"--lookup", `{"name":"config-provider-widget"}`,
		"--ledger-dir", t.TempDir(),
		"--no-attribution",
	)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "payments.fake_widget.config-provider-widget") {
		t.Fatalf("expected the scan to succeed using config's provider path, got: %s", out)
	}
}

func TestLoadConfig_UnknownKeyWarningReachesStderr(t *testing.T) {
	setUpConfig(t, `
stack = "payments"
oops_a_typo = true
`)
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	out, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--type", "fake_widget",
		"--name", "warn-widget",
		"--lookup", `{"name":"warn-widget"}`,
		"--ledger-dir", t.TempDir(),
		"--no-attribution",
	)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "oops_a_typo") {
		t.Fatalf("expected the unknown-key warning surfaced (runUbx merges stderr into the same buffer), got: %s", out)
	}
}
