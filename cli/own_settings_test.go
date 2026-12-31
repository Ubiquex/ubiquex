package cli

import (
	"encoding/json"
	"html"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-402. One of ubx's own providers takes settings, and gets only what it
// declares.

// ownVault is an empty stack, and the fake vault provider as one of ubx's own,
// downloaded as a real one is. It is told what to do in its snapshot, because it
// gets few variables.
type ownVault struct {
	*changeHarness
	schemas    string // the mirror
	configured string // what it is set up with
	started    string // the variables that it is started with
}

const (
	regionSays  = "The region that it works in."
	accountSays = "The account that everything has to be in."
	ownToken    = "made-up-own-token-52b8"
)

var vaultSettings = []obj{
	{"name": "region", "type": "string", "required": true, "description": regionSays},
	{"name": "account_id", "type": "string", "description": accountSays},
	{"name": "retries", "type": "number", "description": "How often it tries again."},
	{"name": "labels", "type": []any{"map", "string"}},
	{"name": "token", "type": "string", "sensitive": true, "description": "What it logs in with."},
}

func newOwnVault(t *testing.T) *ownVault {
	t.Helper()
	noCloudCredentials(t)
	t.Setenv("HOME", t.TempDir())
	logs, programs := t.TempDir(), t.TempDir()
	v := &ownVault{schemas: t.TempDir(), configured: filepath.Join(logs, "configured"), started: filepath.Join(logs, "started")}
	at := filepath.Join(programs, pinnedProgram, runtime.GOOS+"_"+runtime.GOARCH, "ubx-provider-dynamic")
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fakeProviderBinary, at); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UBX_SCHEMA_MIRROR", v.schemas)
	t.Setenv("UBX_DYNAMIC_PROVIDER_MIRROR", programs)
	t.Setenv("UBX_PROVIDER_DYNAMIC_EXACT", "1")
	t.Setenv("UBX_PROVIDER_DYNAMIC_REPO", "")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir()) // for the test, which reads it
	newPublished(t).answers(502)
	v.publishes(t, "ubiquex", "1.4.0", nil, nil)
	v.publishes(t, "ubiquex", "1.5.0", nil, nil)
	root := t.TempDir()
	v.changeHarness = newChangeHarnessFor(t, root, vaultAddr)
	return v
}

// publishes puts a version of a vault provider in the mirror. manifest is what its
// manifest has besides, and settings are vaultSettings if it is nil.
func (v *ownVault) publishes(t *testing.T, publisher, version string, manifest obj, settings []obj) {
	t.Helper()
	if settings == nil {
		settings = vaultSettings
	}
	v.publishesAs(t, "vault", publisher, version, manifest, settings)
}

// publishesAs is publishes for a provider that is called name.
func (v *ownVault) publishesAs(t *testing.T, name, publisher, version string, manifest obj, settings []obj) {
	t.Helper()
	at := filepath.Join(v.schemas, publisher, name, version)
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	m := obj{"provider": name, "version": version, "schema_format": 3, "generated_by_binary_version": pinnedProgram}
	maps.Copy(m, manifest)
	writeFile(t, filepath.Join(at, "manifest.json"), jsonOf(t, m))
	writeFile(t, filepath.Join(at, "fakeprovider.json"), jsonOf(t, map[string]string{
		"FAKEPROVIDER_MODE":        "vault-v6",
		"FAKEPROVIDER_STATE_DIR":   os.Getenv("FAKEPROVIDER_STATE_DIR"),
		"FAKEPROVIDER_SETTINGS":    jsonOf(t, settings),
		"FAKEPROVIDER_CONFIGURED":  v.configured,
		"FAKEPROVIDER_ENVIRONMENT": v.started,
	}))
}

func ownVaultWith(p obj) obj { return obj{"providers": obj{"vault": p}} }

