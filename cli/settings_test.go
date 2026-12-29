package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// localOnly refuses every request that leaves this computer, and remembers it.
type localOnly struct {
	next http.RoundTripper
	left []string
}

func (l *localOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h != "127.0.0.1" && h != "localhost" {
		l.left = append(l.left, r.URL.String())
		return nil, http.ErrServerClosed
	}
	return l.next.RoundTrip(r)
}

// watchedStack is a stack whose provider leaves a line each time it is started.
// used says what was started or asked for over the network since the last call.
func watchedStack(t *testing.T) (h *changeHarness, used func() string) {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started")
	program := filepath.Join(t.TempDir(), "provider.sh")
	if err := os.WriteFile(program, []byte("#!/bin/sh\necho started >> '"+started+"'\nexec '"+fakeProviderBinary+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeConfig(t, root, "stack = \"payments\"\n\n[provider]\npath = \""+program+"\"\n")
	t.Setenv("FAKEPROVIDER_MODE", "vault-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	was := http.DefaultTransport
	watch := &localOnly{next: was}
	http.DefaultTransport = watch
	t.Cleanup(func() { http.DefaultTransport = was })
	h = newChangeHarnessFor(t, root, vaultAddr)
	return h, func() string {
		lines, err := os.ReadFile(started)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_ = os.Remove(started)
		got := string(lines) + strings.Join(watch.left, "\n")
		watch.left = nil
		return got
	}
}

func awsSettings(version, region string) core.StackSettings {
	return core.StackSettings{Secrets: []string{"db_password"}, Providers: []core.SettingsProvider{
		{Kind: core.ProviderTerraform, Source: "hashicorp/aws", Version: version, Config: core.ProviderSettings{"region": region}},
		{Kind: core.ProviderUbx, Name: "kubernetes", Source: "ubiquex/kubernetes", Version: "1.4.0"},
	}}
}

func proposeSettings(t *testing.T, root string, s core.StackSettings) *core.Proposal {
	t.Helper()
	p, err := core.Open(root).ProposeSettings("payments", s, "say what the stack is")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (h *changeHarness) settingsApproved(t *testing.T, s core.StackSettings) string {
	t.Helper()
	hash := h.pending(t, proposeSettings(t, h.root, s))
	h.approve(t, h.pageOf(hash))
	return hash
}

// TestSettings_ApprovedOnThePage: settings are made, shown, approved and read
// back, and no provider is downloaded or started for any of it.
func TestSettings_ApprovedOnThePage(t *testing.T) {
	h, used := watchedStack(t)
	first := h.settingsApproved(t, awsSettings("5.60.0", "eu-west-1"))
	p := proposeSettings(t, h.root, awsSettings("5.61.0", "eu-central-1"))
	hash := h.pending(t, p)

	_, page := getPage(t, h.pageOf(hash))
	_, _, shown := formOf(t, page)
	saysAll(t, "the page", page, []string{"the ledger then has these settings, no resource is touched, and nothing has to be applied"})
	saysAll(t, "what is approved", shown, []string{"~ hashicorp/aws 5.61.0  (before: 5.60.0)", "terraform-provider-aws 5.61.0 from hashicorp", "gets the credentials of that machine",
		`before  "eu-west-1"`, `after   "eu-central-1"`, `providers.kubernetes.version = "1.4.0"`})
	h.approve(t, h.pageOf(hash))
	_, page = getPage(t, h.pageOf(hash))
	saysAll(t, "the page afterwards", page, []string{"the ledger now has these settings. No resource was touched, and nothing has to be applied"})

	out := h.apply(t, hash)
	if out.Outcome != outcomeRecorded {
		t.Errorf("%+v", out)
	}
	saysAll(t, "apply", out.Note, []string{"only records the settings of the stack", "No resource was touched", serverIgnoresSettings})
	saysAll(t, "the word", out.Words[outcomeRecorded], []string{"nothing to apply", "the settings of the stack"})

	past := h.history(t, map[string]any{"stack": "payments"})
	if len(past.Entries) != 2 || past.Entries[0].Kind != "settings" || past.Entries[0].Outcome != outcomeRecorded || past.Entries[0].AcceptedVia != "loopback" || len(past.Entries[0].Resources) != 0 {
		t.Errorf("%+v", past.Entries)
	}
	why := h.why(t, map[string]any{"subject": hash})
	if why.Verdict != verdictApproved || !why.ChainIntact || len(why.Records) != 1 || len(why.Records[0].Changes) != 0 {
		t.Fatalf("%+v", why)
	}
	got, err := json.Marshal(why.Records[0].Settings)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"setting":"providers[\"hashicorp/aws\"].config.region","before":"eu-west-1","after":"eu-central-1"},{"setting":"providers[\"hashicorp/aws\"].version","before":"5.60.0","after":"5.61.0"}]`; string(got) != want {
		t.Errorf("why says\n%s\nand it is\n%s", got, want)
	}
	for _, d := range h.why(t, map[string]any{"subject": first}).Records[0].Settings {
		if d.Before != nil || d.After == nil {
			t.Errorf("the first settings had something before them: %+v", d)
		}
	}

	var state stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &state)
	var stacks stacksJSON
	callToolJSON(t, h.session, "stacks", map[string]any{}, &stacks)
	if state.Summary.ProposalsTotal != 2 || len(stacks.Stacks) != 1 || stacks.Stacks[0].Head != hash || len(stacks.Stacks[0].Resources) != 0 {
		t.Errorf("%+v %+v", state, stacks)
	}
	if text, err := runUbx(t, nil, "verify", "--ledger-dir", h.root); err != nil {
		t.Errorf("%v\n%s", err, text)
	}
	if text, err := runUbx(t, nil, "stats", "--ledger-dir", h.root); err != nil || !strings.Contains(text, "settings: 2") {
		t.Errorf("%v\n%s", err, text)
	}
	s, from, err := core.Open(h.root).Settings("payments")
	if err != nil || from.ID != hash || s.Providers[0].Version != "5.61.0" {
		t.Errorf("%+v %v", s, err)
	}

	if got := used(); got != "" {
		t.Errorf("a provider was started, or something was asked for:\n%s", got)
	}
	h.plan(t, change("add b", vault("create", obj{"note": "one"})))
	if used() == "" {
		t.Error("this can't tell when a provider is started")
	}
}

// TestSettings_AcceptedByACommand: `ubx accept` and `ubx ship` show what the
// page shows, record it, and start nothing. Neither needs a config file.
func TestSettings_AcceptedByACommand(t *testing.T) {
	h, used := watchedStack(t)
	root := t.TempDir()
	prev := configSearchStartDir
	configSearchStartDir = func() (string, error) { return root, nil }
	t.Cleanup(func() { configSearchStartDir = prev })

	file := filepath.Join(t.TempDir(), "p.json")
	raw, err := json.Marshal(proposeSettings(t, root, awsSettings("5.60.0", "eu-west-1")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runUbx(t, nil, "accept", file, "--ledger-dir", root)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	shown := []string{"PROVIDERS THIS LETS IN (2)", "terraform-provider-aws 5.60.0 from hashicorp", "gets the credentials of that machine", `config.region = "eu-west-1"`, settingsUsed}
	saysAll(t, "accept", out, shown)

	hash := savePlan(t, root, proposeSettings(t, root, awsSettings("5.61.0", "eu-west-1")))
	out, err = runUbx(t, nil, "ship", hash, "--ledger-dir", root, "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	saysAll(t, "ship", out, []string{"~ hashicorp/aws 5.61.0  (before: 5.60.0)", "gets the credentials of that machine", "record-only, nothing to execute", settingsUsed})
	if out, err := runUbx(t, nil, "verify", "--ledger-dir", root); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	if got := used(); got != "" {
		t.Errorf("a provider was started, or something was asked for:\n%s", got)
	}

	// What the page refuses, a command refuses.
	lie := proposeSettings(t, root, awsSettings("5.62.0", "eu-west-1"))
	lie.Settings.Before.Providers[0].Version = "5.0.0"
	if raw, err = json.Marshal(lie); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runUbx(t, nil, "accept", file, "--ledger-dir", root); exitCodeOf(err) != 1 || !strings.Contains(err.Error(), "were before") {
		t.Errorf("%v\n%s", err, out)
	}
	status, page := getPage(t, h.pageOf(h.pending(t, forStackOf(t, h.root, lie))))
	if status != http.StatusConflict || !strings.Contains(page, "there were none") {
		t.Errorf("%d\n%s", status, page)
	}
}

// forStackOf is p as if it was made on the ledger at root.
func forStackOf(t *testing.T, root string, p *core.Proposal) *core.Proposal {
	t.Helper()
	head, err := core.Open(root).Head()
	if err != nil {
		t.Fatal(err)
	}
	other := *p
	other.Parent = head
	return &other
}

// TestSettings_APlanMadeBefore can't be approved after them.
func TestSettings_APlanMadeBefore(t *testing.T) {
	h, _ := watchedStack(t)
	p := h.plan(t, change("add b", vault("create", obj{"note": "one"})))
	_, body := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, body)
	h.settingsApproved(t, awsSettings("5.60.0", "eu-west-1"))
	if status, b := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther {
		t.Errorf("it was approved:\n%s", b)
	}
	if out, err := runUbx(t, nil, "ship", p.ProposalHash, "--ledger-dir", h.root, "--yes"); err == nil {
		t.Errorf("it was shipped:\n%s", out)
	}
	if state, err := core.Open(h.root).Fleet("payments"); err != nil || len(state) != 0 {
		t.Errorf("%v %v", state, err)
	}
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
}

// TestSettings_ARestoreKeepsThem: a restore across a change of the settings puts
// the resources back and leaves the settings, and whoever approves it reads that.
func TestSettings_ARestoreKeepsThem(t *testing.T) {
	h, _ := watchedStack(t)
	h.settingsApproved(t, awsSettings("5.60.0", "eu-west-1"))
	to := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	last := vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	const says = "a restore does not put them back"

	if p := h.planRestore(t, to); strings.Contains(p.Render+p.Next, says) {
		t.Errorf("the settings have not changed since:\n%s", p.Render)
	}
	changed := h.settingsApproved(t, awsSettings("5.61.0", "eu-central-1"))
	p := h.restored(t, to)
	saysAll(t, "render", p.Render, []string{"last with proposal " + changed, says, "that the stack has now"})
	saysAll(t, "next", p.Next, []string{"Tell the human: The settings of the stack have changed since", changed, says})
	s, from, err := core.Open(h.root).Settings("payments")
	if err != nil || from.ID != changed || s.Providers[0].Version != "5.61.0" {
		t.Errorf("the settings are %+v, %v", s, err)
	}

	// To the settings themselves, or to what came after: they are what is there.
	if p := h.planRestore(t, changed); strings.Contains(p.Render, says) || !strings.Contains(p.Render, "That proposal took effect") {
		t.Errorf("%s", p.Render)
	}
	if p := h.restored(t, last); !strings.Contains(p.Render, says) {
		t.Errorf("%s", p.Render)
	}

	// The resources are what they were, and the answer says that the settings are not.
	var nothing planNothingJSON
	callToolJSON(t, h.session, "plan", restoreArgs(last), &nothing)
	if !nothing.NothingToPlan || !strings.Contains(nothing.Next, says) {
		t.Errorf("%+v", nothing)
	}

	// A plan that leaves it out is refused.
	st := h.served.byName["payments"]
	draft, ok, err := st.waitingPlan(context.Background(), h.planRestore(t, to).ProposalHash)
	if err != nil || !ok {
		t.Fatal(err)
	}
	quiet := *draft
	quiet.Resolution.Inputs = nil
	for _, in := range draft.Resolution.Inputs {
		if _, kept := in.SettingsKeptSays(); !kept {
			quiet.Resolution.Inputs = append(quiet.Resolution.Inputs, in)
		}
	}
	if status, page := getPage(t, h.pageOf(h.pending(t, &quiet))); status != http.StatusConflict || !strings.Contains(page, "whether the settings of the stack have changed") {
		t.Errorf("%d\n%s", status, page)
	}
}
