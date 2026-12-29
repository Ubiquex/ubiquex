package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-389. The commands take what a stack is from its ledger.

// recordedStack is a directory with nothing in it, and a fake provider of
// either kind in mirrors: ubx's own, vault, and Terraform's acme/widgets. Each
// has the versions 1.4.0 and 1.5.0.
type recordedStack struct {
	root   string
	ledger func() *core.Ledger
	stack  []string // the flag, where a command can't find the stack without

	startedLog, configuredLog string

	// gate is a file. A provider that is started while it is there waits.
	gate string

	// published is what plan is told if it asks which versions there are.
	published *published
}

func newRecordedStack(t *testing.T) *recordedStack {
	t.Helper()
	noCloudCredentials(t)
	t.Setenv("HOME", t.TempDir())
	logs := t.TempDir()
	s := &recordedStack{root: t.TempDir(), startedLog: filepath.Join(logs, "started"), configuredLog: filepath.Join(logs, "configured"), gate: filepath.Join(logs, "gate")}
	s.ledger = func() *core.Ledger { return core.Open(s.root) }
	withConfigSearchDir(t, s.root)

	schemas, programs, providers := t.TempDir(), t.TempDir(), t.TempDir()
	platform := runtime.GOOS + "_" + runtime.GOARCH
	put := func(content string, path ...string) {
		at := filepath.Join(path...)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program := func(says, mode string) string {
		return "#!/bin/sh\necho " + says + " >> '" + s.startedLog + "'\nwhile [ -e '" + s.gate + "' ]; do sleep 0.02; done\nFAKEPROVIDER_MODE=" + mode + " exec '" + fakeProviderBinary + "' \"$@\"\n"
	}
	for _, version := range []string{"1.4.0", "1.5.0"} {
		put(`{"provider":"vault","version":"`+version+`","schema_format":3,"generated_by_binary_version":"1.3.0"}`, schemas, "ubiquex", "vault", version, "manifest.json")
		put(program("widgets/"+version, "ok-v6"), providers, "acme", "widgets", version, platform, "provider")
	}
	put(program("${UBX_SNAPSHOT_PATH#"+schemas+"/ubiquex/}", "vault-v6"), programs, "1.3.0", platform, "ubx-provider-dynamic")
	t.Setenv("UBX_SCHEMA_MIRROR", schemas)
	t.Setenv("UBX_DYNAMIC_PROVIDER_MIRROR", programs)
	t.Setenv("UBX_PROVIDER_DYNAMIC_EXACT", "1")
	t.Setenv("UBX_PROVIDER_DYNAMIC_REPO", "")
	t.Setenv("UBX_PROVIDER_MIRROR", providers)
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	t.Setenv("FAKEPROVIDER_CONFIGURED", s.configuredLog)
	s.published = newPublished(t)
	return s
}

func (s *recordedStack) settings(widgets, vault string, config core.ProviderSettings) core.StackSettings {
	return core.StackSettings{
		Providers: []core.SettingsProvider{
			{Kind: core.ProviderTerraform, Source: "acme/widgets", Version: widgets, Config: config},
			{Kind: core.ProviderUbx, Name: "vault", Source: "ubiquex/vault", Version: vault},
		},
		Secrets: []string{"db_password", "vendor.token"},
	}
}

// approve has a person approve the settings of payments with `ubx accept`.
func (s *recordedStack) approve(t *testing.T, settings core.StackSettings) string {
	t.Helper()
	out, err := runUbx(t, nil, "accept", s.proposed(t, settings), "--ledger-dir", s.root)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return out
}

func (s *recordedStack) proposed(t *testing.T, settings core.StackSettings) string {
	t.Helper()
	p, err := s.ledger().ProposeSettings("payments", settings, "say what the stack is")
	if err != nil {
		t.Fatal(err)
	}
	return jsonFile(t, p)
}

func jsonFile(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "doc.json")
	writeFile(t, path, string(raw))
	return path
}

func widgetAs(op, name, env string) obj {
	return obj{"type": "fake_widget", "name": name, "op": op, "config": obj{"name": "widget-" + name, "tags": obj{"env": env}}}
}

func intentOf(t *testing.T, stack string, resources ...any) string {
	t.Helper()
	return jsonFile(t, obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": stack, "intent": obj{"summary": "a change"}, "resources": resources})
}

// run is a command on the stack.
func (s *recordedStack) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if slices.Contains([]string{"scan", "ship", "stats", "verify", "render"}, args[0]) {
		args = append(args, s.stack...)
	}
	return runUbx(t, nil, append(args, "--ledger-dir", s.root)...)
}

func (s *recordedStack) ok(t *testing.T, args ...string) string {
	t.Helper()
	out, err := s.run(t, args...)
	if err != nil {
		t.Fatalf("ubx %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// planned is the hash of a plan for resources.
func (s *recordedStack) planned(t *testing.T, resources ...any) string {
	t.Helper()
	out := s.ok(t, "plan", intentOf(t, "payments", resources...), "--full-hashes")
	_, after, found := strings.Cut(out, "ubx-proposal: ")
	if !found {
		t.Fatal(out)
	}
	return strings.Fields(after)[0]
}

func (s *recordedStack) applied(t *testing.T, resources ...any) string {
	t.Helper()
	hash := s.planned(t, resources...)
	s.ok(t, "ship", hash, "--yes")
	return hash
}

// started is which providers were started since it was last asked.
func (s *recordedStack) started(t *testing.T) string {
	t.Helper()
	lines := strings.Fields(readAndRemove(t, s.startedLog))
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), " ")
}

// configured is what the widgets provider was configured with since then.
func (s *recordedStack) configured(t *testing.T) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(readAndRemove(t, s.configuredLog)), "\n")
	slices.Sort(lines)
	return slices.Compact(lines)
}