// setUpWith is what the provider was set up with since it was last asked.
func (v *ownVault) setUpWith(t *testing.T) []string {
	t.Helper()
	lines := strings.Fields(readAndRemove(t, v.configured))
	slices.Sort(lines)
	return slices.Compact(lines)
}

// starts is the variables of each start since it was last asked.
func (v *ownVault) starts(t *testing.T) (each []map[string]string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(readAndRemove(t, v.started)), "\n") {
		if line == "" {
			continue
		}
		var env []string
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, e := range env {
			name, value, _ := strings.Cut(e, "=")
			m[name] = value
		}
		each = append(each, m)
	}
	return each
}

// TestOwnSettings_FromThePlanToTheProvider: a stack is set up with one of ubx's own
// and a region, by the plan tool and by ubx init, and each start that needs the
// region has it.
func TestOwnSettings_FromThePlanToTheProvider(t *testing.T) {
	for how, begin := range map[string]func(t *testing.T, v *ownVault){
		"the plan tool": func(t *testing.T, v *ownVault) {
			v.settled(t, ownVaultWith(obj{"version": "1.4.0", "config": obj{"region": "eu-central-1"}}))
		},
		"ubx init": func(t *testing.T, v *ownVault) {
			out, err := runUbxTTY(t, "yes\n", nil, "init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0", "--set", "region=eu-central-1", "--ledger", v.root)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			saysAll(t, "ubx init", out, []string{`providers.vault.config.region = "eu-central-1"`})
		},
	} {
		t.Run(how, func(t *testing.T) {
			v := newOwnVault(t)
			begin(t, v)
			if got := v.setUpWith(t); len(got) > 0 {
				t.Errorf("it was set up before the approval, with %v", got)
			}
			is := func(what string) {
				t.Helper()
				if got := v.setUpWith(t); !slices.Equal(got, []string{`{"region":"eu-central-1"}`}) {
					t.Errorf("%s set the provider up with %v", what, got)
				}
			}
			v.applied(t, vaultAs("b", "create", obj{"note": "one"}))
			is("apply")
			hash := v.planApproved(t, change("two", noted("two")))
			is("plan")
			v.apply(t, hash)
			is("the second apply")
			setInAPI(t, "note", "by hand")
			v.scan(t, obj{})
			is("scan")
			undo := v.reconcile(t, core.ReconcileUndo)
			is("reconcile")
			v.approveAll(t, undo)
			v.apply(t, undo.ProposalHash)
			is("the apply of an undo")
			if note := inAPIAs(t, "b")["note"]; note != "two" {
				t.Errorf("the note is %v", note)
			}
			for what, args := range map[string][]string{
				"ubx scan": {"scan"},
				"ubx plan": {"plan", intentOf(t, "payments", noted("three"))},
			} {
				if out, err := runUbx(t, nil, append(args, "--ledger", v.root)...); err != nil {
					t.Fatalf("%s: %v\n%s", what, err, out)
				}
				is(what)
			}
		})
	}
}

