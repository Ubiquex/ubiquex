package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// noSecrets are those of a stack that declares none.
func noSecrets() *stackSecrets { return newStackSecrets(&Config{}, envSecrets{}) }

// UBI-351, ADR 0013: a stack's config declares its secrets.

const inConfig = "Tr0ub4dor-in-the-config"

func loadConfigText(t *testing.T, name, text string) (*Config, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".ubx", name), text)
	withConfigSearchDir(t, dir)
	var warn bytes.Buffer
	cfg, err := LoadConfig(&warn)
	return cfg, warn.String(), err
}

func TestConfig_DeclaresSecrets(t *testing.T) {
	for name, text := range map[string]string{
		"config":      "stack = \"p\"\n\n[secrets]\ndb_password = { env = \"PAYMENTS_DB_PASSWORD\" }\n\"a.b-c\" = { env = \"_X1\" }\n",
		"config.yaml": "stack: p\nsecrets:\n  db_password:\n    env: PAYMENTS_DB_PASSWORD\n  a.b-c:\n    env: _X1\n",
		"config.hcl":  "stack = \"p\"\nsecrets = {\n  db_password = { env = \"PAYMENTS_DB_PASSWORD\" }\n  \"a.b-c\" = { env = \"_X1\" }\n}\n",
	} {
		cfg, warned, err := loadConfigText(t, name, text)
		if err != nil || warned != "" {
			t.Errorf("%s: %v, %s", name, err, warned)
			continue
		}
		if want := map[string]SecretSource{"db_password": {Env: "PAYMENTS_DB_PASSWORD"}, "a.b-c": {Env: "_X1"}}; !reflect.DeepEqual(cfg.Secrets, want) {
			t.Errorf("%s: %+v", name, cfg.Secrets)
		}
	}
}

// TestConfig_RefusesBadSecrets: a source nobody knows, and a value where a
// source belongs, are refused when the file is read. A value may have been
// written there, so no error repeats what is, in any of the three formats and
// also when the file can't be parsed.
func TestConfig_RefusesBadSecrets(t *testing.T) {
	for _, c := range []struct{ name, file, text, says string }{
		{"a value", "config", "[secrets]\ndb = \"" + inConfig + "\"\n", "secrets.db says no source"},
		{"a number", "config", "[secrets]\ndb = 7302915\n", "secrets.db says no source"},
		{"a list", "config", "[secrets]\ndb = [\"" + inConfig + "\"]\n", "secrets.db says no source"},
		{"an unknown source", "config", "[secrets]\ndb = { vault = \"" + inConfig + "\" }\n", "secrets.db has a source that ubx does not know"},
		{"value as a source", "config", "[secrets]\ndb = { value = \"" + inConfig + "\" }\n", "secrets.db has a source that ubx does not know"},
		{"two sources", "config", "[secrets]\ndb = { env = \"A\", value = \"" + inConfig + "\" }\n", "secrets.db has to have exactly one source"},
		{"none", "config", "[secrets]\ndb = {}\n", "secrets.db has to have exactly one source"},
		{"a value as env", "config", "[secrets]\ndb = { env = \"" + inConfig + "\" }\n", "secrets.db: env is not the name of an environment variable"},
		{"env is a table", "config", "[secrets]\ndb = { env = { v = \"" + inConfig + "\" } }\n", "secrets.db: env is not the name"},
		{"no table", "config", "secrets = \"" + inConfig + "\"\n", "secrets is not a table"},
		{"a bad name", "config", "[secrets]\n\"a b\" = { env = \"A\" }\n", "can't be the name of a secret"},
		{"yaml, a value", "config.yaml", "secrets:\n  db: " + inConfig + "\n", "secrets.db says no source"},
		{"yaml, a number", "config.yaml", "secrets:\n  db: 007302915\n", "can't be read"},
		{"hcl, a value", "config.hcl", "secrets = { db = \"" + inConfig + "\" }\n", "secrets.db says no source"},
		{"toml that is none", "config", "stack = \"p\"\n[secrets]\ndb = " + inConfig + "\n", "at line 3"},
		{"toml, unclosed", "config", "[secrets]\ndb = \"" + inConfig + "\n", "can't be read"},
		{"yaml that is none", "config.yaml", "secrets:\n  db: \"" + inConfig + "\n", "can't be read"},
		{"yaml, not a map", "config.yaml", "secrets: {db: *" + inConfig + "}\n", "can't be read"},
		{"hcl that is none", "config.hcl", "secrets = { db = " + inConfig + " }\n", "can't be read"},
	} {
		_, warned, err := loadConfigText(t, c.file, c.text)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v; want %q", c.name, err, c.says)
			continue
		}
		for _, part := range []string{inConfig, "Tr0ub4dor", "7302915"} {
			if strings.Contains(err.Error()+warned, part) {
				t.Errorf("%s: repeats what is there: %v %s", c.name, err, warned)
			}
		}
	}
	// A file without secrets says what is wrong with it, as before.
	if _, _, err := loadConfigText(t, "config", "stack = nonsense\n"); err == nil || !strings.Contains(err.Error(), "nonsense") {
		t.Errorf("%v", err)
	}
}

// TestApplySecrets_Read: everything that is missing is named at once, no
// variable is, and white space is no value.
func TestApplySecrets_Read(t *testing.T) {
	t.Setenv("UBX_T_SET", "made-up")
	t.Setenv("UBX_T_EMPTY", "")
	t.Setenv("UBX_T_BLANK", " \n")
	cfg := &Config{Secrets: map[string]SecretSource{"set": {"UBX_T_SET"}, "empty": {"UBX_T_EMPTY"}, "blank": {"UBX_T_BLANK"}, "unset": {"UBX_T_UNSET"}}}
	err := newStackSecrets(cfg, envSecrets{}).read(t.Context(), []string{"set", "empty", "blank", "unset", "other"})
	if err == nil {
		t.Fatal("no error")
	}
	saysAll(t, "missing", err.Error(), []string{"the secret other, which the stack's .ubx/config does not declare", "the secrets empty, blank, unset, whose environment variable is not set, or is empty"})
	if strings.Contains(err.Error(), "UBX_T") || strings.Contains(err.Error(), "made-up") {
		t.Error(err)
	}
	if err := newStackSecrets(cfg, envSecrets{}).read(t.Context(), []string{"set"}); err != nil {
		t.Error(err)
	}
	if got, err := secretsWithoutValue(t.Context(), cfg, envSecrets{}, []string{"blank", "empty", "set", "unset"}); err != nil || !reflect.DeepEqual(got, []string{"blank", "empty", "unset"}) {
		t.Errorf("%v", got)
	}
}