func readAndRemove(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	return string(raw)
}

// inARemoteStore has s's ledger in a store, and a config file that says where
// that is and nothing else.
func (s *recordedStack) inARemoteStore(t *testing.T) {
	t.Helper()
	name, bucket := remoteStoreFixture(t)
	writeConfig(t, s.root, "[ledger]\nstore = \""+name+"\"\n")
	s.stack = []string{"--stack", "payments"}
	s.ledger = func() *core.Ledger { return core.OpenStoreForStack(ledgerstore.New(bucket), name, nil) }
}

// TestCommands_TakeTheSettingsFromTheLedger: from an empty directory to an
// applied change without a config file, with a provider of either kind.
func TestCommands_TakeTheSettingsFromTheLedger(t *testing.T) {
	for where, remote := range map[string]bool{"here": false, "in a remote store": true} {
		t.Run(where, func(t *testing.T) {
			s := newRecordedStack(t)
			if remote {
				s.inARemoteStore(t)
			}
			saysAll(t, "accept", s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1", "retries": 3})), []string{settingsUsed})
			if got := s.started(t); got != "" {
				t.Errorf("accept started %s", got)
			}

			created := s.planned(t, vaultAs("b", "create", obj{"note": "one"}), widgetAs("create", "a", "prod"))
			if got := s.started(t); got != "vault/1.4.0 widgets/1.4.0" {
				t.Errorf("plan started %s", got)
			}
			if got := s.configured(t); got[0] != "" {
				t.Errorf("plan configured a provider with %s", got)
			}
			s.ok(t, "ship", created, "--yes")
			is := func(what string) {
				t.Helper()
				if got := s.configured(t); !slices.Equal(got, []string{`{"region":"eu-west-1","retries":3}`}) {
					t.Errorf("%s configured the provider with %s", what, got)
				}
				if got := s.started(t); got != "vault/1.4.0 widgets/1.4.0" {
					t.Errorf("%s started %s", what, got)
				}
			}
			is("ship")
			if inAPIAs(t, "b")["note"] != "one" {
				t.Errorf("the provider has %v", inAPIAs(t, "b"))
			}
			s.ok(t, "scan")
			is("scan")
			s.ok(t, "scan", "--type", "fake_vault", "--name", "b")

			// Approved first, and applied by its id.
			modified := s.planned(t, vaultAs("b", "modify", obj{"note": "two"}))
			s.ok(t, "accept", modified)
			s.ok(t, "ship", modified)
			saysAll(t, "scan", s.ok(t, "scan", "--json"), []string{`"stack": "payments"`, `"clean": 2`})
			saysAll(t, "verify", s.ok(t, "verify"), []string{"chain: intact"})
			saysAll(t, "stats", s.ok(t, "stats"), []string{"settings: 1", "change: 2"})

			setInAPI(t, "note", "by hand")
			if out, err := s.run(t, "scan"); exitCode(err) != 1 || !strings.Contains(out, "by hand") {
				t.Errorf("%v\n%s", err, out)
			}
			setInAPI(t, "note", "two")

			// Another version, and nothing else is changed.
			waits := s.planned(t, vaultAs("b", "modify", obj{"note": "three"}))
			approved := s.planned(t, widgetAs("modify", "a", "test"))
			s.ok(t, "accept", approved)
			s.started(t)
			s.approve(t, s.settings("1.5.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1"}))
			for what, args := range map[string][]string{
				"accept of a plan":          {"accept", planFilePath(s.root, waits)},
				"ship of a plan":            {"ship", waits, "--yes"},
				"ship of what was approved": {"ship", approved},
			} {
				out, err := s.run(t, args...)
				if err == nil {
					t.Errorf("%s went through:\n%s", what, out)
				}
				if args[1] == approved {
					saysAll(t, what, out+errText(err), []string{core.ErrOtherProviderVersion.Error(), "nothing was applied", "1.5.0 now", "1.4.0 then"})
				}
			}
			if got := s.started(t); got != "" {
				t.Errorf("a refused command started %s", got)
			}
			s.applied(t, widgetAs("modify", "a", "test"))
			if got := s.started(t); got != "vault/1.4.0 widgets/1.5.0" {
				t.Errorf("with the new version, %s was started", got)
			}
			s.ok(t, "verify")
		})
	}
}