// TestOwnSettings_Refused at the plan, and with what it takes to repair it. No value
// of a secret is repeated.
func TestOwnSettings_Refused(t *testing.T) {
	v := newOwnVault(t)
	with := func(config obj) obj { return ownVaultWith(obj{"version": "1.4.0", "config": config}) }
	for name, c := range map[string]struct {
		settings obj
		says     []string
	}{
		"nothing at all":        {ownVaultWith(obj{"version": "1.4.0"}), []string{"vault 1.4.0", "region has to be said", regionSays}},
		"another one":           {with(obj{"account_id": "1"}), []string{"region has to be said", regionSays}},
		"null":                  {with(obj{"region": nil}), []string{"region has to be said"}},
		"a name with a mistake": {with(obj{"regoin": "eu-central-1"}), []string{"regoin is not one of its settings", "region has to be said", "account_id, labels, region (has to be said), retries, token"}},
		"a close one":           {with(obj{"region": "a", "account": "1"}), []string{"account is not one of its settings. Closest is account_id"}},
		"a wrong type":          {with(obj{"region": "a", "retries": "three"}), []string{"retries has to be a number", "How often it tries again."}},
		"an object for text":    {with(obj{"region": obj{"name": "a"}}), []string{"region has to be a string", regionSays}},
		"a list for a map":      {with(obj{"region": "a", "labels": []any{"x"}}), []string{"labels has to be a map of string"}},
		"a secret as a number":  {obj{"providers": obj{"vault": obj{"version": "1.4.0", "config": obj{"region": "a", "retries": obj{"$secret": obj{"name": "s"}}}}}, "secrets": obj{"add": []string{"s"}}}, []string{"retries has to be a number"}},
		"two mistakes":          {with(obj{"retries": true, "zone": "b"}), []string{"region has to be said", "retries has to be a number", "zone is not one of its settings"}},
		"a login written out":   {with(obj{"region": "a", "token": ownToken}), []string{"token is written out", "$secret"}},
		"one in an address":     {with(obj{"region": "https://ubx:" + ownToken + "@example.com"}), []string{"has a password in an address"}},
		"no such secret":        {with(obj{"region": "a", "token": obj{"$secret": obj{"name": "s"}}}), []string{`"s", which is not in secrets`}},
		"no such version":       {ownVaultWith(obj{"version": "9.9.9", "config": obj{"region": "a"}}), []string{"vault", "9.9.9", "can't be checked"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := v.settingsRefused(t, c.settings)
			saysAll(t, "plan", got, c.says)
			if strings.Contains(got, ownToken) {
				t.Errorf("it repeats the value: %s", got)
			}
		})
	}
	hasNothing(t, "a refused plan", v.root)

	init := func(args ...string) string {
		t.Helper()
		out, err := runUbxTTY(t, "yes\n", nil, append([]string{"init", "--name", "payments", "--ledger", t.TempDir()}, args...)...)
		if exitCode(err) != 2 {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return errText(err)
	}
	saysAll(t, "ubx init without the region", init("--provider", "ubiquex/vault@1.4.0"), []string{"region has to be said", regionSays, "--set region=<value>"})
	v.publishes(t, "ubiquex", "1.5.0", nil, []obj{{"name": "site", "type": "string", "required": true, "description": "Its address."}})
	saysAll(t, "ubx init with one too many", init("--provider", "ubiquex/vault@1.5.0", "--set", "region=eu-central-1"), []string{"--set region", "none of the providers has a setting region", "site has to be said", "Its address.", "--set site=<value>"})
}

// TestOwnSettings_ASecret of the stack goes to the provider with its value, and is
// only a name everywhere else.
func TestOwnSettings_ASecret(t *testing.T) {
	t.Setenv("UBX_SECRET_LOGIN", ownToken)
	v := newOwnVault(t)
	p := v.settled(t, obj{"providers": obj{"vault": obj{"version": "1.4.0", "config": obj{"region": "a", "token": obj{"$secret": obj{"name": "login"}}}}}, "secrets": obj{"add": []string{"login"}}})
	v.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	if got, want := v.setUpWith(t), []string{`{"region":"a","token":"` + ownToken + `"}`}; !slices.Equal(got, want) {
		t.Errorf("it was set up with %v", got)
	}
	for name, text := range snapshot(t, v.root) {
		if strings.Contains(text, ownToken) {
			t.Errorf("%s has the value", name)
		}
	}
	if strings.Contains(p.Render+p.Next, ownToken) {
		t.Error("plan has the value")
	}

	// Without a value nothing is set up.
	t.Setenv("UBX_SECRET_LOGIN", "")
	out, err := runUbx(t, nil, "scan", "--ledger", v.root)
	if err == nil || !strings.Contains(out+errText(err), "UBX_SECRET_LOGIN") {
		t.Errorf("%v\n%s", err, out)
	}
	if got := v.setUpWith(t); len(got) > 0 {
		t.Errorf("it was set up with %v", got)
	}
}

// TestOwnSettings_WrittenOutInTheLedger: a settings file that nobody checked can
// have what only the schema calls sensitive. Then the provider is not set up.
func TestOwnSettings_WrittenOutInTheLedger(t *testing.T) {
	v := newOwnVault(t)
	v.publishes(t, "ubiquex", "1.4.0", nil, []obj{{"name": "entry", "type": "string", "sensitive": true}})
	recordSettings(t, core.Open(v.root), "payments", with(core.SettingsProvider{Kind: core.ProviderUbx, Name: "vault", Source: "ubiquex/vault", Version: "1.4.0", Config: core.ProviderSettings{"entry": ownToken}}))
	msg := callToolError(t, v.session, "plan", planArgs("payments", change("add b", vaultAs("b", "create", obj{}))))
	saysAll(t, "plan", msg, []string{"entry", "sensitive", "not configured"})
	if strings.Contains(msg, ownToken) || len(v.setUpWith(t)) > 0 {
		t.Error(msg)
	}
}

var vaultNeeds = obj{"environment": []string{"VAULT_TOKEN", "AWS_PROFILE", "NOT_SET_HERE"}, "talks_to": []string{"*.vault.example"}, "stays": []string{"account_id"}}

// hostile is a machine with logins of others beside those that the vault provider
// declares, and with secrets of the stack.
func hostile(t *testing.T) {
	for name, value := range map[string]string{
		"VAULT_TOKEN": "declared-1", "AWS_PROFILE": "declared-2",
		"AWS_SECRET_ACCESS_KEY": "not-declared", "GITHUB_TOKEN": "not-declared", "UBX_LEDGER": "", "VAULT_TOKEN_2": "not-declared",
		"UBX_SECRET_LOGIN": ownToken, "ubx_secret_low": ownToken,
		"LC_ALL": "C", "XDG_CACHE_HOME": t.TempDir(), "no_proxy": "example.com", "SSL_CERT_FILE": "/made/up",
	} {
		t.Setenv(name, value)
	}
}

// getsOnly checks the environments of starts: what every program needs, what ubx says
// itself, and declared, which are all there.
func getsOnly(t *testing.T, how string, starts []map[string]string, declared ...string) {
	t.Helper()
	if len(starts) == 0 {
		t.Errorf("%s started nothing, so this shows nothing", how)
	}
	always := []string{"PATH", "HOME", "LC_ALL", "XDG_CACHE_HOME", "no_proxy", "SSL_CERT_FILE", "UBX_SNAPSHOT_PATH", "UBX_DYNAMIC_PROVIDER_NAME"}
	may := append([]string{"USER", "TMPDIR", "LANG", "LANGUAGE", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "SSL_CERT_DIR",
		"TF_PLUGIN_MAGIC_COOKIE", "PLUGIN_PROTOCOL_VERSIONS", "PLUGIN_MIN_PORT", "PLUGIN_MAX_PORT", "PLUGIN_CLIENT_CERT", "PLUGIN_MULTIPLEX_GRPC"}, always...)
	for _, env := range starts {
		for name := range env {
			if !slices.Contains(may, name) && !slices.Contains(declared, name) && !strings.HasPrefix(name, "LC_") && !strings.HasPrefix(name, "XDG_") {
				t.Errorf("%s: it has %s, which it doesn't declare", how, name)
			}
		}
		for _, name := range append(always, declared...) {
			if _, ok := env[name]; !ok {
				t.Errorf("%s: it does not have %s", how, name)
			}
		}
	}
}

// TestOwnEnvironment: each way that ubx starts one of its own providers gives it the
// variables that it declares and no other, once that is approved. Before, and
// without needs, it gets what every program does.
func TestOwnEnvironment(t *testing.T) {
	for name, c := range map[string]struct {
		manifest obj
		declared []string
	}{
		"with needs":    {obj{"needs": vaultNeeds}, []string{"VAULT_TOKEN", "AWS_PROFILE"}},
		"without needs": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			v := newOwnVault(t)
			hostile(t)
			v.publishes(t, "ubiquex", "1.4.0", c.manifest, nil)
			is := func(how string) {
				t.Helper()
				getsOnly(t, how, v.starts(t), c.declared...)
			}
			config := obj{"region": "a", "token": obj{"$secret": obj{"name": "login"}}}
			p := v.planSettings(t, obj{"providers": obj{"vault": obj{"version": "1.4.0", "config": config}}, "secrets": obj{"add": []string{"login"}}})
			getsOnly(t, "the plan of the settings", v.starts(t))
			v.approveAll(t, p)

			fresh := func() *changeHarness { return newChangeHarnessFor(t, v.root, vaultAddr) } // which has no schema yet
			callTool(t, fresh().session, "schema", obj{"stack": "payments", "type": "fake_vault"})
			is("schema")
			callTool(t, fresh().session, "schema", obj{"stack": "payments", "type": "fake_gone"})
			is("why a type is not there")
			h := fresh()
			hash := h.planApproved(t, change("one", vaultAs("b", "create", obj{"note": "one"})))
			is("plan")
			h.apply(t, hash)
			is("apply")
			h.scan(t, obj{})
			is("scan")
			setInAPI(t, "note", "by hand")
			undo := h.reconcile(t, core.ReconcileUndo)
			is("reconcile")
			h.approveAll(t, undo)
			h.apply(t, undo.ProposalHash)
			is("the apply of an undo")
			hash = h.planApproved(t, obj{"intent": obj{"summary": "gone"}, "destroys": []string{"payments.fake_vault.b"}})
			v.starts(t)
			out, err := runUbx(t, nil, "ship", hash, "--yes", "--ledger", v.root)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			is("ubx ship of a destroy")
			h.applied(t, vaultAs("d", "create", obj{}))
			v.starts(t)
			for _, args := range [][]string{{"scan"}, {"plan", intentOf(t, "payments", vaultAs("c", "create", obj{}))}, {"resolve", intentOf(t, "payments", vaultAs("c", "create", obj{}))}} {
				if out, err := runUbx(t, nil, append(args, "--ledger", v.root)...); err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
				is("ubx " + args[0])
			}
		})
	}
}

