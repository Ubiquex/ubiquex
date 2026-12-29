package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-383. An agent proposes the settings of a stack, and a person approves them
// on the page.

// published is the registry and the releases that plan asks which versions there
// are. It has nothing to download.
type published struct {
	mu       sync.Mutex
	versions map[string][]string // by <publisher>/<name>, or the repo of a schema
	status   int                 // if it is set, the answer to everything
	asked    []string
	held     chan struct{} // if it is set, nothing is answered before it is closed
}

func newPublished(t *testing.T) *published {
	t.Helper()
	p := &published{versions: map[string][]string{}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	t.Setenv("UBX_REGISTRY_VERSIONS_API_BASE", srv.URL+"/v1/providers")
	t.Setenv("UBX_SCHEMA_RELEASES_API_BASE", srv.URL)
	return p
}

func (p *published) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.asked = append(p.asked, r.Method+" "+r.URL.RequestURI())
	held, status := p.held, p.status
	p.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-r.Context().Done():
			return
		}
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var answer any
	if name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/providers/"), "/versions"); ok && p.versions[name] != nil {
		var each []obj
		for _, v := range p.versions[name] {
			each = append(each, obj{"version": v})
		}
		answer = obj{"versions": each}
	}
	if name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/releases"); ok && p.versions[name] != nil {
		var each []obj
		for _, v := range p.versions[name] {
			each = append(each, obj{"tag_name": "v" + v, "assets": []obj{{"name": "snapshot.tar.gz"}, {"name": "SHA256SUMS"}}})
		}
		answer = each
	}
	if answer == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// has publishes versions, and forgets who asked before.
func (p *published) has(versions map[string][]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.versions, p.status, p.held, p.asked = versions, 0, nil, nil
}

func (p *published) answers(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status = status
}

func (p *published) wasAsked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	asked := p.asked
	p.asked = nil
	slices.Sort(asked)
	return asked
}

func settingsArgs(stack string, settings obj) obj {
	return obj{"stack": stack, "summary": "say what the stack is", "settings": settings}
}

func (h *changeHarness) planSettings(t *testing.T, settings obj) planJSON {
	t.Helper()
	var out planJSON
	callToolJSON(t, h.session, "plan", settingsArgs("payments", settings), &out)
	return out
}

func (h *changeHarness) settingsRefused(t *testing.T, settings obj) string {
	t.Helper()
	return callToolError(t, h.session, "plan", settingsArgs("payments", settings))
}

// settled is planSettings, and a person has approved it.
func (h *changeHarness) settled(t *testing.T, settings obj) planJSON {
	t.Helper()
	p := h.planSettings(t, settings)
	h.approveAll(t, p)
	return p
}

func (h *changeHarness) settingsNow(t *testing.T) *settingsJSON {
	t.Helper()
	var out stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments"}, &out)
	if out.Settings == nil {
		t.Fatal("state shows no settings")
	}
	return out.Settings
}

// servedWithSettings is a server on a stack with both kinds of provider.
func servedWithSettings(t *testing.T) (*recordedStack, *changeHarness) {
	t.Helper()
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1", "retries": 3}))
	return s, s.served(t)
}

