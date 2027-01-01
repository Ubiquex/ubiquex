package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const settingsStack = "payments"

func terraformAWS(version, region string) SettingsProvider {
	return SettingsProvider{Kind: ProviderTerraform, Source: "hashicorp/aws", Version: version, Config: ProviderSettings{"region": region}}
}

func ubxKubernetes(version string) SettingsProvider {
	return SettingsProvider{Kind: ProviderUbx, Name: "kubernetes", Source: "ubiquex/kubernetes", Version: version}
}

// settingsFixtures are a stack's first settings and a change of every one.
func settingsFixtures(t *testing.T) []*Proposal {
	t.Helper()
	l := Open(t.TempDir())
	aws := terraformAWS("5.60.0", "eu-west-1")
	aws.Config["assume_role"] = []any{map[string]any{"role_arn": "arn:aws:iam::123456789012:role/ubx"}}
	aws.Config["secret_key"] = SecretRef("aws_secret_key")
	first := StackSettings{
		Providers:       []SettingsProvider{ubxKubernetes("1.4.0"), aws, {Kind: ProviderTerraform, Source: "hashicorp/random", Version: "3.6.2"}},
		Secrets:         []string{"db_password", "aws_secret_key"},
		KnownDependents: []string{"s3://acme-ledgers/web"},
	}
	next := first
	next.Providers = []SettingsProvider{ubxKubernetes("1.5.0"), terraformAWS("5.60.0", "eu-central-1"), {Kind: ProviderTerraform, Source: "acme/random", Version: "3.6.2"}}
	next.Providers[1].Config["secret_key"] = SecretRef("aws_secret_key")
	next.Providers[0].Config = ProviderSettings{"server": "https://10.0.0.1", "namespace": "default"}
	next.Providers[0].Needs = &ProviderNeeds{Environment: []string{"KUBECONFIG"}, TalksTo: []string{"*.example.com"}, Stays: []string{"server"}}
	next.Secrets = []string{"aws_secret_key"}
	next.K8sAudit = &K8sAudit{Cluster: "prod", Region: "eu-central-1"}
	var out []*Proposal
	for _, s := range []StackSettings{first, next} {
		p, err := l.ProposeSettings(settingsStack, s, "say what the stack is")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acceptIn(l, p); err != nil {
			t.Fatal(err)
		}
		p.Resolution.ResolvedAt = "2026-12-28T12:00:00Z"
		p.Parent, p.ParentAcceptance = "", "" // both are other ones on each run
		out = append(out, p)
	}
	return out
}