// everyCommand is what goes by the settings of a stack, on one that has b, with
// b's proposal and a plan.
func (s *recordedStack) everyCommand(t *testing.T) map[string][]string {
	t.Helper()
	hash := s.planned(t, vaultAs("b", "modify", obj{"note": "two"}))
	intent := intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "two"}))
	tfstate := filepath.Join(t.TempDir(), "payments.tfstate")
	writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[]}`)
	s.started(t)
	s.configured(t)
	return map[string][]string{
		"accept":          {"accept", planFilePath(s.root, hash)},
		"plan":            {"plan", intent},
		"providers check": {"providers", "check"},
		"render":          {"render", "--sync-overrides"},
		"resolve":         {"resolve", intent},
		"scan":            {"scan"},
		"scan --all":      {"scan", "--all", "--tfstate", tfstate},
		"scan of one":     {"scan", "--type", "fake_vault", "--name", "b", "--propose", "adopt"},
		"ship":            {"ship", hash, "--yes"},
		"stats":           {"stats"},
		"verify":          {"verify"},
	}
}

func recordedStackWithB(t *testing.T) *recordedStack {
	t.Helper()
	s := newRecordedStack(t)
	settings := s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1", "login": map[string]any{"user": "deploy", "entry": map[string]any{"$secret": map[string]any{"name": "vendor.token"}}}})
	settings.KnownDependents = []string{"../dns", "../web"}
	settings.K8sAudit = &core.K8sAudit{Cluster: "prod", Region: "eu-west-1"}
	s.approve(t, settings)
	t.Setenv("UBX_SECRET_VENDOR_TOKEN", vendorToken)
	s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	return s
}

const vendorToken = "made-up-vendor-token-9f31"

// TestCommands_AConfigThatSaysSomethingElse is refused by every command, with
// a text that names it, before a provider is started. One that says the same,
// or less, is not in the way.
func TestCommands_AConfigThatSaysSomethingElse(t *testing.T) {
	s := recordedStackWithB(t)
	const same = `