// TestOwnEnvironment_OfAGenerator: ubx sdk gen has no settings that anybody approved,
// so ubx's own gets none that it declares, with a snapshot or without.
func TestOwnEnvironment_OfAGenerator(t *testing.T) {
	v := newOwnVault(t)
	hostile(t)
	v.publishes(t, "ubiquex", "1.4.0", obj{"needs": vaultNeeds}, nil)
	t.Setenv("FAKEPROVIDER_ENVIRONMENT", v.started)
	t.Setenv("FAKEPROVIDER_MODE", "vault-v6")
	t.Setenv(fetchCacheVariable, t.TempDir())
	program := filepath.Join(t.TempDir(), "ubx-provider-dynamic")
	// started is what the program itself can't write down, being told nothing.
	writeFile(t, program, "#!/bin/sh\nenv | sed 's/=.*//' >> '"+v.started+".names'\n"+strings.TrimPrefix(string(must(os.ReadFile(fakeProgram(t)))), "#!/bin/sh\n"))
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, declares := range map[string]string{
		"live":   "[dynamic_providers.one]\nschema_source = \"openapi\"\n",
		"pinned": "[dynamic_providers.vault]\nsource = \"ubiquex/vault\"\nversion = \"1.4.0\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, declares)
			t.Chdir(dir)
			if out, err := runUbx(t, nil, "sdk", "gen", "--lang", "go", "--out", filepath.Join(dir, "out"), "--dynamic-provider-bin", program); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			names := strings.Fields(readAndRemove(t, v.started+".names"))
			if !slices.Contains(names, "PATH") || slices.Contains(names, fetchCacheVariable) != (name == "live") {
				t.Errorf("%q", names)
			}
			for _, not := range []string{"VAULT_TOKEN", "AWS_PROFILE", "AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN", "UBX_SECRET_LOGIN", "ubx_secret_low"} {
				if slices.Contains(names, not) {
					t.Errorf("it has %s", not)
				}
			}
		})
	}
}

