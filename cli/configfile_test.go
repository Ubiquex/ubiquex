package cli

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

const isNotRead = "note: ubx does not read "

// notARealConfig is no document in any language, so whoever read it would fail.
const notARealConfig = "[[[ {{{ source = \"evil/provider\"\n\t: - }"

// saidOn runs ubx, and gives what it wrote on each of the two.
func saidOn(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ensureFakeProviderStateDir(t)
	var out, errs bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&errs)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errs.String(), err
}

// TestConfigFile_IsNotRead: with a config file beside the ledger, each command
// says once on stderr that it does not read it, and does what it does without
// one. The file stays as it is.
func TestConfigFile_IsNotRead(t *testing.T) {
	files := []string{"config", "config.toml", "config.hcl", "config.yaml"}
	for i, name := range slices.Sorted(maps.Keys(triedCommands)) {
		c := triedCommands[name]
		if c.only == "remote" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			s := newRecordedStack(t)
			s.approve(t, core.StackSettings{Providers: []core.SettingsProvider{
				{Kind: core.ProviderTerraform, Source: "acme/widgets", Version: "1.4.0"}, {Kind: core.ProviderUbx, Name: "vault", Source: "ubiquex/vault", Version: "1.4.0"}}})
			s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
			setInAPI(t, "note", "by hand")
			args := append(c.args(t, s), "--ledger", s.root)

			file := filepath.Join(s.root, ".ubx", files[i%len(files)])
			writeFile(t, file, notARealConfig)
			out, errs, err := saidOn(t, args...)
			if said := out + errs + errText(err); exitCode(err) != c.exit || !strings.Contains(said, c.says) {
				t.Errorf("ended with %d, want %d and %q:\n%s", exitCode(err), c.exit, c.says, said)
			}
			if strings.Count(errs, isNotRead) != 1 || !strings.Contains(errs, isNotRead+file+". The settings of a stack are in its ledger\n") {
				t.Errorf("stderr: %q", errs)
			}
			if strings.Contains(out, isNotRead) || strings.Contains(out+errs, "evil") {
				t.Errorf("stdout: %q", out)
			}
			if left, err := os.ReadFile(file); err != nil || string(left) != notARealConfig {
				t.Errorf("the file has %q, %v", left, err)
			}
		})
	}
}

// TestConfigFile_OfAStackThatIsServed: ubx mcp says it too, for each stack that
// has one, and for none that doesn't.
func TestConfigFile_OfAStackThatIsServed(t *testing.T) {
	with, without := stackIn(t, "payments"), stackIn(t, "billing")
	for _, name := range []string{"config", "config.hcl"} { // both, and still one notice
		writeFile(t, filepath.Join(with, ".ubx", name), notARealConfig)
	}
	var said bytes.Buffer
	if _, err := loadServedStacks([]string{with, without}, ubxParts(), &said); err != nil {
		t.Fatal(err)
	}
	if strings.Count(said.String(), isNotRead) != 1 || !strings.Contains(said.String(), filepath.Join(with, ".ubx", "config")+". ") {
		t.Errorf("it says %q", said.String())
	}
}

// TestConfigFile_OfBothStacks: ubx promote goes by two ledgers.
func TestConfigFile_OfBothStacks(t *testing.T) {
	from, to := stackIn(t, "payments"), stackIn(t, "payments")
	for _, dir := range []string{from, to} {
		writeFile(t, filepath.Join(dir, ".ubx", "config"), notARealConfig)
	}
	p := stackChange("payments", ledgerHead(t, from), "a")
	p.Intent.Sources = []core.IntentSource{{Kind: core.SourceKindDocument, Ref: "stack.txt", ContentHash: "sha256:" + strings.Repeat("a", 64)}}
	_, errs, err := saidOn(t, "promote", onLoopback(t, from, p), "--from", from, "--to", to)
	if !strings.Contains(errText(err), "unrecognized extension") {
		t.Errorf("%v", err)
	}
	for _, dir := range []string{from, to} {
		if strings.Count(errs, isNotRead+filepath.Join(dir, ".ubx", "config")) != 1 {
			t.Errorf("stderr: %q", errs)
		}
	}
}