stack = "payments"
known_dependents = ["../web", "../dns"]
[k8s_audit]
cluster = "prod"
region = "eu-west-1"
[providers.vault]
source = "github.com/ubiquex/vault"
version = "1.4.0"
[thirdparty_providers]
"acme/widgets" = "1.4.0"
[provider_configs."acme/widgets"]
region = "eu-west-1"
[provider_configs."acme/widgets".login]
user = "deploy"
`
	for what, content := range map[string]string{
		"all of it":          same,
		"only the store":     "[ledger]\nstore = \"git\"\n",
		"what is no setting": "[intent]\nshow_defaults = false\n[ledger.external]\ndns = \"s3://made-up/dns\"\n",
		"one provider":       "[provider]\nsource = \"acme/widgets\"\nversion = \"1.4.0\"\n[provider_config]\nregion = \"eu-west-1\"\n",
		"nothing":            "stack = \"\"\n[thirdparty_providers]\n",
	} {
		writeConfig(t, s.root, content)
		if out, err := s.run(t, "plan", intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "two"}))); err != nil {
			t.Errorf("%s: %v\n%s", what, err, out)
		}
	}
	if err := os.Remove(filepath.Join(s.root, ".ubx", "config")); err != nil {
		t.Fatal(err)
	}
	commands := s.everyCommand(t)
	file := filepath.Join(s.root, ".ubx", "config")
	refused := func(what string, args, wants []string) {
		t.Helper()
		out, err := s.run(t, args...)
		if exitCode(err) != 2 {
			t.Errorf("%s ended with %d\n%s", what, exitCode(err), out)
		}
		says := out + errText(err)
		for _, want := range append(wants, file, "The ledger is right", "Remove from the file") {
			if !strings.Contains(says, want) {
				t.Errorf("%s does not say %q: %s", what, want, says)
			}
		}
		if strings.Contains(says, "made-up") {
			t.Errorf("%s repeats a value: %s", what, says)
		}
		if got := s.started(t); got != "" {
			t.Errorf("%s started %s", what, got)
		}
	}
	for what, c := range map[string]struct {
		config string
		wants  []string
	}{
		"the stack":                      {`stack = "billing"`, []string{`stack (the settings have "payments")`}},
		"a program":                      {"[provider]\npath = \"/made-up/provider\"", []string{"provider.path (it names a program on this computer"}},
		"the one provider":               {"[provider]\nsource = \"acme/other\"\nversion = \"1.4.0\"", []string{"provider.source (the settings have no such provider)"}},
		"its version":                    {"[provider]\nsource = \"acme/widgets\"\nversion = \"1.5.0\"", []string{`provider.version (the settings have "1.4.0")`}},
		"a version of nothing":           {"[provider]\nversion = \"1.4.0\"", []string{"provider.version"}},
		"its settings":                   {"[provider]\nsource = \"acme/widgets\"\n[provider_config]\nregion = \"made-up\"", []string{"provider_config.region (the settings have another value)"}},
		"settings of no provider":        {"[provider_config]\nregion = \"made-up\"", []string{"provider_config (no provider is named for it)"}},
		"a provider of ubx's own":        {"[providers.dns]\nsource = \"ubiquex/dns\"\nversion = \"1.4.0\"", []string{"providers.dns (the settings have no such provider)"}},
		"where its schema is from":       {"[providers.vault]\nsource = \"acme/vault\"\nversion = \"1.4.0\"", []string{`providers.vault.source (the settings have "ubiquex/vault")`}},
		"ubx's own, by another name":     {"[providers.\"acme/widgets\"]\nsource = \"acme/widgets\"\nversion = \"1.4.0\"", []string{`providers."acme/widgets" (the settings have no such provider)`}},
		"which schema":                   {"[providers.vault]\nsource = \"ubiquex/vault\"\nversion = \"1.5.0\"", []string{`providers.vault.version (the settings have "1.4.0")`}},
		"another way to give a schema":   {"[providers.vault]\nschema_url = \"https://made-up.example\"", []string{"providers.vault.schema_url ("}},
		"a Terraform provider":           {"[thirdparty_providers]\n\"acme/other\" = \"1.4.0\"", []string{`thirdparty_providers."acme/other" (the settings have no such provider)`}},
		"ubx's own among them":           {"[thirdparty_providers]\nvault = \"1.4.0\"", []string{`thirdparty_providers.vault (the settings have no such provider)`}},
		"the version of one":             {"[thirdparty_providers]\n\"acme/widgets\" = \"1.5.0\"", []string{`thirdparty_providers."acme/widgets" (the settings have "1.4.0")`}},
		"a setting of one":               {"[provider_configs.\"acme/widgets\"]\nregion = \"made-up\"", []string{`provider_configs."acme/widgets".region (the settings have another value)`}},
		"one more setting":               {"[provider_configs.\"acme/widgets\"]\naccount = \"made-up\"", []string{`provider_configs."acme/widgets".account (the settings have none)`}},
		"a setting in a table":           {"[provider_configs.\"acme/widgets\".login]\nentry = \"made-up\"", []string{`provider_configs."acme/widgets".login.entry (the settings have another value)`}},
		"settings of one that isn't":     {"[provider_configs.\"acme/other\"]\nregion = \"made-up\"", []string{`provider_configs."acme/other" (the settings have no such provider)`}},
		"the dependents":                 {`known_dependents = ["../dns"]`, []string{"known_dependents ("}},
		"the cluster":                    {"[k8s_audit]\ncluster = \"test\"", []string{`k8s_audit.cluster (the settings have "prod")`}},
		"its log":                        {"[k8s_audit]\nlog_group = \"made-up\"", []string{"k8s_audit.log_group (the settings have none)"}},
		"its region":                     {"[k8s_audit]\nregion = \"us-east-1\"", []string{`k8s_audit.region (the settings have "eu-west-1")`}},
		"a secret":                       {"[secrets]\nother = { env = \"OTHER\" }", []string{"secrets.other (the settings have no secret with this name)"}},
		"where a secret is":              {"[secrets]\ndb_password = { env = \"MADE_UP\" }", []string{"secrets.db_password (its value comes from the environment variable UBX_SECRET_DB_PASSWORD"}},
		"a secret where it is anyway":    {"[secrets]\ndb_password = { env = \"UBX_SECRET_DB_PASSWORD\" }", []string{"secrets.db_password ("}},
		"two things, and both are named": {"stack = \"billing\"\n[k8s_audit]\ncluster = \"test\"", []string{"stack (", "k8s_audit.cluster ("}},
	} {
		writeConfig(t, s.root, c.config+"\n")
		refused(what, commands["plan"], c.wants)
	}
	writeConfig(t, s.root, "[thirdparty_providers]\n\"acme/widgets\" = \"1.5.0\"\n")
	before := snapshot(t, s.root)
	for name, args := range commands {
		refused(name, args, []string{`thirdparty_providers."acme/widgets" (`})
	}
	if got := changed(before, snapshot(t, s.root)); len(got) > 0 {
		t.Errorf("a refused command left %v", got)
	}

	// An empty entry is one too, and no file is known for it.
	writeConfig(t, s.root, "[provider_configs.\"acme/other\"]\n")
	_, err := s.run(t, commands["plan"]...)
	saysAll(t, "an empty entry", errText(err), []string{`the config file differs in provider_configs."acme/other" (`})
	writeConfig(t, s.root, "[thirdparty_providers]\n\"acme/widgets\" = \"1.5.0\"\n")

	// Each file is named with what it has.
	child := filepath.Join(s.root, "child")
	writeConfig(t, child, "stack = \"billing\"\n")
	withConfigSearchDir(t, child)
	refused("two files", commands["plan"], []string{filepath.Join(child, ".ubx", "config") + " differs in stack (", file + ` differs in thirdparty_providers`})
}

// TestCommands_WhoseStackIsNotNamed: a remote store can't be opened without a
// name, and a state file has one too.
func TestCommands_WhoseStackIsNotNamed(t *testing.T) {
	s := newRecordedStack(t)
	s.inARemoteStore(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	_, err := runUbx(t, nil, "providers", "check")
	if exitCode(err) != 2 || !strings.Contains(errText(err), "without the name of the stack: pass --stack") {
		t.Errorf("%v", err)
	}
	tfstate := filepath.Join(t.TempDir(), "payments.tfstate")
	writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[{"mode":"managed","type":"fake_vault","name":"b","provider":"provider[\"registry.terraform.io/ubiquex/vault\"]","instances":[{"schema_version":0,"attributes":{"id":"vault-vault-b"}}]}]}`)
	if out, err := runUbx(t, nil, "scan", "--all", "--tfstate", tfstate, "--out-dir", t.TempDir()); exitCode(err) == 2 || s.started(t) != "vault/1.4.0 widgets/1.4.0" {
		t.Errorf("%v\n%s", err, out)
	}
}

// approvesOnOutput approves settings the first time that a command prints says.
type approvesOnOutput struct {
	bytes.Buffer
	says    string
	approve func()
}

func (a *approvesOnOutput) Write(p []byte) (int, error) {
	n, err := a.Buffer.Write(p)
	if approve := a.approve; approve != nil && strings.Contains(a.String(), a.says) {
		a.approve = nil
		approve()
	}
	return n, err
}

