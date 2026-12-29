package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-390. The server takes what a stack is from its ledger, for each call.

// served is a server on s, whose ledger has settings already.
func (s *recordedStack) served(t *testing.T) *changeHarness {
	t.Helper()
	return newChangeHarnessFor(t, s.root, vaultAddr)
}

// approveOn has a person approve settings on h's page.
func (s *recordedStack) approveOn(t *testing.T, h *changeHarness, settings core.StackSettings) string {
	t.Helper()
	p, err := s.ledger().ProposeSettings("payments", settings, "say what the stack is")
	if err != nil {
		t.Fatal(err)
	}
	hash := h.pending(t, p)
	h.approve(t, h.pageOf(hash))
	return hash
}

// planFor is a change planned and approved on the page.
func (h *changeHarness) planFor(t *testing.T, resources ...any) string {
	t.Helper()
	p := h.plan(t, change("a change", resources...))
	h.approveAll(t, p)
	return p.ProposalHash
}

// applied is planFor, and the change has been applied.
func (h *changeHarness) applied(t *testing.T, resources ...any) string {
	t.Helper()
	hash := h.planFor(t, resources...)
	if out := h.apply(t, hash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	return hash
}

func (h *changeHarness) schema(t *testing.T) schemaListJSON {
	t.Helper()
	var out schemaListJSON
	callToolJSON(t, h.session, "schema", map[string]any{"stack": "payments"}, &out)
	return out
}

// versions are the providers that schema answers from.
func (h *changeHarness) versions(t *testing.T) string {
	t.Helper()
	var got []string
	for _, p := range h.schema(t).Providers {
		got = append(got, p.Source+" "+p.Version)
	}
	slices.Sort(got)
	return strings.Join(got, ", ")
}

func (h *changeHarness) scan(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	all := map[string]any{"stack": "payments"}
	for k, v := range args {
		all[k] = v
	}
	return callTool(t, h.session, "scan", all)
}

// TestMCPSettings_WithoutAConfigFile: every tool on a stack that has its
// settings in its ledger, with a provider of either kind.
func TestMCPSettings_WithoutAConfigFile(t *testing.T) {
	for where, remote := range map[string]bool{"here": false, "in a remote store": true} {
		t.Run(where, func(t *testing.T) {
			s := newRecordedStack(t)
			if remote {
				s.inARemoteStore(t)
			}
			s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1"}))
			if remote {
				// A store can't be opened without the name yet (UBI-384).
				writeConfig(t, s.root, "stack = \"payments\"\n[ledger]\nstore = \"mem://acme-ledger\"\n")
			}
			h := s.served(t)

			var stacks stacksJSON
			callToolJSON(t, h.session, "stacks", map[string]any{}, &stacks)
			if len(stacks.Stacks) != 1 || stacks.Stacks[0].Name != "payments" {
				t.Fatalf("%+v", stacks)
			}
			if got := s.started(t); got != "" {
				t.Errorf("%s was started", got)
			}
			if got := h.versions(t); got != "acme/widgets 1.4.0, vault 1.4.0" {
				t.Errorf("schema answers from %s", got)
			}
			if got := h.schema(t).Secrets; !slices.Equal(got, []string{"db_password", "vendor.token"}) {
				t.Errorf("schema lists the secrets %q", got)
			}

			created := h.applied(t, vaultAs("b", "create", obj{"note": "one"}), widgetAs("create", "a", "prod"))
			if got := s.configured(t); !slices.Equal(got, []string{`{"region":"eu-west-1"}`}) {
				t.Errorf("apply configured the provider with %s", got)
			}
			if inAPIAs(t, "b")["note"] != "one" {
				t.Errorf("the provider has %v", inAPIAs(t, "b"))
			}
			var state stateJSON
			callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &state)
			if len(state.Resources) != 2 {
				t.Errorf("%+v", state)
			}
			if res := h.scan(t, nil); res.IsError || !strings.Contains(toolTextContent(t, res), `"clean":2`) {
				t.Errorf("%s", toolTextContent(t, res))
			}
			setInAPI(t, "note", "by hand")
			if res := h.scan(t, map[string]any{"address": vaultAddr}); res.IsError || !strings.Contains(toolTextContent(t, res), "by hand") {
				t.Errorf("%s", toolTextContent(t, res))
			}
			undo := h.reconcile(t, core.ReconcileUndo)
			h.approveAll(t, undo)
			if out := h.apply(t, undo.ProposalHash); out.Outcome != outcomeApplied || inAPIAs(t, "b")["note"] != "one" {
				t.Errorf("%+v, %v", out, inAPIAs(t, "b"))
			}
			if why := h.why(t, map[string]any{"subject": created}); why.Verdict != verdictApproved || !why.ChainIntact {
				t.Errorf("%+v", why)
			}
			if past := h.history(t, map[string]any{"stack": "payments"}); len(past.Entries) != 3 {
				t.Errorf("%+v", past.Entries)
			}
			s.ok(t, "verify")
		})
	}
}