func acceptSettings(t *testing.T, l *Ledger, s StackSettings) *Proposal {
	t.Helper()
	p, err := l.ProposeSettings(settingsStack, s, "settings")
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := acceptIn(l, p)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func TestSettings_TheCurrentOnesAreTheLast(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	if from, err := l.Settings(); from != nil || err != nil {
		t.Fatalf("an empty ledger has settings: %v %v", from, err)
	}
	one := StackSettings{Providers: []SettingsProvider{terraformAWS("5.60.0", "eu-west-1")}, Secrets: []string{"b", "a"}}
	first := acceptSettings(t, l, one)
	if first.Settings.Before != nil || !slices.Equal(first.Settings.After.Secrets, []string{"a", "b"}) {
		t.Errorf("%+v", first.Settings)
	}
	if one.Secrets[0] != "b" {
		t.Error("it changed what it was given")
	}
	if _, err := l.ProposeSettings(settingsStack, one, "again"); !errors.Is(err, ErrSettingsUnchanged) {
		t.Errorf("the same settings again: %v", err)
	}
	second := acceptSettings(t, l, StackSettings{Providers: []SettingsProvider{terraformAWS("5.61.0", "eu-west-1")}})

	// Read again from the files.
	l = Open(dir)
	from, err := l.Settings()
	if err != nil || from.ID != second.ID || from.Settings.After.Providers[0].Version != "5.61.0" || len(from.Settings.After.Secrets) != 0 {
		t.Fatalf("%+v %v", from, err)
	}
	if same, err := sameSettings(from.Settings.Before, &first.Settings.After); !same || err != nil {
		t.Errorf("before is not what the first one made them: %+v %v", from.Settings.Before, err)
	}
	result, err := VerifyChain(l)
	if err != nil || !result.ChainIntact || len(result.Findings) > 0 {
		t.Errorf("%+v %v", result, err)
	}
	if fleet, err := l.Fleet(); err != nil || len(fleet) != 0 {
		t.Errorf("settings are in the fleet: %v %v", fleet, err)
	}
}

// TestSettings_NumbersStayAsWritten: a number is not read as a float, which the
// ledger can't hold, and a big one keeps its digits.
func TestSettings_NumbersStayAsWritten(t *testing.T) {
	l := Open(t.TempDir())
	aws := terraformAWS("5.60.0", "eu-west-1")
	aws.Config["max_retries"] = 9007199254740993
	acceptSettings(t, l, StackSettings{Providers: []SettingsProvider{aws}})
	from, err := l.Settings()
	if err != nil {
		t.Fatal(err)
	}
	s := from.Settings.After
	if got := s.Providers[0].Config["max_retries"]; got != json.Number("9007199254740993") {
		t.Errorf("%T %v", got, got)
	}
	if _, err := l.ProposeSettings(settingsStack, s, "the same"); !errors.Is(err, ErrSettingsUnchanged) {
		t.Errorf("%v", err)
	}
}

func TestSettings_WhatIsRefused(t *testing.T) {
	with := func(p SettingsProvider) StackSettings { return StackSettings{Providers: []SettingsProvider{p}} }
	tf := func(source, version string) StackSettings {
		return with(SettingsProvider{Kind: ProviderTerraform, Source: source, Version: version})
	}
	named := func(name, source string) StackSettings {
		return with(SettingsProvider{Kind: ProviderUbx, Name: name, Source: source, Version: "1.0.0"})
	}
	login := ubxKubernetes("1.0.0")
	login.Config = ProviderSettings{"password": "hunter2"}
	for name, c := range map[string]struct {
		s    StackSettings
		says string
	}{
		"a program on this computer": {tf("./bin/provider", "1.0.0"), "A program on this computer can't be a setting"},
		"an absolute path":           {tf("/usr/bin/provider", "1.0.0"), "A program on this computer can't be a setting"},
		"a path up":                  {tf("../x", "1.0.0"), "is not <namespace>/<name>"},
		"upper case":                 {tf("HashiCorp/aws", "1.0.0"), "in lower case"},
		"a lookalike letter":         {tf("h\u0430shicorp/aws", "1.0.0"), "is not <namespace>/<name>"},
		"a line break":               {tf("hashicorp/aws\n", "1.0.0"), "is not <namespace>/<name>"},
		"another registry":           {tf("registry.example.com/acme/aws", "1.0.0"), "downloads only from registry.opentofu.org"},
		"no version":                 {tf("hashicorp/aws", ""), "has to be an exact one"},
		"a range":                    {tf("hashicorp/aws", "~> 5.0"), "has to be an exact one"},
		"latest":                     {tf("hashicorp/aws", "latest"), "has to be an exact one"},
		"a v before it":              {tf("hashicorp/aws", "v5.0.0"), "has to be an exact one"},
		"half a version":             {tf("hashicorp/aws", "5.0"), "has to be an exact one"},
		"no kind":                    {with(SettingsProvider{Source: "hashicorp/aws", Version: "1.0.0"}), "has to be ubx or terraform"},
		"a name it can't have":       {with(SettingsProvider{Kind: ProviderTerraform, Name: "x", Source: "hashicorp/aws", Version: "1.0.0"}), "only one of kind ubx has a name"},
		"no name":                    {named("", "ubiquex/aws"), "needs a name"},
		"a name with a slash":        {named("a/b", "ubiquex/aws"), "needs a name"},
		"an own one elsewhere":       {named("aws", "gitlab.com/ubiquex/aws"), "only from github.com"},
		"an own one with a login":    {with(login), "password is written out"},
		"two with one name": {StackSettings{Providers: []SettingsProvider{
			{Kind: ProviderTerraform, Source: "hashicorp/aws", Version: "1.0.0"}, {Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: "1.0.0"}}}, "are both called aws"},
		"one twice":                   {StackSettings{Providers: []SettingsProvider{terraformAWS("1.0.0", "a"), terraformAWS("2.0.0", "a")}}, `has "hashicorp/aws" twice`},
		"a secret twice":              {StackSettings{Secrets: []string{"a", "a"}}, `has "a" twice`},
		"a secret with a bad name":    {StackSettings{Secrets: []string{"a b"}}, "can't be the name of a secret"},
		"two secrets of one variable": {StackSettings{Secrets: []string{"db.password", "db_password"}}, "the same environment variable"},
		"a dependent with a login":    {StackSettings{KnownDependents: []string{"s3://user:pw@acme/web"}}, "known_dependents"},
		"an empty dependent":          {StackSettings{KnownDependents: []string{""}}, "has an empty entry"},
		"an audit of no cluster":      {StackSettings{K8sAudit: &K8sAudit{Region: "eu-west-1"}}, "has no cluster"},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Open(t.TempDir()).ProposeSettings(settingsStack, c.s, "settings")
			if err == nil || !strings.Contains(err.Error(), c.says) || p != nil {
				t.Errorf("%v, and it should say %q", err, c.says)
			}
			if err != nil && strings.Contains(err.Error(), "user:pw") {
				t.Errorf("it repeats the login: %v", err)
			}
		})
	}
}