// TestPlanSettings_OneAfterTheOther: each change says only what it is about, and
// the rest stays.
func TestPlanSettings_OneAfterTheOther(t *testing.T) {
	s, h := servedWithSettings(t)
	h.applied(t, widgetAs("create", "a", "prod"), vaultAs("b", "create", obj{"note": "one"}))
	s.started(t)
	s.configured(t)
	region := func(r string) core.ProviderSettings { return core.ProviderSettings{"region": r} }

	is := func(what string, p planJSON, widgets settingsProviderJSON, others map[string]settingsProviderJSON, secrets ...string) {
		t.Helper()
		want := maps.Clone(others)
		want["acme/widgets"] = widgets
		got := h.settingsNow(t)
		if got.ProposalID != p.ProposalHash {
			t.Errorf("%s: the settings are from %s, want %s", what, got.ProposalID, p.ProposalHash)
		}
		if !reflect.DeepEqual(asJSON(t, got.Providers), asJSON(t, want)) || !slices.Equal(got.Secrets, secrets) {
			t.Errorf("%s:\n%s %q\nwant\n%s %q", what, asJSON(t, got.Providers), got.Secrets, asJSON(t, want), secrets)
		}
	}
	vault := map[string]settingsProviderJSON{"vault": {Source: "ubiquex/vault", Version: "1.4.0"}}

	p := h.planSettings(t, obj{"providers": obj{"acme/widgets": obj{"version": "1.5.0"}}})
	if p.Kind != core.KindSettings || p.BlastRadius != (core.BlastRadius{}) {
		t.Errorf("%+v", p)
	}
	saysAll(t, "render", p.Render, []string{"PROVIDERS THIS LETS IN (1)", "~ acme/widgets 1.5.0  (before: 1.4.0)"})
	saysAll(t, "next", p.Next, []string{p.ApprovalURL, "nothing has to be applied", "call schema", "plan the next change", "You cannot approve it yourself"})
	saysAll(t, "apply before", h.applyError(t, p.ProposalHash), []string{"nobody has", "approve"})
	h.approveAll(t, p)
	is("another version", p, settingsProviderJSON{Version: "1.5.0", Config: core.ProviderSettings{"region": "eu-west-1", "retries": 3}}, vault, "db_password", "vendor.token")
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeRecorded || !strings.Contains(out.Note, settingsUsed) {
		t.Errorf("%+v", out)
	}
	if got := s.started(t); got != "" {
		t.Errorf("%s was started", got)
	}
	if got := h.versions(t); got != "acme/widgets 1.5.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}

	p = h.settled(t, obj{"providers": obj{"acme/widgets": obj{"config": region("eu-central-1")}}})
	is("another region", p, settingsProviderJSON{Version: "1.5.0", Config: region("eu-central-1")}, vault, "db_password", "vendor.token")
	if strings.Contains(p.Render, "LETS IN") {
		t.Errorf("another region lets nobody in:\n%s", p.Render)
	}
	h.applied(t, widgetAs("modify", "a", "test"))
	if got := s.configured(t); !slices.Equal(got, []string{`{"region":"eu-central-1"}`}) {
		t.Errorf("the provider was configured with %s", got)
	}

	s.published.has(map[string][]string{"hashicorp/random": {"3.6.0", "3.6.2"}})
	p = h.settled(t, obj{"providers": obj{"hashicorp/random": obj{}}})
	more := maps.Clone(vault)
	more["hashicorp/random"] = settingsProviderJSON{Version: "3.6.2"}
	is("one more", p, settingsProviderJSON{Version: "1.5.0", Config: region("eu-central-1")}, more, "db_password", "vendor.token")

	p = h.settled(t, obj{"providers": obj{"hashicorp/random": nil}})
	is("one less", p, settingsProviderJSON{Version: "1.5.0", Config: region("eu-central-1")}, vault, "db_password", "vendor.token")

	p = h.settled(t, obj{"secrets": obj{"add": []string{"api.key"}, "remove": []string{"vendor.token"}}})
	is("another secret", p, settingsProviderJSON{Version: "1.5.0", Config: region("eu-central-1")}, vault, "api.key", "db_password")

	h.settled(t, obj{"known_dependents": obj{"add": []string{"/stacks/web", "s3://acme-ledgers/dns"}}, "k8s_audit": obj{"cluster": "prod", "region": "eu-west-1"}})
	h.settled(t, obj{"known_dependents": obj{"remove": []string{"/stacks/web"}}, "k8s_audit": obj{"region": "eu-central-1"}})
	if got := h.settingsNow(t); !slices.Equal(got.KnownDependents, []string{"s3://acme-ledgers/dns"}) || got.K8sAudit == nil || *got.K8sAudit != (core.K8sAudit{Cluster: "prod", Region: "eu-central-1"}) {
		t.Errorf("%+v %+v", got, got.K8sAudit)
	}
	p = h.settled(t, obj{"k8s_audit": nil})
	is("no audit log", p, settingsProviderJSON{Version: "1.5.0", Config: region("eu-central-1")}, vault, "api.key", "db_password")
	if got := h.settingsNow(t); got.K8sAudit != nil {
		t.Errorf("%+v", got.K8sAudit)
	}

	for what, settings := range map[string]obj{
		"nothing":               {},
		"what is there already": {"providers": obj{"acme/widgets": obj{"version": "1.5.0"}, "vault": obj{}}, "secrets": obj{"add": []string{"db_password"}}},
		"with the registry":     {"providers": obj{"registry.terraform.io/acme/widgets": obj{"version": "v1.5.0"}}},
	} {
		var none planNothingJSON
		callToolJSON(t, h.session, "plan", settingsArgs("payments", settings), &none)
		if !none.NothingToPlan || !strings.Contains(none.Next, "has these settings already") {
			t.Errorf("%s: %+v", what, none)
		}
	}
	// It is still needed, and the ledger says for what.
	saysAll(t, "without vault", h.settingsRefused(t, obj{"providers": obj{"vault": nil}}), []string{"payments.fake_vault.b still needs it"})
	if out, err := s.run(t, "verify"); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestPlanSettings_WhichVersions: what is asked, and what an agent is told of
// the answer. Only a provider that is new or gets another version is asked for.
func TestPlanSettings_WhichVersions(t *testing.T) {
	s, h := servedWithSettings(t)
	const schemas = "ubiquex/ubx-schema-"
	there := map[string][]string{
		"hashicorp/random": {"3.6.2", "3.10.0", "3.9.0", "4.0.0-beta1", "3.1.0", "3.2.0", "3.3.0"},
		schemas + "aws":    {"0.2.0", "0.10.0"},
		"acme/widgets":     {"1.4.0", "1.6.0"},
	}
	s.published.has(there)
	provider := func(name string, p any) obj { return obj{"providers": obj{name: p}} }

	p := h.planSettings(t, obj{"providers": obj{"hashicorp/random": obj{}, "aws": obj{}, "acme/widgets": obj{"config": obj{"region": "eu-central-1"}}}})
	saysAll(t, "render", p.Render, []string{"+ hashicorp/random 3.10.0", "+ aws 0.10.0", "github.com/ubiquex/ubx-schema-aws 0.10.0"})
	saysAll(t, "next", p.Next, []string{"the newest one, 3.10.0", "the newest one, 0.10.0"})
	if got, want := s.published.wasAsked(), []string{"GET /repos/" + schemas + "aws/releases?per_page=100", "GET /v1/providers/hashicorp/random/versions"}; !slices.Equal(got, want) {
		t.Errorf("it asked %q, want %q", got, want)
	}
	if strings.Contains(p.Render, "newest") {
		t.Errorf("what was looked up is on the page:\n%s", p.Render)
	}
	p = h.planSettings(t, provider("hashicorp/random", obj{"version": "3.6.2"}))
	if !strings.Contains(p.Render, "+ hashicorp/random 3.6.2") || strings.Contains(p.Next, "newest") || strings.Contains(p.Next, "nobody checked") {
		t.Errorf("%s\n%s", p.Next, p.Render)
	}

	newest := "3.10.0, 3.9.0, 3.6.2, 3.3.0, 3.2.0"
	for name, c := range map[string]struct {
		settings obj
		says     []string
	}{
		"a version that is not there": {provider("hashicorp/random", obj{"version": "3.99.0"}), []string{`no version "3.99.0" of hashicorp/random`, "registry.opentofu.org are " + newest}},
		"no exact version":            {provider("hashicorp/random", obj{"version": "latest"}), []string{`no version "latest"`, newest}},
		"a range":                     {provider("hashicorp/random", obj{"version": "~> 3.6"}), []string{`"~> 3.6"`, newest}},
		"another one of what is there": {provider("acme/widgets", obj{"version": "1.9.0"}),
			[]string{`no version "1.9.0" of acme/widgets`, "1.6.0, 1.5.0, 1.4.0"}},
		"one of ubx's own":            {provider("aws", obj{"version": "0.3.0"}), []string{`no version "0.3.0" of aws`, "github.com/ubiquex/ubx-schema-aws are 0.10.0, 0.2.0"}},
		"a path for a version":        {provider("aws", obj{"version": "../../../user"}), []string{`"../../../user"`, "0.10.0, 0.2.0"}},
		"no such provider":            {provider("hashicorp/ramdon", obj{}), []string{"no provider hashicorp/ramdon at registry.opentofu.org"}},
		"not one of ubx's own":        {provider("helm", obj{}), []string{"no provider helm of ubx's own", "hashicorp/helm"}},
		"a schema of somebody else's": {provider("aws", obj{"source": "acme/aws"}), []string{"github.com/acme/ubx-schema-aws has no schema"}},
		"two of them":                 {obj{"providers": obj{"helm": obj{}, "hashicorp/ramdon": obj{}}}, []string{"hashicorp/helm", "hashicorp/ramdon at"}},
	} {
		got := h.settingsRefused(t, c.settings)
		saysAll(t, name, got, c.says)
		for _, asked := range s.published.wasAsked() {
			if strings.Contains(asked, "..") || strings.Contains(asked, "user") {
				t.Errorf("%s: it asked %s", name, asked)
			}
		}
	}

	unreachable := func(how string, says string) {
		t.Helper()
		p := h.planSettings(t, provider("hashicorp/random", obj{"version": "3.99.0"}))
		saysAll(t, how+", next", p.Next, []string{"nobody checked that hashicorp/random has a version 3.99.0", "registry.opentofu.org could not be asked", says})
		if strings.Contains(p.Render, "checked that") {
			t.Errorf("what was not looked up is on the page:\n%s", p.Render)
		}
		saysAll(t, how, h.settingsRefused(t, provider("hashicorp/random", obj{})), []string{"could not be asked which versions there are of hashicorp/random", "Give an exact version"})
		saysAll(t, how, h.settingsRefused(t, provider("aws", obj{})), []string{"github.com/ubiquex/ubx-schema-aws could not be asked", "Give an exact version"})
		saysAll(t, how, h.settingsRefused(t, provider("hashicorp/random", obj{"version": "3"})), []string{`"3" is not an exact version`})
		// The mirror has it.
		if p := h.planSettings(t, provider("acme/widgets", obj{"version": "1.5.0"})); strings.Contains(p.Next, "nobody checked") {
			t.Errorf("%s: %s", how, p.Next)
		}
	}
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusBadGateway} {
		s.published.answers(status)
		unreachable(fmt.Sprint(status), http.StatusText(status))
	}
	s.published.has(there)
	s.published.held = make(chan struct{})
	h.served.askVersionsFor = 50 * time.Millisecond
	unreachable("slow", "it did not answer in time")
	close(s.published.held)

	if got := s.started(t); got != "" {
		t.Errorf("%s was started", got)
	}
	if cached, _ := os.ReadDir(filepath.Join(os.Getenv("HOME"), ".ubx")); len(cached) > 0 {
		t.Errorf("something was downloaded: %v", cached)
	}
}