// TestShip_ReadsTheSettingsOnceNobodyCanChangeThem: somebody approves another
// version after the change was accepted, and before ship has the stack to itself.
func TestShip_ReadsTheSettingsOnceNobodyCanChangeThem(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	hash := s.planned(t, widgetAs("create", "a", "prod"))
	s.started(t)
	out := &approvesOnOutput{says: "via local plan", approve: func() { s.approve(t, s.settings("1.5.0", "1.4.0", nil)) }}
	root := NewRootCmd()
	root.SetOut(out)
	root.SetErr(out)
	root.SetArgs([]string{"ship", hash, "--yes", "--ledger-dir", s.root})
	err := root.Execute()
	if !errors.Is(err, core.ErrOtherProviderVersion) || out.approve != nil || s.started(t) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestCommands_AfterSettingsAreApproved: whoever approves settings hears which
// file is in the way, since that made no difference before.
func TestCommands_AfterSettingsAreApproved(t *testing.T) {
	s := newRecordedStack(t)
	writeConfig(t, s.root, "stack = \"payments\"\n[thirdparty_providers]\n\"acme/widgets\" = \"1.5.0\"\n")
	out := s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	saysAll(t, "accept", out, []string{settingsUsed, "A config file says something else, and nothing that needs the settings runs until that is gone",
		filepath.Join(s.root, ".ubx", "config") + ` differs in thirdparty_providers."acme/widgets" (the settings have "1.4.0")`})
}

// TestCommands_NothingElseNamesAProvider: the flags that do are refused on a
// ledger with settings, and so is another name for the stack.
func TestCommands_NothingElseNamesAProvider(t *testing.T) {
	s := recordedStackWithB(t)
	commands := s.everyCommand(t)
	refused := func(what string, args []string, wants ...string) {
		t.Helper()
		out, err := runUbx(t, nil, append(slices.Clone(args), "--ledger-dir", s.root)...)
		if exitCode(err) != 2 {
			t.Errorf("%s ended with %d\n%s", what, exitCode(err), out)
		}
		saysAll(t, what, errText(err), wants)
		if got := s.started(t); got != "" {
			t.Errorf("%s started %s", what, got)
		}
	}
	for name, args := range commands {
		cmd, _, err := NewRootCmd().Find(args)
		if err != nil {
			t.Fatal(err)
		}
		for _, flag := range providerFlags {
			if cmd.Flags().Lookup(flag) != nil {
				refused(name+" --"+flag, append(slices.Clone(args), "--"+flag, "{}"), "--"+flag+" can't be used here", `the stack "payments"`, "UBX_PROVIDER_MIRROR")
			}
		}
		if cmd.Flags().Lookup("stack") != nil {
			refused(name+" --stack", append(slices.Clone(args), "--stack", "billing"), `the ledger of the stack "payments"`, `The stack given is "billing"`)
		}
	}
	for _, name := range []string{"plan", "resolve"} {
		refused(name+" for another stack", []string{name, intentOf(t, "billing", vaultAs("b", "modify", obj{"note": "two"}))}, `the ledger of the stack "payments"`, `The stack given is "billing"`)
	}
	refused("providers check --write", append(commands["providers check"], "--write"), "Propose settings with the new version")
}

// TestCommands_ASecretInTheSettingsOfAProvider: the provider gets its value,
// and nobody else does. Without one, no provider is started.
func TestCommands_ASecretInTheSettingsOfAProvider(t *testing.T) {
	const password = "made-up-db-password-41c7"
	secret := func(name string) map[string]any { return map[string]any{"$secret": map[string]any{"name": name}} }
	s := newRecordedStack(t)
	// account is a secret too, and the provider's schema doesn't know that.
	s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1", "retries": json.Number("12345678901234567"),
		"token": secret("vendor.token"), "account": secret("vendor.token"), "login": map[string]any{"user": "deploy", "entry": secret("db_password")}}))
	t.Setenv("UBX_SECRET_VENDOR_TOKEN", vendorToken)
	t.Setenv("UBX_SECRET_DB_PASSWORD", password)

	var all strings.Builder
	run := func(args ...string) (string, error) {
		t.Helper()
		out, err := s.run(t, args...)
		all.WriteString(out + errText(err) + "\n")
		return out, err
	}
	must := func(args ...string) {
		t.Helper()
		if out, err := run(args...); err != nil {
			t.Fatalf("ubx %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	first := s.planned(t, widgetAs("create", "a", "prod"), vaultAs("b", "create", obj{"password": secret("db_password")}))
	if got := s.configured(t); got[0] != "" {
		t.Errorf("plan configured the provider: %s", got)
	}
	must("ship", first, "--yes")
	want := []string{`{"account":"` + vendorToken + `","login":{"entry":"` + password + `","user":"deploy"},"region":"eu-west-1","retries":12345678901234567,"token":"` + vendorToken + `"}`}
	reached := func(what string) {
		t.Helper()
		if got := s.configured(t); !sameJSONLines(t, got, want) {
			t.Errorf("%s: the provider was sent %s", what, got)
		}
	}
	reached("ship")
	must("scan")
	reached("scan")
	must("scan", "--type", "fake_widget", "--name", "a", "--json")
	reached("scan of one")
	if _, err := run("render", "--sync-overrides"); err != nil {
		t.Error(err)
	}
	reached("render")
	second := s.planned(t, widgetAs("modify", "a", "test"))
	must("accept", second)

	// What the provider says about them is cleaned too.
	t.Setenv("FAKEPROVIDER_CONFIGURE_REFUSES", "1")
	if out, err := run("ship", second); err == nil || !strings.Contains(out+errText(err), "nobody can log in with this") {
		t.Errorf("%v\n%s", err, out)
	}
	reached("a ship that failed")
	if out, err := run("scan"); err == nil {
		t.Errorf("a scan went through:\n%s", out)
	}
	s.configured(t)
	t.Setenv("FAKEPROVIDER_CONFIGURE_REFUSES", "")
	must("ship", second)
	must("verify")

	third := s.planned(t, vaultAs("b", "modify", obj{"note": "two"}))
	commands := s.everyCommand(t)
	for _, none := range []string{"", "  "} {
		t.Setenv("UBX_SECRET_VENDOR_TOKEN", none)
		before := snapshot(t, s.root)
		for name, args := range map[string][]string{
			"ship": {"ship", third, "--yes"}, "scan": commands["scan"], "scan of one": commands["scan of one"], "scan --all": commands["scan --all"], "render": commands["render"],
		} {
			out, err := run(args...)
			if exitCode(err) != 2 {
				t.Errorf("%s ended with %d\n%s", name, exitCode(err), out)
			}
			saysAll(t, name, errText(err), []string{"the settings of the provider acme/widgets need the secret vendor.token", "UBX_SECRET_VENDOR_TOKEN is not set, or is empty"})
			if got := s.started(t); got != "" {
				t.Errorf("%s started %s", name, got)
			}
		}
		if got := changed(before, snapshot(t, s.root)); len(got) > 0 {
			t.Errorf("a refused command left %v", got)
		}
	}
	// Approved before, and refused all the same.
	must("accept", third)
	if _, err := run("ship", third); exitCode(err) != 2 || !strings.Contains(errText(err), "UBX_SECRET_VENDOR_TOKEN") || s.started(t) != "" {
		t.Errorf("%v", err)
	}
	// Nothing is configured for a plan, so it needs none.
	must("plan", intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "three"})))

	for _, value := range []string{vendorToken, password} {
		if strings.Contains(all.String(), value) {
			t.Errorf("a command printed %s:\n%s", value, all.String())
		}
		if err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			if err == nil && strings.Contains(string(raw), value) {
				t.Errorf("%s has %s", path, value)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func sameJSONLines(t *testing.T, got, want []string) bool {
	t.Helper()
	return slices.EqualFunc(got, want, func(a, b string) bool {
		var x, y any
		if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
			return false
		}
		return sameValue(x, y)
	})
}

// TestCommands_ASecretOfAChange that has no value is named with its variable,
// and one that the settings don't name says so.
func TestCommands_ASecretOfAChange(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	password := obj{"password": obj{"$secret": obj{"name": "db_password"}}}
	hash := s.planned(t, vaultAs("b", "create", password), vaultAs("e", "create", maps.Clone(password)))
	s.started(t)
	out, err := s.run(t, "ship", hash, "--yes")
	if exitCode(err) != 2 || s.started(t) != "" {
		t.Errorf("%v\n%s", err, out)
	}
	saysAll(t, "ship", errText(err), []string{"nothing was accepted or applied", "the secret db_password", "UBX_SECRET_DB_PASSWORD is not set, or is empty"})
	s.ok(t, "accept", hash)
	_, err = s.run(t, "ship", hash)
	saysAll(t, "ship of what was approved", errText(err), []string{"UBX_SECRET_DB_PASSWORD is not set, or is empty"})

	for what, config := range map[string]obj{
		"not named":   {"password": obj{"$secret": obj{"name": "other"}}},
		"written out": {"password": "made-up"},
	} {
		_, err := s.run(t, "plan", intentOf(t, "payments", vaultAs("c", "create", config)))
		saysAll(t, what, errText(err), []string{"The stack's settings name: db_password, vendor.token"})
		if strings.Contains(errText(err), "config") || strings.Contains(errText(err), "made-up") {
			t.Errorf("%s: %v", what, err)
		}
	}
	t.Setenv("UBX_SECRET_DB_PASSWORD", "made-up-value")
	s.ok(t, "ship", hash)

	// Another change of it may need the value again.
	t.Setenv("UBX_SECRET_DB_PASSWORD", "")
	saysAll(t, "plan", s.ok(t, "plan", intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "two", "password": obj{"$secret": obj{"name": "db_password"}}}))), []string{"there is no value here now for the secret db_password (UBX_SECRET_DB_PASSWORD)"})

	// Nor can one be taken from another resource.
	for what, resources := range map[string][]any{
		"recorded":        {vaultAs("c", "create", obj{"password": from("b.password")})},
		"in a batch":      {vaultAs("d", "create", obj{}), vaultAs("c", "create", obj{"note": from("d.api_key")})},
		"into a modified": {vaultAs("b", "modify", obj{"note": from("e.password")})},
	} {
		_, err := s.run(t, "plan", intentOf(t, "payments", resources...))
		saysAll(t, what, errText(err), []string{"from a secret that the stack's settings name: {\"$secret\": {\"name\": \"...\"}}"})
	}
	if got := inAPIAs(t, "b")["password"]; got != "made-up-value" {
		t.Errorf("the provider has %v", got)
	}
}