// TestSettings_NoSecretIsWrittenOut: nobody can ask the provider, which is not
// there yet, so it goes by the name of a setting and by what a value looks like.
func TestSettings_NoSecretIsWrittenOut(t *testing.T) {
	const value = "hunter2-hunter2"
	propose := func(config ProviderSettings) error {
		_, err := Open(t.TempDir()).ProposeSettings(settingsStack, StackSettings{
			Providers: []SettingsProvider{{Kind: ProviderTerraform, Source: "acme/thing", Version: "1.0.0", Config: config}},
			Secrets:   []string{"declared"},
		}, "settings")
		return err
	}
	for _, name := range []string{"password", "db_password", "masterPassword", "PASSWORD", "token", "api_token", "tokens", "secret", "client_secret", "secret_key", "clientSecret",
		"api_key", "apiKey", "APIKey", "apikey", "application_key", "private_key", "access_key", "access_key_id", "shared_access_key", "credentials", "passphrase", "auth_token", "authorization", "connection_string", "token_value",
		"private_key_pem", "private_key_base64", "client_key_data", "credentials_json", "hmac_key", "pat", "secret_id", "aws_access_key_id", "access_key_secret", "session_token", "oidc_request_token", "client_certificate_password"} {
		for _, config := range []ProviderSettings{{name: value}, {"nested": []any{map[string]any{name: value}}}, {name: map[string]any{"any": value}}, {name: []any{value}}, {name: 1234}} {
			err := propose(config)
			if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), value) || strings.Contains(err.Error(), "1234") {
				t.Errorf("%v: %v", config, err)
			}
		}
		if err := propose(ProviderSettings{name: SecretRef("declared")}); err != nil {
			t.Errorf("%s from a secret: %v", name, err)
		}
	}
	for _, name := range []string{"region", "profile", "token_url", "shared_credentials_files", "secret_name", "key_id", "api_key_id", "kms_key_arn", "max_session_duration", "token_ttl", "passport", "author", "compass", "skip_credentials_validation", "tokenizer", "key",
		"token_id", "private_key_id", "api_token_id", "client_id", "password_policy", "password_authentication", "secret_arn", "secret_version", "secrets_engine", "secret_prefix", "token_audience", "token_scopes", "token_issuer",
		"token_endpoint", "token_server", "token_format", "token_expiry", "credential_source", "credential_process", "credentials_profile", "max_password_age", "oidc_token_file_path", "private_key_path", "data", "value"} {
		v := any(value)
		if name == "skip_credentials_validation" {
			v = true
		}
		if err := propose(ProviderSettings{name: v}); err != nil {
			t.Errorf("%s is no secret: %v", name, err)
		}
	}
	for what, config := range map[string]ProviderSettings{
		"an address with a login":          {"endpoint": "https://admin:" + value + "@db.example.com"},
		"a private key":                    {"identity": "-----BEGIN RSA PRIVATE KEY-----\n" + value},
		"one in a string of JSON":          {"extra": `{"password": "` + value + `"}`},
		"a reference in a string of JSON":  {"extra": `{"password": {"$secret": {"name": "declared"}}}`},
		"a secret that is not declared":    {"password": SecretRef("other")},
		"a reference to something else":    {"region": map[string]any{"$ref": value}},
		"a reference with something extra": {"password": map[string]any{SecretMarkerKey: map[string]any{"name": "declared"}, "also": value}},
	} {
		if err := propose(config); err == nil || strings.Contains(err.Error(), value) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestValidate_SettingsOnlyInOneOfTheirKind(t *testing.T) {
	good := func() *Proposal {
		p, err := Open(t.TempDir()).ProposeSettings(settingsStack, StackSettings{Secrets: []string{"a", "b"}}, "settings")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := Validate(good()); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(p *Proposal){
		"another kind has them": func(p *Proposal) { p.Kind = KindChange },
		"it has none":           func(p *Proposal) { p.Settings = nil },
		"it has a delta":        func(p *Proposal) { p.Delta.Creates = []json.RawMessage{json.RawMessage(`{}`)} },
		"it has a blast radius": func(p *Proposal) { p.BlastRadius.Creates = 1 },
		"it has an input":       func(p *Proposal) { p.Resolution.Inputs = []ResolutionInput{{Kind: "live_state"}} },
		"it has no stack":       func(p *Proposal) { p.Stack = "" },
		"a dot in the stack":    func(p *Proposal) { p.Stack = "a.b" },
		"it changes nothing":    func(p *Proposal) { p.Settings.Before = &p.Settings.After },
		"it is not sorted":      func(p *Proposal) { slices.Reverse(p.Settings.After.Secrets) },
	} {
		p := good()
		spoil(p)
		if err := Validate(p); !errors.Is(err, ErrInvalidProposal) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSettings_ARemovedProvider: one that a live resource was made with can't be
// taken away, and another of the same short name can take its place.
func TestSettings_ARemovedProvider(t *testing.T) {
	random := SettingsProvider{Kind: ProviderTerraform, Source: "hashicorp/random", Version: "3.6.2"}
	both := StackSettings{Providers: []SettingsProvider{terraformAWS("5.60.0", "eu-west-1"), random}}
	l := Open(t.TempDir())
	acceptSettings(t, l, both)
	made := func(name string, provider *ProviderRef, kind ProposalKind) {
		t.Helper()
		create := map[string]any{"stack": settingsStack, "type": "fake_widget", "name": name, "state": map[string]any{"id": name}}
		if kind == KindChange {
			create = map[string]any{"stack": settingsStack, "type": "fake_widget", "name": name, "config": map[string]any{}, "provider": provider, "depends_on": []string{}}
		}
		raw, err := json.Marshal(create)
		if err != nil {
			t.Fatal(err)
		}
		p := inputForTest(t, l, kind, "2026-12-28T00:00:00Z", Delta{Creates: []json.RawMessage{raw}})
		p.Stack, p.BlastRadius = settingsStack, BlastRadius{}
		if kind == KindChange {
			p.BlastRadius.Creates = 1
		}
		accepted, err := acceptIn(l, p)
		if err != nil {
			t.Fatal(err)
		}
		if kind == KindChange {
			applyForTest(t, l, accepted, map[string]string{"one": `{"id":"one"}`})
		}
	}
	made("one", &ProviderRef{Source: "hashicorp/random", Version: "3.6.2"}, KindChange)

	only := func(p ...SettingsProvider) StackSettings { return StackSettings{Providers: p} }
	_, err := l.ProposeSettings(settingsStack, only(both.Providers[0]), "drop random")
	if !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "leave out the provider hashicorp/random") || !strings.Contains(err.Error(), "payments.fake_widget.one") {
		t.Errorf("%v", err)
	}
	fork := random
	fork.Source = "acme/random"
	if _, err := l.ProposeSettings(settingsStack, only(both.Providers[0], fork), "a fork"); err != nil {
		t.Errorf("a fork takes the place of it: %v", err)
	}
	if _, err := l.ProposeSettings(settingsStack, only(random), "drop aws"); err != nil {
		t.Errorf("nothing needs aws: %v", err)
	}
	made("two", nil, KindAdoption)
	_, err = l.ProposeSettings(settingsStack, only(random), "drop aws")
	if !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "payments.fake_widget.two") || !strings.Contains(err.Error(), "adopted") {
		t.Errorf("it is not known what the adopted one needs: %v", err)
	}
	if _, err := l.ProposeSettings(settingsStack, only(append(both.Providers, SettingsProvider{Kind: ProviderTerraform, Source: "hashicorp/null", Version: "3.2.2"})...), "one more"); err != nil {
		t.Errorf("that takes none away: %v", err)
	}
}

func TestVerifyPlan_Settings(t *testing.T) {
	l := Open(t.TempDir())
	acceptSettings(t, l, StackSettings{Secrets: []string{"a"}})
	p, err := l.ProposeSettings(settingsStack, StackSettings{Secrets: []string{"a", "b"}}, "settings")
	if err != nil {
		t.Fatal(err)
	}
	for name, before := range map[string]*StackSettings{"none": nil, "others": {Secrets: []string{"z"}}} {
		lie := *p
		lie.Settings = &SettingsChange{Before: before, After: p.Settings.After}
		if err := verifyIn(l, &lie, nil); !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("before is %s: %v", name, err)
		}
	}

	// The stack has its name for good, for settings and for anything else.
	if _, err := l.ProposeSettings("web", StackSettings{Secrets: []string{"a"}}, "another name"); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Errorf("another name: %v", err)
	}
	other := sampleProposal()
	other.Stack, other.Parent, other.Delta, other.BlastRadius = "web", p.Parent, Delta{}, BlastRadius{}
	if err := verifyIn(l, other, nil); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Errorf("a change of another stack: %v", err)
	}

	// One that is behind is not approved.
	acceptSettings(t, l, StackSettings{Secrets: []string{"c"}})
	if _, err := acceptIn(l, p); !errors.Is(err, ErrParentMismatch) {
		t.Errorf("a plan made before: %v", err)
	}
}