// TestPlanSettings_TheNewestInAMirror, if the place that it stands for can't be
// asked. A provider in it can be used without that.
func TestPlanSettings_TheNewestInAMirror(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, core.StackSettings{Secrets: []string{"db_password"}})
	s.published.answers(http.StatusBadGateway)
	p := s.served(t).planSettings(t, obj{"providers": obj{"acme/widgets": obj{}, "vault": obj{}}})
	saysAll(t, "render", p.Render, []string{"+ acme/widgets 1.5.0", "+ vault 1.5.0"})
	saysAll(t, "next", p.Next, []string{"The plan has 1.5.0, the newest in the mirror on this machine", "registry.opentofu.org could not be asked", "github.com/ubiquex/ubx-schema-vault could not be asked"})
}

// TestPlanSettings_WhatIsRefused names no program on the disk, has no value of a
// secret and says no other variable for one, however it is written. No value
// that could be a secret is repeated.
func TestPlanSettings_WhatIsRefused(t *testing.T) {
	const value = "made-up-value-77d1"
	s, h := servedWithSettings(t)
	widgets := func(p obj) obj { return obj{"providers": obj{"acme/widgets": p}} }
	named := func(name string, p any) obj { return obj{"providers": obj{name: p}} }
	own := func(p obj) obj { return obj{"providers": obj{"vault": p}} }
	program := filepath.Join(t.TempDir(), "provider")
	writeFile(t, program, "#!/bin/sh\ntouch "+program+".ran\n")

	const noProgram = "A program on this computer can't be"
	for name, c := range map[string]struct {
		settings obj
		says     []string
	}{
		"a program by its path":        {named(program, obj{"version": "1.0.0"}), []string{noProgram}},
		"a path from here":             {named("./provider", obj{"version": "1.0.0"}), []string{noProgram}},
		"a path from above":            {named("../provider", obj{"version": "1.0.0"}), []string{noProgram}},
		"a path from home":             {named("~/provider", obj{"version": "1.0.0"}), []string{noProgram}},
		"a file address":               {named("file://"+program, obj{"version": "1.0.0"}), []string{noProgram}},
		"a path on Windows":            {named(`C:\bin\provider.exe`, obj{"version": "1.0.0"}), []string{noProgram}},
		"a path as the source":         {own(obj{"source": program}), []string{noProgram}},
		"a path as somebody's source":  {named("tool", obj{"source": program, "version": "1.0.0"}), []string{noProgram}},
		"a path as Terraform's source": {widgets(obj{"source": program}), []string{"called by its source"}},
		"the member path":              {widgets(obj{"path": program}), []string{noProgram, `"path"`}},
		"the member path of ubx's own": {own(obj{"path": program}), []string{noProgram}},
		"a member beside providers":    {obj{"provider": obj{"path": program}}, []string{`"provider"`, "It takes"}},
		"a path as the version":        {widgets(obj{"version": program}), []string{"there is no version"}},
		"a name with an address":       {named("https://example.com/acme/tool", obj{"version": "1.0.0"}), []string{noProgram}},
		"another registry":             {named("example.com/acme/tool", obj{"version": "1.0.0"}), []string{"example.com", "downloads only from"}},
		"letters that aren't Latin":    {named("hаshicorp/aws", obj{"version": "1.0.0"}), []string{noProgram}},

		"a variable for a secret":        {obj{"secrets": obj{"add": []any{obj{"name": "db", "env": "AWS_SECRET_ACCESS_KEY"}}}}, []string{"It takes"}},
		"secrets as a table":             {obj{"secrets": obj{"db_password": obj{"env": "AWS_SECRET_ACCESS_KEY"}}}, []string{`"db_password"`, "It takes"}},
		"a variable as the name":         {obj{"secrets": obj{"add": []string{"$AWS_SECRET_ACCESS_KEY"}}}, []string{"can't be the name of a secret"}},
		"a variable in a reference":      {widgets(obj{"config": obj{"token": obj{"$secret": obj{"name": "db_password", "env": "HOME"}}}}), []string{"$secret"}},
		"another reference":              {widgets(obj{"config": obj{"region": obj{"$env": "AWS_SECRET_ACCESS_KEY"}}}), []string{"$env"}},
		"a secret that is not there":     {widgets(obj{"config": obj{"token": obj{"$secret": obj{"name": "other"}}}}), []string{`"other", which is not in secrets`}},
		"one that is taken away":         {obj{"providers": obj{"acme/widgets": obj{"config": obj{"token": obj{"$secret": obj{"name": "vendor.token"}}}}}, "secrets": obj{"remove": []string{"vendor.token"}}}, []string{`"vendor.token", which is not in secrets`}},
		"a value of a secret":            {widgets(obj{"config": obj{"access_token": value}}), []string{"access_token is written out", "$secret"}},
		"a value further down":           {widgets(obj{"config": obj{"login": []any{obj{"client_secret": value}}}}), []string{"client_secret is written out"}},
		"a value in a string":            {widgets(obj{"config": obj{"extra": `{"password":"` + value + `"}`}}), []string{"password is written out"}},
		"a value in an address":          {widgets(obj{"config": obj{"endpoint": "https://ubx:" + value + "@example.com"}}), []string{"has a password in an address"}},
		"a region for one of ubx's own":  {own(obj{"config": obj{"region": "eu-west-1"}}), []string{"fixed by the schema that its version names", "Terraform's provider takes settings such as a region", "hashicorp/aws"}},
		"config that is no object":       {widgets(obj{"config": "eu-west-1"}), []string{"config is not an object"}},
		"a provider that is a version":   {named("acme/widgets", "1.5.0"), []string{`It takes {"version"`}},
		"a provider that is not there":   {named("acme/other", nil), []string{"does not have it", "acme/widgets, vault"}},
		"two with one name":              {named("other/widgets", obj{"version": "1.0.0"}), []string{"can have only one"}},
		"one twice":                      {obj{"providers": obj{"acme/widgets": obj{}, "registry.opentofu.org/acme/widgets": obj{}}}, []string{"has acme/widgets twice"}},
		"a secret that is not there now": {obj{"secrets": obj{"remove": []string{"other"}}}, []string{`"other"`, "db_password, vendor.token"}},
		"one to add and to remove":       {obj{"secrets": obj{"add": []string{"db_password"}, "remove": []string{"db_password"}}}, []string{"both adds and removes"}},
		"a dependent from here":          {obj{"known_dependents": obj{"add": []string{"../web"}}}, []string{"whole address"}},
		"credentials of a store":         {obj{"known_dependents": obj{"add": []string{"s3://acme-ledgers/web?secret=" + value}}}, []string{"credentials"}},
		"an audit log without a cluster": {obj{"k8s_audit": obj{"region": "eu-west-1"}}, []string{"no cluster"}},
		"something else in it":           {obj{"k8s_audit": obj{"cluster": "a", "path": program}}, []string{`"path"`}},
	} {
		t.Run(name, func(t *testing.T) {
			got := h.settingsRefused(t, c.settings)
			saysAll(t, "plan", got, c.says)
			if strings.Contains(got, value) {
				t.Errorf("it repeats the value: %s", got)
			}
		})
	}
	saysAll(t, "with a change", callToolError(t, h.session, "plan", obj{"stack": "payments", "summary": "both", "settings": obj{}, "change": obj{}}), []string{"change and settings were given"})
	if waiting := h.served.byName["payments"].waitingPlans(t); len(waiting) > 0 {
		t.Errorf("%q wait", waiting)
	}
	if _, err := os.Stat(program + ".ran"); err == nil || s.started(t) != "" {
		t.Error("a program was started")
	}
}