// TestMCPSettings_ApprovedWhileTheServerRuns: the next call goes by them,
// whatever changed.
func TestMCPSettings_ApprovedWhileTheServerRuns(t *testing.T) {
	s := newRecordedStack(t)
	region := func(name string) core.ProviderSettings { return core.ProviderSettings{"region": name} }
	settings := s.settings("1.4.0", "1.4.0", region("eu-west-1"))
	s.approve(t, settings)
	h := s.served(t)
	h.applied(t, widgetAs("create", "a", "prod"))
	h.versions(t)
	s.started(t)
	s.configured(t)
	if h.versions(t); s.started(t) != "" {
		t.Error("the same settings, and a provider was started for its schema again")
	}

	// Another version.
	approved := h.planFor(t, widgetAs("modify", "a", "test"))
	waits := h.plan(t, change("a change", widgetAs("modify", "a", "dev")))
	s.started(t)
	s.approveOn(t, h, s.settings("1.5.0", "1.4.0", region("eu-west-1")))
	saysAll(t, "apply of what was approved", h.applyError(t, approved), []string{core.ErrOtherProviderVersion.Error(), "1.5.0 now", "1.4.0 then"})
	if status, page := getPage(t, waits.ApprovalURL); status == http.StatusOK {
		t.Errorf("a plan from before can still be approved:\n%s", page)
	}
	if got := s.started(t); got != "" {
		t.Errorf("a refused call started %s", got)
	}
	if got := h.versions(t); got != "acme/widgets 1.5.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	if got := s.started(t); got != "vault/1.4.0 widgets/1.5.0" {
		t.Errorf("schema started %s", got)
	}
	h.applied(t, widgetAs("modify", "a", "test"))
	if got := s.started(t); got != "widgets/1.5.0" {
		t.Errorf("apply started %s", got)
	}
	s.configured(t)

	// Another region.
	s.approveOn(t, h, s.settings("1.5.0", "1.4.0", region("eu-central-1")))
	if res := h.scan(t, nil); res.IsError {
		t.Error(toolTextContent(t, res))
	}
	if got := s.configured(t); !slices.Equal(got, []string{`{"region":"eu-central-1"}`}) {
		t.Errorf("scan configured the provider with %s", got)
	}

	// Another secret.
	password := vaultAs("b", "create", obj{"password": obj{"$secret": obj{"name": "root_password"}}})
	msg := callToolError(t, h.session, "plan", planArgs("payments", change("a change", password)))
	saysAll(t, "plan", msg, []string{"names a secret this stack does not declare", "The stack's settings name: db_password, vendor.token"})
	settings = s.settings("1.5.0", "1.4.0", region("eu-central-1"))
	settings.Secrets = []string{"root_password"}
	s.approveOn(t, h, settings)
	if got := h.schema(t).Secrets; !slices.Equal(got, settings.Secrets) {
		t.Errorf("schema lists the secrets %q", got)
	}
	t.Setenv("UBX_SECRET_ROOT_PASSWORD", "made-up-root")
	h.applied(t, password)
	if got := inAPIAs(t, "b")["password"]; got != "made-up-root" {
		t.Errorf("the provider has %v", got)
	}

	// One provider less, once it has nothing left, and then again.
	destroy := change("remove a")
	destroy["destroys"] = []any{"payments.fake_widget.a"}
	gone := h.plan(t, destroy)
	h.approveAll(t, gone)
	h.apply(t, gone.ProposalHash)
	fewer := settings
	fewer.Providers = settings.Providers[1:]
	s.approveOn(t, h, fewer)
	if got := h.versions(t); got != "vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	if msg := callToolError(t, h.session, "plan", planArgs("payments", change("a change", widgetAs("create", "c", "prod")))); !strings.Contains(msg, "fake_widget") {
		t.Errorf("plan: %s", msg)
	}
	s.approveOn(t, h, settings)
	if got := h.versions(t); got != "acme/widgets 1.5.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	had := h.applied(t, widgetAs("create", "c", "prod"))

	// A restore of what was made with a secret that the settings don't name now.
	destroy["destroys"] = []any{"payments.fake_vault.b"}
	gone = h.plan(t, destroy)
	h.approveAll(t, gone)
	h.apply(t, gone.ProposalHash)
	s.approveOn(t, h, s.settings("1.5.0", "1.4.0", nil))
	h.versions(t)
	s.approveOn(t, h, s.settings("1.5.0", "1.5.0", nil))
	if got := h.versions(t); got != "acme/widgets 1.5.0, vault 1.5.0" {
		t.Errorf("schema answers from %s", got)
	}
	saysAll(t, "restore", h.restoreError(t, had), []string{"it was set from root_password, which the stack does not declare", "from a secret that the stack's settings name", "The stack's settings name: db_password, vendor.token"})
	s.ok(t, "verify")
}