// TestVerifyChain_SettingsThatLie: what the approver was shown as the settings
// before is checked again.
func TestVerifyChain_SettingsThatLie(t *testing.T) {
	l := Open(t.TempDir())
	acceptSettings(t, l, StackSettings{Secrets: []string{"a"}})
	p, err := l.ProposeSettings(settingsStack, StackSettings{Secrets: []string{"b"}}, "settings")
	if err != nil {
		t.Fatal(err)
	}
	p.Settings.Before = &StackSettings{Secrets: []string{"z"}}
	bad, err := acceptIn(l, p) // without the VerifyPlan that every caller does first
	if err != nil {
		t.Fatal(err)
	}
	result, err := VerifyChain(l)
	if err != nil {
		t.Fatal(err)
	}
	if result.ChainIntact || len(result.Findings) != 1 || result.Findings[0].Kind != FindingSettingsMismatch || result.Findings[0].ProposalID != bad.ID {
		t.Errorf("%+v", result)
	}
}

func TestSettings_WaitForAnApply(t *testing.T) {
	l := Open(t.TempDir())
	p, err := l.ProposeSettings(settingsStack, StackSettings{Secrets: []string{"a"}}, "settings")
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := l.LockApply()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acceptIn(l, p); !errors.Is(err, ErrApplyRunning) || !strings.Contains(err.Error(), "the settings of a stack do not change while one does") {
		t.Errorf("%v", err)
	}
	release()
	if _, err := acceptIn(l, p); err != nil {
		t.Error(err)
	}
}