// TestCommands_AValueWrittenOutInTheSettings: only the provider's schema knows
// that this is a secret, so it is refused when the provider is first used.
func TestCommands_AValueWrittenOutInTheSettings(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	s.applied(t, widgetAs("create", "a", "prod"))
	s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"entry": "made-up-1", "login": map[string]any{"user": "deploy", "entry": "made-up-2"}}))
	s.started(t)
	s.configured(t)
	for name, args := range map[string][]string{
		"plan":        {"plan", intentOf(t, "payments", widgetAs("modify", "a", "test"))},
		"resolve":     {"resolve", intentOf(t, "payments", widgetAs("modify", "a", "test"))},
		"scan of one": {"scan", "--type", "fake_widget", "--name", "a"},
		"scan":        {"scan"},
	} {
		out, err := s.run(t, args...)
		if exitCode(err) != 2 {
			t.Errorf("%s ended with %d\n%s", name, exitCode(err), out)
		}
		says := out + errText(err)
		saysAll(t, name, says, []string{"acme/widgets", "entry, login.entry", "Replace the value at the provider, because the ledger keeps this one for good"})
		if strings.Contains(says, "made-up") {
			t.Errorf("%s repeats it: %s", name, says)
		}
		if got := s.configured(t); got[0] != "" {
			t.Errorf("%s configured the provider with %s", name, got)
		}
	}
}