// TestMCPSettings_ServerAndShipByTurns: one stack with a secret, used by both,
// and no file is touched for that.
func TestMCPSettings_ServerAndShipByTurns(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	h := s.served(t)
	password := func(op, note string) obj {
		return vaultAs("b", op, obj{"note": note, "password": obj{"$secret": obj{"name": "db_password"}}})
	}
	is := func(note, value string) {
		t.Helper()
		if api := inAPIAs(t, "b"); api["note"] != note || api["password"] != value {
			t.Errorf("the provider has %v", api)
		}
	}

	p := h.plan(t, change("a change", password("create", "one")))
	if !slices.Equal(p.SecretsNotSet, []string{"db_password"}) || !strings.Contains(p.Next, "UBX_SECRET_DB_PASSWORD") || strings.Contains(p.Next, "config") {
		t.Errorf("%q %s", p.SecretsNotSet, p.Next)
	}
	h.approveAll(t, p)
	saysAll(t, "apply", h.applyError(t, p.ProposalHash), []string{"db_password", "UBX_SECRET_DB_PASSWORD is not set, or is empty"})

	t.Setenv("UBX_SECRET_DB_PASSWORD", "made-up-1")
	h.apply(t, p.ProposalHash)
	is("one", "made-up-1")
	s.applied(t, password("modify", "two"))
	is("two", "made-up-1")
	h.applied(t, password("modify", "three"))
	is("three", "made-up-1")
	// Another change of it may need the value again.
	t.Setenv("UBX_SECRET_DB_PASSWORD", "")
	p = h.plan(t, change("a change", password("modify", "four")))
	if !slices.Equal(p.SecretsNotSetMaybeNeeded, []string{"db_password"}) || !strings.Contains(p.Next, "UBX_SECRET_DB_PASSWORD") {
		t.Errorf("%q %s", p.SecretsNotSetMaybeNeeded, p.Next)
	}
	t.Setenv("UBX_SECRET_DB_PASSWORD", "made-up-1")
	// Planned by one and applied by the other.
	s.ok(t, "ship", h.planFor(t, password("modify", "four")))
	is("four", "made-up-1")
	if _, err := os.Stat(filepath.Join(s.root, ".ubx", "config")); !os.IsNotExist(err) {
		t.Errorf("there is a config file now: %v", err)
	}
	s.ok(t, "verify")
}