// TestPlanSettings_SaysWhatFollows: a secret without a value, approved changes
// that nothing applies then, and a config file that is in the way.
func TestPlanSettings_SaysWhatFollows(t *testing.T) {
	_, h := servedWithSettings(t)
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	waits := h.planFor(t, widgetAs("create", "a", "prod"))
	h.planFor(t, vaultAs("b", "modify", obj{"note": "two"}))
	t.Setenv("UBX_SECRET_DB_PASSWORD", "made-up-db-password-41c7")

	p := h.planSettings(t, obj{"providers": obj{"acme/widgets": obj{"version": "1.5.0"}}, "secrets": obj{"add": []string{"api.key"}}})
	if !slices.Equal(p.SecretsNotSet, []string{"api.key", "vendor.token"}) {
		t.Errorf("%q", p.SecretsNotSet)
	}
	if want := []core.UnappliedChange{{Address: "payments.fake_widget.a", Op: core.OpCreate, ProposalID: waits}}; !reflect.DeepEqual(p.UnappliedChanges, want) {
		t.Errorf("%+v, want %+v", p.UnappliedChanges, want)
	}
	saysAll(t, "next", p.Next, []string{"UBX_SECRET_API_KEY, UBX_SECRET_VENDOR_TOKEN are not set", "restart loses a plan", "proposal " + waits + " is to create payments.fake_widget.a", "Apply them first, or plan them again"})
	if strings.Contains(p.Next, "config file") || strings.Contains(p.Next, "made-up") {
		t.Error(p.Next)
	}
	// Taken away, it is as if it had another version.
	if p := h.planSettings(t, obj{"providers": obj{"acme/widgets": nil}}); len(p.UnappliedChanges) != 1 || p.UnappliedChanges[0].ProposalID != waits {
		t.Errorf("%+v", p.UnappliedChanges)
	}
	if p := h.planSettings(t, obj{"providers": obj{"acme/widgets": obj{"config": obj{"region": "eu-central-1"}}}}); len(p.UnappliedChanges) != 0 {
		t.Errorf("another region stops %+v", p.UnappliedChanges)
	}

	h.approveAll(t, h.planSettings(t, obj{"providers": obj{"acme/widgets": obj{"version": "1.5.0"}}}))
	saysAll(t, "apply", h.applyError(t, waits), []string{core.ErrOtherProviderVersion.Error()})
	if p := h.planSettings(t, obj{"secrets": obj{"add": []string{"api.key"}}}); len(p.UnappliedChanges) != 0 {
		t.Errorf("it names one that is refused already: %+v", p.UnappliedChanges)
	}
}