// TestCommands_WhatIsNoSetting: show_defaults in a file changes nothing for a
// stack with settings, and a neighbour's address still comes from there.
func TestCommands_WhatIsNoSetting(t *testing.T) {
	s := newRecordedStack(t)
	writeConfig(t, s.root, "[intent]\nshow_defaults = false\n[ledger.external]\ndns = \"s3://made-up/dns\"\n")
	doc := func() string {
		return jsonFile(t, obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "resources": []any{vaultAs("b", "create", obj{})},
			"intent": obj{"summary": "a change", "defaults": []any{obj{"text": "nobody said how many"}}}})
	}
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	const shown = "nobody said how many"
	if out := s.ok(t, "plan", doc()); !strings.Contains(out, shown) {
		t.Errorf("the config hid it:\n%s", out)
	}
	if out := s.ok(t, "plan", doc(), "--hide-defaults"); strings.Contains(out, shown) {
		t.Errorf("the flag did not hide it:\n%s", out)
	}
	file, err := LoadConfigResolved(os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := goBy(NewRootCmd(), s.ledger(), "", file)
	if err != nil || cfg.Ledger.External["dns"] != "s3://made-up/dns" || cfg.Intent.ShowDefaults != nil {
		t.Errorf("%+v %v", cfg, err)
	}
}