// usesTheSettings is a call of each tool that does, on a stack with b.
func usesTheSettings(approved, waits string) map[string]map[string]any {
	return map[string]map[string]any{
		"schema":            {"stack": "payments"},
		"plan":              planArgs("payments", change("a change", vaultAs("b", "modify", obj{"note": "three"}))),
		"scan":              {"stack": "payments"},
		"apply":             {"stack": "payments", "proposal_hash": approved},
		"apply of a plan":   {"stack": "payments", "proposal_hash": waits},
		"why a plan waits":  {"stack": "payments", "subject": waits},
		"scan of one":       {"stack": "payments", "address": vaultAddr},
		"schema of a type":  {"stack": "payments", "type": "fake_vault"},
		"plan to reconcile": {"stack": "payments", "summary": "put it back", "reconcile": map[string]any{"address": vaultAddr, "action": core.ReconcileUndo}},
	}
}

func toolOf(call string) string { return strings.Fields(call)[0] }

// TestMCPSettings_AConfigThatSaysSomethingElse: the server starts, says what is
// wrong, and refuses what needs the settings until the file is corrected.
func TestMCPSettings_AConfigThatSaysSomethingElse(t *testing.T) {
	s := recordedStackWithB(t)
	differs := func() {
		writeConfig(t, s.root, "[thirdparty_providers]\n\"acme/widgets\" = \"1.5.0\"\n")
	}
	file := filepath.Join(s.root, ".ubx", "config")
	wants := []string{"The ledger is right", file + ` differs in thirdparty_providers."acme/widgets" (the settings have "1.4.0")`, "Remove from the file"}

	// The commands' own words.
	intent := intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "two"}))
	differs()
	_, err := s.run(t, "plan", intent)
	command := strings.TrimPrefix(errText(err), "plan: ")
	saysAll(t, "ubx plan", command, wants)

	var stderr bytes.Buffer
	if _, err := loadServedStacks([]string{s.root}, ubxParts(), &stderr); err != nil {
		t.Fatalf("the server did not start: %v", err)
	}
	saysAll(t, "stderr", stderr.String(), append(wants, command))
	h := s.served(t)
	if msg := callToolError(t, h.session, "schema", map[string]any{"stack": "payments"}); !strings.Contains(msg, command) {
		t.Errorf("schema says %s\nand ubx plan %s", msg, command)
	}

	// Corrected, and the server was not restarted.
	noConfigFile(t, s.root)
	approved := h.planFor(t, vaultAs("b", "modify", obj{"note": "two"}))
	waits := h.plan(t, change("a change", widgetAs("create", "a", "prod")))
	page := func() (int, string) { return getPage(t, waits.ApprovalURL) }
	_, form := page()
	opened, err := pendingLookup(h.served)(t.Context(), "payments", waits.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()

	differs()
	if err := opened.Recheck(t.Context(), opened.Ledger); err == nil || !strings.Contains(err.Error(), command) {
		t.Errorf("the check at the approval says %v", err)
	}
	s.started(t)
	before := snapshot(t, s.root)
	for call, args := range usesTheSettings(approved, waits.ProposalHash) {
		msg := callToolError(t, h.session, toolOf(call), args)
		if !strings.Contains(msg, command) {
			t.Errorf("%s says %s", call, msg)
		}
		if strings.Contains(msg, "can no longer be approved") {
			t.Errorf("%s says that the plan is lost: %s", call, msg)
		}
	}
	if status, text := page(); status == http.StatusOK || !strings.Contains(text, "The ledger is right") {
		t.Errorf("the page: %d\n%s", status, text)
	}
	rh, token, _ := formOf(t, form)
	if status, text := postApproval(t, waits.ApprovalURL, map[string][]string{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther {
		t.Errorf("approved:\n%s", text)
	}
	if got := changed(before, snapshot(t, s.root)); len(got) > 0 || s.started(t) != "" {
		t.Errorf("a refused call left %v, or started a provider", got)
	}
	// These don't use them.
	for tool, args := range map[string]map[string]any{
		"stacks": {}, "state": {"stack": "payments"}, "history": {"stack": "payments"}, "why": {"stack": "payments", "subject": approved},
	} {
		if res := callTool(t, h.session, tool, args); res.IsError {
			t.Errorf("%s: %s", tool, toolTextContent(t, res))
		}
	}

	noConfigFile(t, s.root)
	h.approveAll(t, waits)
	if out := h.apply(t, waits.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
	// Nor can the file be read, if it is no TOML.
	writeConfig(t, s.root, "[[[\n")
	if msg := callToolError(t, h.session, "schema", map[string]any{"stack": "payments"}); !strings.Contains(msg, file) {
		t.Errorf("schema: %s", msg)
	}
	// Where the ledger is stays as it was.
	writeConfig(t, s.root, "[ledger]\nstore = \"mem://made-up\"\n")
	if st, err := h.served.byName["payments"].inCall(s.ledger()); err != nil || st.Cfg.Ledger.remote() {
		t.Errorf("%+v, %v", st, err)
	}
	if got := h.versions(t); got != "acme/widgets 1.4.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
}

// TestMCPSettings_SaysWhetherTheyAreInEffect: the page and apply, after an
// approval of settings.
func TestMCPSettings_SaysWhetherTheyAreInEffect(t *testing.T) {
	s := newRecordedStack(t)
	writeConfig(t, s.root, "stack = \"payments\"\n[thirdparty_providers]\n\"acme/widgets\" = \"1.4.0\"\n")
	h := s.served(t)
	says := func(hash string, wants, not []string) {
		t.Helper()
		_, page := getPage(t, h.pageOf(hash))
		for what, text := range map[string]string{"the page": html.UnescapeString(page), "apply": h.apply(t, hash).Note} {
			saysAll(t, what, text, wants)
			for _, no := range not {
				if strings.Contains(text, no) {
					t.Errorf("%s says %q: %s", what, no, text)
				}
			}
		}
	}
	const inTheWay, others = "A config file says something else", "Other settings have been approved since then"
	first := s.approveOn(t, h, s.settings("1.4.0", "1.4.0", nil))
	says(first, []string{settingsUsed}, []string{inTheWay, others})
	second := s.approveOn(t, h, s.settings("1.5.0", "1.4.0", nil))
	file := filepath.Join(s.root, ".ubx", "config")
	says(second, []string{settingsUsed, inTheWay, file + ` differs in thirdparty_providers."acme/widgets" (the settings have "1.5.0")`}, []string{others})
	says(first, []string{others}, []string{settingsUsed, inTheWay})
	writeConfig(t, s.root, "[[[\n")
	says(second, []string{settingsUsed, "The config file can't be read", file}, []string{others})
	noConfigFile(t, s.root)
	says(second, []string{settingsUsed}, []string{inTheWay, "can't be read"})
}

// TestMCPSettings_NameTheStack: a file with another name is one that says
// something else, and a store can't be opened without a name.
func TestMCPSettings_NameTheStack(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	writeConfig(t, s.root, "stack = \"billing\"\n")
	var stderr bytes.Buffer
	served, err := loadServedStacks([]string{s.root}, ubxParts(), &stderr)
	if err != nil || !slices.Equal(served.names(), []string{"payments"}) {
		t.Fatalf("%v %v", served, err)
	}
	saysAll(t, "stderr", stderr.String(), []string{`differs in stack (the settings have "payments")`})

	s.inARemoteStore(t)
	if _, err := loadServedStacks([]string{s.root}, ubxParts(), &stderr); err == nil || !strings.Contains(err.Error(), "names no stack") || !strings.Contains(err.Error(), "remote store") {
		t.Errorf("%v", err)
	}
	empty := t.TempDir()
	writeConfig(t, empty, "\n")
	if _, err := loadServedStacks([]string{empty}, ubxParts(), &stderr); err == nil || !strings.Contains(err.Error(), "its ledger has no settings") {
		t.Errorf("%v", err)
	}
}

// waitUntilStarted returns once a provider has been.
func (s *recordedStack) waitUntilStarted(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(s.startedLog); err == nil {
			return
		}
	}
	t.Fatal("no provider was started")
}

// during approves settings while call waits for a provider to start, and
// returns what call does.
func (s *recordedStack) during(t *testing.T, h *changeHarness, settings core.StackSettings, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	s.started(t)
	writeFile(t, s.gate, "")
	type answer struct {
		res *mcp.CallToolResult
		err error
	}
	done := make(chan answer, 1)
	go func() {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		done <- answer{res, err}
	}()
	s.waitUntilStarted(t)
	s.approveOn(t, h, settings)
	if err := os.Remove(s.gate); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.res
}

// TestMCPSettings_ApprovedDuringACall: a scan ends with the ones that it began
// with. A plan that would be made with the old ones is not made, because it
// could be approved: its parent would be the new ones.
func TestMCPSettings_ApprovedDuringACall(t *testing.T) {
	s := newRecordedStack(t)
	region := func(name string) core.StackSettings {
		return s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": name})
	}
	s.approve(t, region("one"))
	h := s.served(t)
	h.applied(t, widgetAs("create", "a", "prod"))
	s.configured(t)

	if res := s.during(t, h, region("two"), "scan", map[string]any{"stack": "payments"}); res.IsError {
		t.Error(toolTextContent(t, res))
	}
	if got := s.configured(t); !slices.Equal(got, []string{`{"region":"one"}`}) {
		t.Errorf("the scan went by %s", got)
	}

	before := snapshot(t, filepath.Join(s.root, ".ubx", "plans"))
	modify := planArgs("payments", change("a change", widgetAs("modify", "a", "test")))
	res := s.during(t, h, region("three"), "plan", modify)
	if !res.IsError || !strings.Contains(toolTextContent(t, res), errSettingsChanged.Error()) {
		t.Errorf("a plan was made: %s", toolTextContent(t, res))
	}
	if got := changed(before, snapshot(t, filepath.Join(s.root, ".ubx", "plans"))); len(got) > 0 {
		t.Errorf("it left %v", got)
	}
	h.applied(t, widgetAs("modify", "a", "test"))
	if got := s.configured(t); !slices.Equal(got, []string{`{"region":"three"}`}) {
		t.Errorf("apply went by %s", got)
	}

	// Approved once the plan has been made, so that can't be any more.
	p := h.plan(t, change("a change", widgetAs("modify", "a", "dev")))
	_, form := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, form)
	s.approveOn(t, h, region("four"))
	if status, page := postApproval(t, p.ApprovalURL, map[string][]string{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther {
		t.Errorf("approved:\n%s", page)
	}
	if out, err := s.run(t, "accept", planFilePath(s.root, p.ProposalHash)); err == nil {
		t.Errorf("accepted:\n%s", out)
	}
}

// TestMCPSettings_ApplyReadsThemWithTheLock: settings that are approved after
// apply was called, and before it has the stack to itself, count.
func TestMCPSettings_ApplyReadsThemWithTheLock(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	h := s.served(t)
	hash := h.planFor(t, widgetAs("create", "a", "prod"))
	ledger := s.ledger()
	p, err := ledger.Read(hash)
	if err != nil {
		t.Fatal(err)
	}
	st := h.served.byName["payments"]
	if _, err := st.inCall(ledger); err != nil {
		t.Fatal(err)
	}
	s.approveOn(t, h, s.settings("1.5.0", "1.4.0", nil))
	s.started(t)
	if _, err := applyProposal(t.Context(), st, ledger, p, applyJSON{}, &runningApply{}); err == nil || !strings.Contains(err.Error(), core.ErrOtherProviderVersion.Error()) || s.started(t) != "" {
		t.Errorf("%v", err)
	}
}

// TestMCPSettings_ASecretOfAProvider: the provider gets its value, and it is in
// no answer, on no page, in no log and in no file. Without one nothing starts.
func TestMCPSettings_ASecretOfAProvider(t *testing.T) {
	const password = "made-up-db-password-41c7"
	secret := func(name string) map[string]any { return map[string]any{"$secret": map[string]any{"name": name}} }
	s := newRecordedStack(t)
	// account is a secret too, and the provider's schema doesn't know that.
	settings := s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1",
		"token": secret("vendor.token"), "account": secret("vendor.token"), "login": map[string]any{"user": "deploy", "entry": secret("db_password")}})
	s.approve(t, settings)

	stderr := stderrOf(t)
	h := s.served(t)
	var all strings.Builder
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res := callTool(t, h.session, tool, args)
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		all.WriteString(string(raw) + "\n")
		return toolTextContent(t, res), !res.IsError
	}
	must := func(tool string, args map[string]any) string {
		t.Helper()
		text, ok := call(tool, args)
		if !ok {
			t.Fatalf("%s: %s", tool, text)
		}
		return text
	}
	page := func(hash string) {
		t.Helper()
		_, body := getPage(t, h.pageOf(hash))
		all.WriteString(body + "\n")
	}
	plan := func(resources ...any) planJSON {
		t.Helper()
		var p planJSON
		if err := json.Unmarshal([]byte(must("plan", planArgs("payments", change("a change", resources...)))), &p); err != nil {
			t.Fatal(err)
		}
		page(p.ProposalHash)
		h.approveAll(t, p)
		page(p.ProposalHash)
		return p
	}
	apply := func(hash string) map[string]any { return map[string]any{"stack": "payments", "proposal_hash": hash} }

	// Without a value.
	first := plan(widgetAs("create", "a", "prod"), vaultAs("b", "create", obj{"password": secret("db_password")}))
	if !slices.Equal(first.SecretsNotSet, []string{"db_password", "vendor.token"}) || !strings.Contains(first.Next, "UBX_SECRET_VENDOR_TOKEN") {
		t.Errorf("plan: %q %s", first.SecretsNotSet, first.Next)
	}
	s.started(t)
	t.Setenv("UBX_SECRET_DB_PASSWORD", password)
	for tool, args := range map[string]map[string]any{"apply": apply(first.ProposalHash), "scan": {"stack": "payments", "type": "fake_widget", "name": "a", "lookup": `{"id":"x"}`}} {
		text, ok := call(tool, args)
		if ok || s.started(t) != "" {
			t.Errorf("%s went through: %s", tool, text)
		}
		saysAll(t, tool, text, []string{"the settings of the provider acme/widgets need the secret vendor.token", "UBX_SECRET_VENDOR_TOKEN is not set, or is empty"})
	}

	t.Setenv("UBX_SECRET_VENDOR_TOKEN", vendorToken)
	want := []string{`{"account":"` + vendorToken + `","login":{"entry":"` + password + `","user":"deploy"},"region":"eu-west-1","token":"` + vendorToken + `"}`}
	reached := func(what string) {
		t.Helper()
		if got := s.configured(t); !sameJSONLines(t, got, want) {
			t.Errorf("%s: the provider was sent %s", what, got)
		}
	}
	s.configured(t)
	must("apply", apply(first.ProposalHash))
	reached("apply")
	must("scan", map[string]any{"stack": "payments"})
	reached("scan")

	// What the provider says about them is cleaned too.
	second := plan(widgetAs("modify", "a", "test"))
	if len(second.SecretsNotSet) > 0 {
		t.Errorf("plan: %q", second.SecretsNotSet)
	}
	t.Setenv("FAKEPROVIDER_CONFIGURE_REFUSES", "1")
	if text, _ := call("apply", apply(second.ProposalHash)); !strings.Contains(text, "nobody can log in with this") {
		t.Errorf("apply: %s", text)
	}
	reached("an apply that failed")
	if text, _ := call("scan", map[string]any{"stack": "payments"}); !strings.Contains(text, "nobody can log in with this") {
		t.Errorf("scan: %s", text)
	}
	t.Setenv("FAKEPROVIDER_CONFIGURE_REFUSES", "")
	must("apply", apply(second.ProposalHash))

	settings.Providers[0].Version = "1.5.0"
	last := s.approveOn(t, h, settings)
	page(last)
	must("apply", apply(last))
	for tool, args := range map[string]map[string]any{
		"stacks": {}, "state": {"stack": "payments"}, "schema": {"stack": "payments"}, "history": {"stack": "payments"}, "why": {"stack": "payments", "subject": last},
	} {
		must(tool, args)
	}
	all.WriteString(stderr())

	if !strings.Contains(all.String(), "vendor.token") {
		t.Fatal("nothing was collected")
	}
	for _, value := range []string{vendorToken, password} {
		if strings.Contains(all.String(), value) {
			t.Errorf("an answer, a page or the log has %s:\n%s", value, all.String())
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

// stderrOf has what the server's process writes there.
func stderrOf(t *testing.T) (read func() string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = was; f.Close() })
	return func() string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
}

// TestMCPSettings_CallsAtTheSameTime, across an approval: each goes by the ones
// from before or the ones from after, and by nothing in between.
func TestMCPSettings_CallsAtTheSameTime(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	h := s.served(t)
	h.applied(t, widgetAs("create", "a", "prod"))
	settings := func(version, secret string) core.StackSettings {
		one := s.settings(version, version, nil)
		one.Secrets = []string{secret}
		return one
	}
	s.approveOn(t, h, settings("1.4.0", "of_1.4.0"))

	stop := make(chan struct{})
	var calls sync.WaitGroup
	seen := make([]map[string]bool, 3)
	for i := range seen {
		seen[i] = map[string]bool{}
		calls.Go(func() {
			for {
				res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "schema", Arguments: map[string]any{"stack": "payments"}})
				if err != nil || res.IsError {
					t.Errorf("schema: %v %s", err, toolTextContent(t, res))
					return
				}
				var out schemaListJSON
				raw, _ := json.Marshal(res.StructuredContent)
				if err := json.Unmarshal(raw, &out); err != nil || len(out.Providers) != 2 || out.Providers[0].Version != out.Providers[1].Version || !reflect.DeepEqual(out.Secrets, []string{"of_" + out.Providers[0].Version}) {
					t.Errorf("some of the old settings, and some of the new ones: %s", raw)
					return
				}
				seen[i][out.Providers[0].Version] = true
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	calls.Go(func() {
		for {
			res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "scan", Arguments: map[string]any{"stack": "payments"}})
			if err != nil || res.IsError {
				t.Errorf("scan: %v %s", err, toolTextContent(t, res))
				return
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	})
	for _, version := range []string{"1.5.0", "1.4.0", "1.5.0"} {
		time.Sleep(100 * time.Millisecond)
		s.approveOn(t, h, settings(version, "of_"+version))
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	calls.Wait()
	if got := h.versions(t); got != "acme/widgets 1.5.0, vault 1.5.0" {
		t.Errorf("schema answers from %s", got)
	}
	for i, versions := range seen {
		if !versions["1.4.0"] && !versions["1.5.0"] {
			t.Errorf("caller %d saw nothing", i)
		}
	}
}