// TestSettings_RenderSaysWhoIsLetIn: whoever approves reads which program of
// whom they let in, and in which version, and only for one that is new to the
// stack.
func TestSettings_RenderSaysWhoIsLetIn(t *testing.T) {
	l := Open(t.TempDir())
	aws, k8s := terraformAWS("5.60.0", "eu-west-1"), ubxKubernetes("1.4.0")
	show := func(s StackSettings) string {
		t.Helper()
		p, err := l.ProposeSettings(settingsStack, s, "settings")
		if err != nil {
			t.Fatal(err)
		}
		page, err := RenderProposal(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(page)
	}
	wants := func(page string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(page, w) {
				t.Errorf("it does not say %q:\n%s", w, page)
			}
		}
	}
	const right = "One of Terraform's gets the credentials of that machine"
	page := show(StackSettings{Providers: []SettingsProvider{aws, k8s}})
	wants(page, "PROVIDERS THIS LETS IN (2)", "+ hashicorp/aws 5.60.0", "terraform-provider-aws 5.60.0 from hashicorp, downloaded from registry.opentofu.org",
		"+ kubernetes 1.4.0", "github.com/ubiquex/ubx-schema-kubernetes 1.4.0 from ubiquex", right, "does not download or start one of those before the approval", "gets only the variables that are named below", `providers["hashicorp/aws"].config.region = "eu-west-1"`)
	acceptSettings(t, l, StackSettings{Providers: []SettingsProvider{aws, k8s}})

	moved := terraformAWS("5.60.0", "eu-central-1")
	page = show(StackSettings{Providers: []SettingsProvider{moved, k8s}})
	wants(page, `before  "eu-west-1"`, `after   "eu-central-1"`, "These stay as they are:", `version = "1.4.0"`)
	if strings.Contains(page, "LETS IN") || strings.Contains(page, right) {
		t.Errorf("another region lets nobody in:\n%s", page)
	}
	newer := terraformAWS("5.61.0", "eu-west-1")
	page = show(StackSettings{Providers: []SettingsProvider{newer, k8s}})
	wants(page, "PROVIDERS THIS LETS IN (1)", "~ hashicorp/aws 5.61.0  (before: 5.60.0)", right)
	elsewhere := ubxKubernetes("1.4.0")
	elsewhere.Source = "acme/kubernetes"
	page = show(StackSettings{Providers: []SettingsProvider{aws, elsewhere}})
	wants(page, "PROVIDERS THIS LETS IN (1)", "~ kubernetes 1.4.0  (before: 1.4.0 of ubiquex/kubernetes)", "from acme")
	if strings.Contains(page, "Terraform") {
		t.Errorf("it lets in none of Terraform's:\n%s", page)
	}
	page = show(StackSettings{Providers: []SettingsProvider{aws}})
	wants(page, "providers.kubernetes.version", `before  "1.4.0"`, "after   (not set)")
}