// TestVerify_ABrokenLedgerIsAFinding also if its settings can't be read then.
func TestVerify_ABrokenLedgerIsAFinding(t *testing.T) {
	s := recordedStackWithB(t)
	writeConfig(t, s.root, "stack = \"billing\"\n")
	chain, err := s.ledger().Chain()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.root, "ledger", "proposals", chain[0].ID+".prop.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, strings.Replace(string(raw), "eu-west-1", "eu-west-2", 1))
	if out, err := s.run(t, "verify"); exitCode(err) != 1 || !strings.Contains(out, "BROKEN") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := s.run(t, "stats"); exitCode(err) != 2 {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestCommands_SettingsWithoutAProvider say so, instead of asking for a flag
// that is refused.
func TestCommands_SettingsWithoutAProvider(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, core.StackSettings{Secrets: []string{"db_password"}})
	for _, args := range [][]string{
		{"plan", intentOf(t, "payments", widgetAs("create", "a", "prod"))},
		{"scan", "--type", "fake_widget", "--name", "a", "--lookup", `{"id":"x"}`},
		{"providers", "check"},
	} {
		_, err := s.run(t, args...)
		if exitCode(err) != 2 || !strings.Contains(errText(err), "the stack's settings have no") {
			t.Errorf("ubx %s: %v", args[0], err)
		}
	}
	s.ok(t, "scan")
}

// TestProvidersCheck_TakesThemFromTheLedger, without a config.
func TestProvidersCheck_TakesThemFromTheLedger(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	registry := providersVersionsMux(t, "acme", "widgets", []string{"1.4.0", "1.5.0"})
	defer registry.Close()
	t.Setenv("UBX_REGISTRY_VERSIONS_API_BASE", registry.URL+"/v1/providers")
	out, err := s.run(t, "providers", "check")
	if exitCode(err) != 1 || !strings.Contains(out, "acme/widgets: 1.4.0 -> 1.5.0 available") {
		t.Errorf("%v\n%s", err, out)
	}
	s.approve(t, s.settings("1.5.0", "1.4.0", nil))
	if out := s.ok(t, "providers", "check"); !strings.Contains(out, "acme/widgets: 1.5.0 is current") {
		t.Error(out)
	}
}

// TestPromote_TakesTheSettingsOfTheTarget and nothing from the source's.
func TestPromote_TakesTheSettingsOfTheTarget(t *testing.T) {
	requireDeno(t)
	s := newRecordedStack(t)
	source := t.TempDir()
	id := appendAcceptedProposal(t, source, "payments", []core.IntentSource{{Kind: "document", Ref: sdkResolveTSEntryPath, ContentHash: sdkResolveTSContentHash}}).ID
	s.approve(t, s.settings("1.5.0", "1.4.0", nil))
	promote := []string{"promote", id, "--ledger-dir", source, "--to", s.root, "--timeout", "60s"}

	out := ubx(t, promote...)
	if got := s.started(t); got != "vault/1.4.0 widgets/1.5.0" {
		t.Errorf("%s was started", got)
	}
	p, err := readPlanFile(s.root, mustExtractPlanHash(t, s.root, out))
	if err != nil {
		t.Fatal(err)
	}
	if ref := providerIn(t, p.Delta.Creates[0]); ref == nil || ref.Source != "acme/widgets" || ref.Version != "1.5.0" {
		t.Errorf("planned with %+v", ref)
	}
	for want, args := range map[string][]string{
		"--provider can't be used here": append(slices.Clone(promote), "--provider", fakeProviderBinary),
		`The stack given is "billing"`:  append(slices.Clone(promote), "--to-stack", "billing"),
	} {
		if out, err := runUbx(t, nil, args...); exitCode(err) != 2 || !strings.Contains(errText(err), want) || s.started(t) != "" {
			t.Errorf("%v\n%s", err, out)
		}
	}
	writeConfig(t, s.root, "[thirdparty_providers]\n\"acme/widgets\" = \"1.4.0\"\n")
	withConfigSearchDir(t, source)
	if out, err := runUbx(t, nil, promote...); exitCode(err) != 2 || !strings.Contains(errText(err), "The ledger is right") || s.started(t) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestGoBy_HasAllOfTheSettings, and from the file only where ledgers are.
func TestGoBy_HasAllOfTheSettings(t *testing.T) {
	s := recordedStackWithB(t)
	writeConfig(t, s.root, "[ledger]\nstore = \"git\"\n[ledger.external]\ndns = \"../dns\"\n[intent]\nshow_defaults = false\n[sdk]\n")
	file, err := LoadConfigResolved(os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := goBy(NewRootCmd(), s.ledger(), "", file)
	if err != nil {
		t.Fatal(err)
	}
	from, err := s.ledger().SettingsOfLedger()
	if err != nil || from == nil {
		t.Fatal(from, err)
	}
	want := &Config{
		recorded: true, settingsFrom: settingsID(from), Stack: "payments", KnownDependents: []string{"../dns", "../web"},
		Ledger:              file.Config.Ledger,
		Providers:           map[string]map[string]any{"vault": {"source": "ubiquex/vault", "version": "1.4.0"}},
		ThirdpartyProviders: map[string]string{"acme/widgets": "1.4.0"},
		ProviderConfigs:     map[string]map[string]any{"acme/widgets": {"region": "eu-west-1", "login": map[string]any{"user": "deploy", "entry": map[string]any{"$secret": map[string]any{"name": "vendor.token"}}}}},
		Secrets:             map[string]SecretSource{"db_password": {Env: "UBX_SECRET_DB_PASSWORD"}, "vendor.token": {Env: "UBX_SECRET_VENDOR_TOKEN"}},
		K8sAudit:            K8sAuditConfig{Cluster: "prod", Region: "eu-west-1"},
	}
	if !reflect.DeepEqual(got, want) || got.Ledger.External["dns"] != "../dns" {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	other, err := goBy(NewRootCmd(), core.Open(t.TempDir()), "", file)
	if err != nil || other != file.Config {
		t.Errorf("without settings the config counts as it is: %+v, %v", other, err)
	}
}

// TestProviderPool_WhatTheSettingsDoNotHave is said of them, not of a config.
func TestProviderPool_WhatTheSettingsDoNotHave(t *testing.T) {
	pool, err := newProviderPool(nil, newStackSecrets(&Config{recorded: true}, envSecrets{}), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.Get(context.Background(), "acme/widgets", "1.4.0"); err == nil || err.Error() != `provider "acme/widgets" is not in the stack's settings` {
		t.Errorf("%v", err)
	}
}

// TestCommands_SettingsApprovedWhilePlanning: a plan that was made with the
// settings from before, on a ledger that has the new ones, could be approved. So
// none is made.
func TestCommands_SettingsApprovedWhilePlanning(t *testing.T) {
	for _, command := range []string{"plan", "resolve", "promote"} {
		t.Run(command, func(t *testing.T) {
			s := newRecordedStack(t)
			s.approve(t, s.settings("1.4.0", "1.4.0", nil))
			args := []string{command, intentOf(t, "payments", widgetAs("create", "a", "prod")), "--ledger-dir", s.root}
			if command == "promote" {
				requireDeno(t)
				program, err := filepath.Abs(filepath.Join("testdata", "sdk_resolve", "secret_widget.ts"))
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(program)
				if err != nil {
					t.Fatal(err)
				}
				from := t.TempDir()
				id := appendAcceptedProposal(t, from, "payments", []core.IntentSource{{Kind: "document", Ref: program, ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}}).ID
				args = []string{command, id, "--ledger-dir", from, "--to", s.root}
			}
			newer := s.proposed(t, s.settings("1.5.0", "1.4.0", nil))
			before := snapshot(t, s.root)

			writeFile(t, s.gate, "")
			type answer struct {
				out string
				err error
			}
			done := make(chan answer, 1)
			go func() {
				out, err := runUbx(t, nil, args...)
				done <- answer{out, err}
			}()
			s.waitUntilStarted(t)
			if out, err := runUbx(t, nil, "accept", newer, "--ledger-dir", s.root); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if err := os.Remove(s.gate); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err == nil || exitCode(got.err) != 2 || !strings.Contains(got.err.Error(), errSettingsChanged.Error()) {
				t.Errorf("%v\n%s", got.err, got.out)
			}
			for _, path := range changed(before, snapshot(t, s.root)) {
				if strings.Contains(path, "plans") {
					t.Errorf("it left %s", path)
				}
			}
			if command == "promote" {
				return
			}
			if out, err := runUbx(t, nil, args...); err != nil {
				t.Errorf("planned again: %v\n%s", err, out)
			}
		})
	}
}