// TestPlanSettings_OfAStackFromBefore, which has entries in its ledger and its
// providers in a config file. Its name stays.
func TestPlanSettings_OfAStackFromBefore(t *testing.T) {
	s := newRecordedStack(t)
	writeConfig(t, s.root, "stack = \"payments\"\n[thirdparty_providers]\n\"acme/widgets\" = \"1.4.0\"\n[providers.vault]\nsource = \"ubiquex/vault\"\nversion = \"1.4.0\"\n[secrets]\ndb_password = { env = \"DB_PASSWORD\" }\n")
	h := s.served(t)
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	var state stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments"}, &state)
	if state.Settings != nil {
		t.Errorf("%+v", state.Settings)
	}

	saysAll(t, "without what is needed", h.settingsRefused(t, obj{"providers": obj{"acme/widgets": obj{"version": "1.4.0"}}}), []string{"leave out the provider vault", "payments.fake_vault.b still needs it"})
	p := h.planSettings(t, obj{"providers": obj{"vault": obj{"version": "1.5.0"}}})
	saysAll(t, "next", p.Next, []string{"what they have to do after the approval", "thirdparty_providers", "providers.vault.version", "secrets.db_password", "Remove from the file what is named here"})
	h.approveAll(t, p)
	writeConfig(t, s.root, "")
	if got := h.versions(t); got != "vault 1.5.0" {
		t.Errorf("schema answers from %s", got)
	}
	h.applied(t, vaultAs("b", "modify", obj{"note": "two"}))
}

