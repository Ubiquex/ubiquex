package cli

import (
	"encoding/json"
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
	at := filepath.Join(v.schemas, publisher, "vault", version)
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	m := obj{"provider": "vault", "version": version, "schema_format": 3, "generated_by_binary_version": pinnedProgram}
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
			out, err := runUbxTTY(t, "yes\n", nil, "init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0", "--region", "eu-central-1", "--ledger", v.root)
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
	saysAll(t, "ubx init without the region", init("--provider", "ubiquex/vault@1.4.0"), []string{"region has to be said", regionSays})
	v.publishes(t, "ubiquex", "1.5.0", nil, []obj{{"name": "site", "type": "string", "required": true, "description": "Its address."}})
	saysAll(t, "ubx init with one too many", init("--provider", "ubiquex/vault@1.5.0", "--region", "eu-central-1"), []string{"--region", "none of the providers has a setting region", "site has to be said", "Its address."})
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
