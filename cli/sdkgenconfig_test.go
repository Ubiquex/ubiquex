package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