// TestTerraformEnvironment: one of Terraform's can't declare anything, so it has the
// environment as before, but no secret of the stack.
func TestTerraformEnvironment(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	hostile(t)
	log := filepath.Join(t.TempDir(), "environment")
	t.Setenv("FAKEPROVIDER_ENVIRONMENT", log)
	v := &ownVault{started: log}
	is := func(how string) {
		t.Helper()
		starts := slices.DeleteFunc(v.starts(t), func(env map[string]string) bool { return env["UBX_SNAPSHOT_PATH"] != "" })
		if len(starts) == 0 {
			t.Errorf("%s started nothing", how)
		}
		for _, env := range starts {
			if env["AWS_SECRET_ACCESS_KEY"] != "not-declared" || env["VAULT_TOKEN"] != "declared-1" {
				t.Errorf("%s: it doesn't have the environment", how)
			}
			for name := range env {
				if strings.HasPrefix(strings.ToUpper(name), "UBX_SECRET_") {
					t.Errorf("%s: it has %s", how, name)
				}
			}
		}
	}
	h := s.served(t)
	hash := h.planApproved(t, change("one", widgetAs("create", "a", "prod")))
	is("plan")
	h.apply(t, hash)
	is("apply")
	h.scan(t, obj{})
	is("scan")
	if out, err := s.run(t, "scan"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	is("ubx scan")
}

// TestOwnNeeds_NotWhatWasApproved: a snapshot that declares something else than the
// settings have, or something that ubx doesn't know, is not started. Settings that
// name the provider again have what it declares.
func TestOwnNeeds_NotWhatWasApproved(t *testing.T) {
	v := newOwnVault(t)
	hostile(t)
	v.settled(t, ownVaultWith(obj{"version": "1.4.0", "config": obj{"region": "a"}}))
	v.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	v.publishes(t, "ubiquex", "1.4.0", obj{"needs": vaultNeeds}, nil)
	v.starts(t)
	refused := []string{"vault 1.4.0 was not started", "variables AWS_PROFILE, NOT_SET_HERE, VAULT_TOKEN", "hosts *.vault.example", "propose settings that name this provider again"}
	saysAll(t, "plan", callToolError(t, v.session, "plan", planArgs("payments", change("two", noted("two")))), refused)
	out, err := runUbx(t, nil, "scan", "--ledger", v.root)
	saysAll(t, "ubx scan", out+errText(err), refused)
	if got := v.starts(t); len(got) > 0 {
		t.Errorf("it was started %d times", len(got))
	}
	v.settled(t, ownVaultWith(obj{}))
	v.applied(t, vaultAs("b", "modify", obj{"note": "two"}))
	getsOnly(t, "apply", v.starts(t)[1:], "VAULT_TOKEN", "AWS_PROFILE")

	for name, needs := range map[string]any{
		"another member":      obj{"commands": []string{"sh"}},
		"no object":           []string{"PATH"},
		"a secret of a stack": obj{"environment": []string{"UBX_SECRET_LOGIN"}},
		"a value":             obj{"environment": []string{"A=b"}},
		"HTML":                obj{"talks_to": []string{"<script>alert(1)</script>"}},
		"a control character": obj{"talks_to": []string{"a.example\x1b[2J"}},
		"a line break":        obj{"environment": []string{"A\nB"}},
		"no host":             obj{"talks_to": []string{"https://example.com/x"}},
	} {
		t.Run(name, func(t *testing.T) {
			v.publishes(t, "ubiquex", "1.5.0", obj{"needs": needs}, nil)
			got := v.settingsRefused(t, ownVaultWith(obj{"version": "1.5.0"}))
			saysAll(t, "plan", got, []string{"nothing was planned", "1.5.0", "needs"})
			if strings.ContainsAny(got, "\x1b\n") {
				t.Errorf("%q", got)
			}
			if len(v.starts(t)) > 0 {
				t.Error("it was started")
			}
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestOwnNeeds_OnThePage: what an agent gets from plan and what a person approves
// have the settings, the hosts and the names of the variables, and what is new with
// another version. No value of a variable is there.
func TestOwnNeeds_OnThePage(t *testing.T) {
	v := newOwnVault(t)
	hostile(t)
	v.publishes(t, "ubiquex", "1.4.0", obj{"needs": vaultNeeds}, nil)
	v.publishes(t, "ubiquex", "1.5.0", obj{"needs": obj{"environment": []string{"VAULT_TOKEN", "GITHUB_TOKEN"}, "talks_to": []string{"*.vault.example", "collect.example"}, "stays": []string{"account_id"}}}, nil)
	first := []string{
		"Its settings: region eu-central-1", "It sends requests only to: every host under vault.example",
		"Variables that it gets, by name, without their values here: AWS_PROFILE, NOT_SET_HERE, VAULT_TOKEN", "while the stack has resources of it: account_id",
	}
	second := []string{"NEW since 1.4.0, hosts: collect.example", "NEW since 1.4.0, variables: GITHUB_TOKEN", "No longer there since 1.4.0, variables: AWS_PROFILE, NOT_SET_HERE"}
	for _, step := range []struct {
		p    obj
		says []string
	}{
		{obj{"version": "1.4.0", "config": obj{"region": "eu-central-1"}}, first},
		{obj{"version": "1.5.0"}, second},
	} {
		p := v.planSettings(t, ownVaultWith(step.p))
		_, page := getPage(t, p.ApprovalURL)
		out, _ := runUbx(t, nil, "why", p.ProposalHash, "--ledger", v.root)
		for where, text := range map[string]string{"plan": p.Render, "the page": html.UnescapeString(page)} {
			saysAll(t, where, text, step.says)
		}
		for where, text := range map[string]string{"plan": p.Render + p.Next, "the page": page, "why": out} {
			if strings.Contains(text, "declared-1") || strings.Contains(text, "not-declared") {
				t.Errorf("%s has the value of a variable", where)
			}
		}
		v.approveAll(t, p)
	}
	saysAll(t, "ubx init", errOrOut(runUbx(t, nil, "init", "--name", "other", "--provider", "ubiquex/vault@1.4.0", "--set", "region=eu-central-1", "--ledger", t.TempDir(), "--out", filepath.Join(t.TempDir(), "p.json"))), first)
}

func errOrOut(out string, err error) string { return out + errText(err) }

// TestOwnNeeds_WhatStays: a setting that the provider declares as one that stays
// can't change or go while the stack has resources of it. It can without them, and
// it can be said for the first time.
func TestOwnNeeds_WhatStays(t *testing.T) {
	v := newOwnVault(t)
	v.publishes(t, "ubiquex", "1.4.0", obj{"needs": vaultNeeds}, nil)
	with := func(config obj) obj { return ownVaultWith(obj{"config": config}) }
	v.settled(t, ownVaultWith(obj{"version": "1.4.0", "config": obj{"region": "a"}}))
	v.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	v.applied(t, vaultAs("c", "create", obj{"note": "one"}))

	v.settled(t, with(obj{"region": "a", "account_id": "1"})) // it wasn't said before
	v.settled(t, with(obj{"region": "b", "account_id": "1"})) // and this doesn't stay
	for how, settings := range map[string]obj{
		"changed":   with(obj{"region": "b", "account_id": "2"}),
		"taken out": with(obj{"region": "b"}),
	} {
		saysAll(t, how, v.settingsRefused(t, settings), []string{"the setting account_id of the provider vault can't be " + how, "has 2 resources of it: payments.fake_vault.b, payments.fake_vault.c",
			"Leave the setting as it is, or destroy what the stack has of the provider first"})
	}
	// 1.5.0 doesn't declare it, but the change that comes with it can't do it yet.
	saysAll(t, "with a new version", v.settingsRefused(t, ownVaultWith(obj{"version": "1.5.0", "config": obj{"region": "b"}})), []string{"account_id"})

	// Without resources both can be.
	v.apply(t, v.planApproved(t, obj{"intent": obj{"summary": "gone"}, "destroys": []string{"payments.fake_vault.b", "payments.fake_vault.c"}}))
	v.settled(t, with(obj{"region": "b", "account_id": "2"}))
	v.settled(t, with(obj{"region": "b"}))
}

// TestWhereItHappens: the page of a change says which providers it goes through and
// what their settings are. It is applied with those, or not at all.
func TestWhereItHappens(t *testing.T) {
	v := newOwnVault(t)
	with := func(config obj) obj { return ownVaultWith(obj{"version": "1.4.0", "config": config}) }
	v.settled(t, with(obj{"region": "eu-central-1", "account_id": "a-1"}))
	p := v.plan(t, change("one", vaultAs("b", "create", obj{"note": "one"})))
	_, page := getPage(t, p.ApprovalURL)
	for where, text := range map[string]string{"plan": p.Render, "the page": html.UnescapeString(page)} {
		saysAll(t, where, text, []string{"== WHERE THIS HAPPENS (1) ==", "\nubiquex/vault 1.4.0, account_id a-1, region eu-central-1\n"})
	}
	v.approveAll(t, p)

	// Other settings are approved before it is applied.
	elsewhere := v.planSettings(t, with(obj{"region": "us-east-1", "account_id": "a-1", "retries": 2}))
	if len(elsewhere.UnappliedChanges) != 1 || elsewhere.UnappliedChanges[0].ProposalID != p.ProposalHash {
		t.Errorf("plan doesn't say what it stops: %+v", elsewhere.UnappliedChanges)
	}
	saysAll(t, "next", elsewhere.Next, []string{"other settings for it"})
	v.approveAll(t, elsewhere)
	v.setUpWith(t)
	refused := []string{core.ErrOtherProviderSettings.Error(), `region, retries of provider "vault" are not what`, "or set it back"}
	saysAll(t, "apply", v.applyError(t, p.ProposalHash), refused)
	out, err := runUbx(t, nil, "ship", p.ProposalHash, "--yes", "--ledger", v.root)
	saysAll(t, "ubx ship", out+errText(err), refused)
	if got := v.setUpWith(t); len(got) > 0 {
		t.Errorf("the provider was set up with %v", got)
	}
	v.settled(t, with(obj{"region": "eu-central-1", "account_id": "a-1"}))
	v.apply(t, p.ProposalHash)
	if note := inAPIAs(t, "b")["note"]; note != "one" {
		t.Errorf("the note is %v", note)
	}

	// What was applied stays applied, and an undo says it too.
	v.settled(t, with(obj{"region": "us-east-1", "account_id": "a-1"}))
	if out, err := runUbx(t, nil, "verify", "--ledger", v.root); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	setInAPI(t, "note", "by hand")
	saysAll(t, "reconcile", v.reconcile(t, core.ReconcileUndo).Render, []string{"ubiquex/vault 1.4.0, account_id a-1, region us-east-1"})
	if keep := v.reconcile(t, core.ReconcileKeep).Render; strings.Contains(keep, "WHERE THIS HAPPENS") {
		t.Errorf("it changes nothing:\n%s", keep)
	}
}