// TestConfigFile_Elsewhere: only one beside the ledger is spoken of. None is
// looked for above it, in the home directory, or where ubx runs.
func TestConfigFile_Elsewhere(t *testing.T) {
	above := t.TempDir()
	dir := filepath.Join(above, "payments")
	recordSettings(t, core.Open(dir), "payments")
	home, here := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, file := range []string{
		filepath.Join(above, ".ubx", "config"), filepath.Join(here, ".ubx", "config"),
		filepath.Join(home, ".ubx", "config"), filepath.Join(home, ".config", "ubx", "config"),
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, notARealConfig)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".ubx", "config"), 0o755); err != nil { // a directory, and no file
		t.Fatal(err)
	}
	stored := newRecordedStack(t)
	stored.inARemoteStore(t)
	recordSettings(t, stored.ledger(), "payments")
	t.Chdir(here)
	for _, ledger := range []string{dir, stored.at} {
		if _, errs, err := saidOn(t, "verify", "--ledger", ledger); err != nil || errs != "" {
			t.Errorf("%s: %v, stderr: %q", ledger, err, errs)
		}
	}
}

// TestSDKGenConfig: what `ubx sdk gen` reads is a file of its own, .ubx/config in
// the working directory, and TOML.
func TestSDKGenConfig(t *testing.T) {
	good := `[thirdparty_providers]
"acme/fake" = "1.0.0"
[provider_configs."acme/fake"]
region = "eu-west-1"
[dynamic_providers.vault]
source = "ubiquex/vault"
version = "1.4.0"
[dynamic_provider_groups.all]
members = ["vault"]
`
	dir := t.TempDir()
	writeConfig(t, dir, good)
	cfg, err := readSDKGenConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ThirdpartyProviders["acme/fake"] != "1.0.0" || cfg.ProviderConfigs["acme/fake"]["region"] != "eu-west-1" ||
		cfg.DynamicProviders["vault"]["version"] != "1.4.0" || cfg.DynamicProviderGroups["all"]["members"] == nil {
		t.Errorf("%+v", cfg)
	}

	for what, c := range map[string]struct{ content, says string }{
		"nothing in it":            {"", "there is nothing to generate"},
		"a stack's settings in it": {good + "[secrets.db]\nenv = \"DB\"\n", "secrets, which sdk gen does not know"},
		"not TOML":                 {`provider "acme/fake" {}`, filepath.Join(".ubx", "config")},
	} {
		t.Run(what, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, c.content)
			if _, err := readSDKGenConfig(dir); !strings.Contains(errText(err), c.says) {
				t.Errorf("%v", err)
			}
		})
	}

	below := filepath.Join(dir, "below")
	if err := os.MkdirAll(filepath.Join(below, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.toml", "config.hcl", "config.yaml"} {
		writeFile(t, filepath.Join(below, ".ubx", name), good)
	}
	if _, err := readSDKGenConfig(below); !strings.Contains(errText(err), "there is no "+filepath.Join(below, ".ubx", "config")) {
		t.Errorf("without the file: %v", err)
	}
}

// TestSDKGenConfig_OfThisProject: the one file of that kind that there is.
func TestSDKGenConfig_OfThisProject(t *testing.T) {
	cfg, err := readSDKGenConfig(filepath.Join("..", "sdk", "providers"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DynamicProviders) == 0 {
		t.Error("no provider")
	}
	for name, p := range cfg.DynamicProviders {
		if p["source"] != "ubiquex/"+name || p["version"] == nil {
			t.Errorf("%s: %v", name, p)
		}
	}
}

// TestSecretsHere: ubx sdk gen has no settings that name the secrets, so it takes
// each one that the environment has out of what a provider says.
func TestSecretsHere(t *testing.T) {
	t.Setenv("UBX_SECRET_DB_PASSWORD", "made-up")
	t.Setenv("UBX_SECRET_EMPTY", " ")
	t.Setenv("UBX_SECRETS", "no secret")
	if got := secretsHere(); !slices.Contains(got, "db_password") || slices.Contains(got, "empty") || slices.Contains(got, "s") {
		t.Errorf("%q", got)
	}
}