// TestPlanSettings_OtherOnesAreApprovedMeanwhile, while the versions are looked
// up. A plan of what the stack had before would undo them.
func TestPlanSettings_OtherOnesAreApprovedMeanwhile(t *testing.T) {
	s, h := servedWithSettings(t)
	s.published.has(map[string][]string{"hashicorp/random": {"3.6.2"}})
	held := make(chan struct{})
	s.published.held = held
	newer := s.proposed(t, s.settings("1.5.0", "1.4.0", nil))
	done := make(chan string, 1)
	go func() {
		res := callTool(t, h.session, "plan", settingsArgs("payments", obj{"providers": obj{"hashicorp/random": obj{}}}))
		done <- toolTextContent(t, res)
	}()
	for deadline := time.Now().Add(10 * time.Second); len(s.published.wasAsked()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nobody was asked")
		}
	}
	if out, err := runUbx(t, nil, "accept", newer, "--ledger-dir", s.root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	close(held)
	if got := <-done; !strings.Contains(got, errSettingsChanged.Error()) {
		t.Error(got)
	}
	if waiting := h.served.byName["payments"].waitingPlans(t); len(waiting) > 0 {
		t.Errorf("%q wait", waiting)
	}
}

// TestPlanSettings_NothingRunsBeforeTheApproval: a provider that nobody approved
// is not started or downloaded by any tool or by the page, while others wait
// beside it or are used. The providers that the stack has can be. And an agent
// can't approve settings itself.
func TestPlanSettings_NothingRunsBeforeTheApproval(t *testing.T) {
	const value = "made-up-db-password-41c7"
	t.Setenv("UBX_SECRET_DB_PASSWORD", value)
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	h := s.served(t)
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	s.started(t)
	s.published.has(map[string][]string{"hashicorp/random": {"3.6.2"}})

	p := h.planSettings(t, obj{"providers": obj{
		"acme/widgets":     obj{"version": "1.5.0", "config": obj{"token": obj{"$secret": obj{"name": "db_password"}}}},
		"vault":            obj{"version": "1.5.0"},
		"hashicorp/random": obj{},
	}})
	h.planSettings(t, obj{"providers": obj{"acme/widgets": obj{"version": "1.5.0"}}})
	getPage(t, p.ApprovalURL)
	_, body := getPage(t, p.ApprovalURL)
	why := toolTextContent(t, callTool(t, h.session, "why", obj{"stack": "payments", "subject": p.ProposalHash}))
	h.applyError(t, p.ProposalHash)
	if got := s.started(t); got != "" {
		t.Errorf("%s was started", got)
	}
	if got := h.versions(t); got != "acme/widgets 1.4.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	h.plan(t, change("a change", widgetAs("create", "a", "prod")))
	h.scan(t, nil)
	state := toolTextContent(t, callTool(t, h.session, "state", obj{"stack": "payments"}))
	if got := s.started(t); got != "vault/1.4.0" {
		t.Errorf("%s was started", got)
	}
	if got := s.published.wasAsked(); !slices.Equal(got, []string{"GET /repos/ubiquex/ubx-schema-vault/releases?per_page=100", "GET /v1/providers/acme/widgets/versions", "GET /v1/providers/acme/widgets/versions", "GET /v1/providers/hashicorp/random/versions"}) {
		t.Errorf("something else was asked for: %q", got)
	}
	if entries, _ := os.ReadDir(filepath.Join(os.Getenv("HOME"), ".ubx")); len(entries) > 0 {
		t.Errorf("something was downloaded: %v", entries)
	}

	// No tool approves it, and nobody can without the page.
	for _, headers := range []map[string]string{{"Origin": ""}, {"Origin": "http://evil.example"}, {"Sec-Fetch-Site": "cross-site"}} {
		rh, token, _ := formOf(t, body)
		if status, _ := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, headers); status != http.StatusForbidden {
			t.Errorf("%v: status %d", headers, status)
		}
	}
	if got := h.settingsNow(t); got.Providers["acme/widgets"].Version != "1.4.0" {
		t.Errorf("%+v", got)
	}

	h.approveAll(t, p)
	after := toolTextContent(t, callTool(t, h.session, "state", obj{"stack": "payments"}))
	saysAll(t, "state", after, []string{`"token":{"$secret":{"name":"db_password"}}`})
	for what, text := range map[string]string{"the page": body, "why": why, "state": state + after, "render": p.Render + p.Next} {
		if strings.Contains(text, value) {
			t.Errorf("%s has the value of a secret:\n%s", what, text)
		}
	}
}