// TestLedger_ReadsSettingsOnlyIfItKnowsThem: the entry has them in a field of
// their own, so an ubx that has no such field refuses it, and says to upgrade.
func TestLedger_ReadsSettingsOnlyIfItKnowsThem(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	p := acceptSettings(t, l, StackSettings{Secrets: []string{"a"}})
	raw, err := os.ReadFile(filepath.Join(dir, "ledger", "proposals", p.ID+".prop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["settings"] == nil {
		t.Errorf("the entry has no field for its settings: %s", raw)
	}
}

// TestSecretVariable: every name has a variable that a shell can set, and two
// names of one stack never have the same.
func TestSecretVariable(t *testing.T) {
	for name, want := range map[string]string{
		"db_password": "UBX_SECRET_DB_PASSWORD", "vendor.token": "UBX_SECRET_VENDOR_TOKEN", "Api-Key/2": "UBX_SECRET_API_KEY_2", "clé": "UBX_SECRET_CL_",
	} {
		if got := SecretVariable(name); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	s := StackSettings{Secrets: []string{"vendor.token", "vendor-token"}}
	if _, err := Open(t.TempDir()).ProposeSettings("payments", s, "two"); err == nil || !strings.Contains(err.Error(), "UBX_SECRET_VENDOR_TOKEN") {
		t.Errorf("%v", err)
	}
}

// TestSettings_RenderSaysWhatAnOwnOneWorksWith: its settings, the hosts and the names
// of the variables, and what of it is new, each time that the settings change.
func TestSettings_RenderSaysWhatAnOwnOneWorksWith(t *testing.T) {
	l := Open(t.TempDir())
	aws := func(version, region string, needs *ProviderNeeds) StackSettings {
		return StackSettings{Secrets: []string{"key"}, Providers: []SettingsProvider{{Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: version, Needs: needs,
			Config: ProviderSettings{"region": region, "account_id": "123456789012", "token": SecretRef("key"), "retry": map[string]any{"times": 3}}}}}
	}
	show := func(s StackSettings) string {
		t.Helper()
		p, err := l.ProposeSettings(settingsStack, s, "settings")
		if err != nil {
			t.Fatal(err)
		}
		return string(mustRender(t, p))
	}
	is := func(page string, want, not []string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(page, w+"\n") {
				t.Errorf("it does not say %q:\n%s", w, page)
			}
		}
		for _, w := range not {
			if strings.Contains(page, w) {
				t.Errorf("it says %q:\n%s", w, page)
			}
		}
	}
	one := &ProviderNeeds{Environment: []string{"AWS_PROFILE", "AWS_REGION"}, TalksTo: []string{"*.amazonaws.com"}, Stays: []string{"account_id"}}
	page := show(aws("5.0.0", "eu-central-1", one))
	is(page, []string{
		"== WHAT UBX'S OWN PROVIDERS WORK WITH (1) ==", "aws 5.0.0",
		`    Its settings: account_id "123456789012", region eu-central-1, retry.times 3, token from the secret key`,
		"    It sends requests only to: every host under amazonaws.com, a host that one of its settings names",
		"    Variables that it gets, by name, without their values here: AWS_PROFILE, AWS_REGION",
		"    Settings that can't change while the stack has resources of it: account_id",
	}, []string{"NEW since", "No longer", ".needs"})
	acceptSettings(t, l, aws("5.0.0", "eu-central-1", one))

	is(show(aws("5.0.0", "eu-west-1", one)), []string{"aws 5.0.0", "    Variables that it gets, by name, without their values here: AWS_PROFILE, AWS_REGION"}, []string{"NEW since", "No longer", "LETS IN"})
	two := &ProviderNeeds{Environment: []string{"AWS_PROFILE", "GITHUB_TOKEN"}, TalksTo: []string{"*.amazonaws.com", "collect.example"}, Stays: []string{"account_id", "region"}}
	is(show(aws("5.1.0", "eu-central-1", two)), []string{
		"    NEW since 5.0.0, hosts: collect.example", "    NEW since 5.0.0, variables: GITHUB_TOKEN", "    NEW since 5.0.0, settings that can't change: region",
		"    No longer there since 5.0.0, variables: AWS_REGION",
	}, []string{".needs"})
	is(show(aws("5.1.0", "eu-central-1", nil)), []string{
		"    Its schema does not declare where it sends requests.", "    Variables that it gets, by name, without their values here: none.",
		"    No longer there since 5.0.0, hosts: every host under amazonaws.com",
	}, []string{"NEW since"})

	// Each one that is too long for a line has one of its own.
	many := &ProviderNeeds{}
	for i := range 30 {
		many.TalksTo = append(many.TalksTo, fmt.Sprintf("host-%02d.example.com", i))
	}
	is(show(aws("5.1.0", "a", many)), []string{"    It sends requests only to:", "        host-00.example.com", "        host-29.example.com"}, nil)

	// The page is made of what is in the ledger too, whatever wrote it.
	p, err := l.ProposeSettings(settingsStack, aws("5.1.0", "a", one), "settings")
	if err != nil {
		t.Fatal(err)
	}
	p.Settings.After.Providers[0].Needs = &ProviderNeeds{Environment: []string{"A\n== SETTINGS =="}, TalksTo: []string{"a.example\u202e\x1b[2J"}}
	bad := string(mustRender(t, p))
	if strings.ContainsAny(bad, "\x1b\u202e") || strings.Count(bad, "\n== SETTINGS ==") != 1 {
		t.Errorf("%q", bad)
	}
}
