package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// clearStack is a vaultStack with a ledger that an older ubx wrote: it holds
// b's password, which somebody typed, and its nested token, which that ubx
// did not know to be sensitive, in clear. The token was changed once.
func clearStack(t *testing.T) (h *changeHarness, created, modified string) {
	t.Helper()
	h = vaultStack(t)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
	l := core.Open(h.root)
	salt, err := l.Salt()
	if err != nil {
		t.Fatal(err)
	}
	redacted, err := provider.Redact("", "fake_vault", provider.Block{Attributes: []provider.Attribute{{Name: "password", Type: json.RawMessage(`"string"`), Sensitive: true}}}, salt,
		json.RawMessage(`{"password":"Clear-typed-password"}`))
	if err != nil {
		t.Fatal(err)
	}
	password := strings.TrimSuffix(strings.TrimPrefix(string(redacted), `{"password":`), "}")
	result := func(token string) string {
		return fmt.Sprintf(`{"id":"vault-vault-b","name":"vault-b","note":"one","password":%s,"one":{"label":"a","token":%q}}`, password, token)
	}
	record := func(d core.Delta, radius core.BlastRadius, inputs []core.ResolutionInput, result string) string {
		p := stackChange("payments", ledgerHead(t, h.root), "b")
		p.Delta, p.BlastRadius, p.Resolution.Inputs = d, radius, inputs
		rh, _, err := l.StageRender(p)
		if err != nil {
			t.Fatal(err)
		}
		a, err := core.AcceptFromLoopback(l, p, rh)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := l.BeginApply(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		rec.Resources = []*core.ResourceApply{{
			Address: paymentsAddr("fake_vault", "b"),
			Transitions: []core.Transition{{State: core.ResourcePending, At: "2026-12-20T00:01:00Z"}, {State: core.ResourceInFlight, At: "2026-12-20T00:01:00Z"},
				{State: core.ResourceApplied, At: "2026-12-20T00:01:01Z"}},
			ProviderResult: json.RawMessage(result),
			Lookup:         json.RawMessage(`{"id":"vault-vault-b","name":"vault-b"}`),
		}}
		if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "applied", StartedAt: "2026-12-20T00:01:00Z", FinishedAt: "2026-12-20T00:01:01Z", ResourcesApplied: 1}); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	created = record(core.Delta{Creates: []json.RawMessage{json.RawMessage(
		`{"stack":"payments","type":"fake_vault","name":"b","config":{"name":"vault-b","note":"one","password":"Clear-typed-password","one":{"label":"a","token":"Clear-first-token"}}}`)}},
		core.BlastRadius{Creates: 1}, nil, result("Clear-first-token"))
	state, _, err := l.FoldState(paymentsAddr("fake_vault", "b"))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := core.ObservedHash(state)
	if err != nil {
		t.Fatal(err)
	}
	modified = record(core.Delta{Modifies: []core.Modification{{Target: paymentsAddr("fake_vault", "b"),
		Before:   map[string]json.RawMessage{"one.token": json.RawMessage(`"Clear-first-token"`)},
		After:    map[string]json.RawMessage{"one.token": json.RawMessage(`"Clear-second-token"`)},
		Provider: &core.ProviderRef{}}}},
		core.BlastRadius{Modifies: 1}, []core.ResolutionInput{{Kind: "live_state", Resource: vaultAddr, ObservedHash: hash, Lookup: json.RawMessage(`{"id":"vault-vault-b","name":"vault-b"}`)}},
		result("Clear-second-token"))
	writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"),
		`{"id":"vault-vault-b","name":"vault-b","note":"one","password":"Clear-typed-password","one":{"label":"a","token":"Clear-second-token"}}`)
	return h, created, modified
}

// ledgerFiles is every file of the ledger itself.
func ledgerFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := snapshot(t, root)
	for path := range files {
		if !strings.HasPrefix(path, "ledger"+string(filepath.Separator)) {
			delete(files, path)
		}
	}
	return files
}

// shownEverywhere is what each way of looking at the ledger shows.
func shownEverywhere(t *testing.T, h *changeHarness, created, modified string) map[string]string {
	t.Helper()
	shown := map[string]string{}
	for what, call := range map[string]struct {
		tool string
		args map[string]any
	}{
		"why of the create":   {"why", map[string]any{"subject": created}},
		"why of the modify":   {"why", map[string]any{"subject": modified}},
		"why of the resource": {"why", map[string]any{"subject": vaultAddr}},
		"history":             {"history", map[string]any{}},
		"state":               {"state", map[string]any{"address": vaultAddr}},
		"scan":                {"scan", map[string]any{}},
	} {
		call.args["stack"] = "payments"
		res := callTool(t, h.session, call.tool, call.args)
		shown[what] = toolTextContent(t, res)
		if res.IsError {
			t.Errorf("%s: %s", what, shown[what])
		}
	}
	for _, id := range []string{created, modified} {
		_, page := getPage(t, h.pageOf(id))
		if !strings.Contains(page, "so it has to be rotated") {
			t.Errorf("the page of %s does not say that a value is hidden:\n%s", id, page)
		}
		shown["the page of "+id] = page
	}
	for _, args := range [][]string{{"verify"}, {"verify", "--json"}} {
		out, err := runUbx(t, nil, append(args, "--ledger-dir", h.root)...)
		if err != nil {
			t.Errorf("ubx %v: %v\n%s", args, err, out)
		}
		shown["ubx "+strings.Join(args, " ")] = out
	}
	return shown
}

// TestClear_NothingShowsWhatTheLedgerHoldsInClear: a ledger that an older ubx
// wrote holds sensitive values in clear. The same values, now fingerprints,
// are not drift. From the first scan on nothing shows them, in this server or
// a new one, and the scan and the CLI say which have to be rotated. The
// ledger's files are as they were, and still verify.
func TestClear_NothingShowsWhatTheLedgerHoldsInClear(t *testing.T) {
	h, created, modified := clearStack(t)
	files := ledgerFiles(t, h.root)
	if !strings.Contains(fmt.Sprint(files), "Clear-") {
		t.Fatal("the ledger holds nothing in clear")
	}

	var out scanServedJSON
	callToolJSON(t, h.session, "scan", map[string]any{"stack": "payments"}, &out)
	b, _ := json.Marshal(out)
	if out.Resources[0].Status != scanClean {
		t.Errorf("scan: %s", b)
	}
	want := map[string]string{"password": created, "one.token": created}
	if len(out.RecordedInClear) != len(want) {
		t.Errorf("recorded_in_clear: %s", b)
	}
	for _, c := range out.RecordedInClear {
		if c.Address != vaultAddr || want[c.Path] != c.Proposal {
			t.Errorf("recorded_in_clear has %+v", c)
		}
	}

	for name, h := range map[string]*changeHarness{"this server": h, "a new server": newChangeHarnessFor(t, h.root, vaultAddr)} {
		for what, text := range shownEverywhere(t, h, created, modified) {
			if strings.Contains(text, "Clear-") {
				t.Errorf("%s, %s shows a value:\n%s", name, what, text)
			}
		}
	}
	if now := ledgerFiles(t, h.root); fmt.Sprint(now) != fmt.Sprint(files) {
		t.Error("the ledger's files changed")
	}
	places, err := os.ReadFile(filepath.Join(h.root, ".ubx", "sensitive.json"))
	if err != nil || strings.Contains(string(places), "Clear-") || !strings.Contains(string(places), `"one.token"`) {
		t.Errorf("sensitive.json: %v\n%s", err, places)
	}

	for _, args := range [][]string{{"verify"}, {"scan", "--provider", fakeProviderBinary}} {
		text, err := runUbx(t, nil, append(args, "--stack", "payments", "--ledger-dir", h.root)...)
		if err != nil {
			t.Errorf("ubx %v: %v\n%s", args, err, text)
		}
		saysAll(t, "ubx "+args[0], text, []string{"hold the value of a sensitive attribute in clear", "Rotate it", vaultAddr + ": password", vaultAddr + ": one.token"})
	}
}

// TestClear_AListFromANewerUbx: the list can hide something by a field that this
// ubx does not know. So nothing of the ledger is shown, and the list stays.
func TestClear_AListFromANewerUbx(t *testing.T) {
	h, created, _ := clearStack(t)
	path := filepath.Join(h.root, ".ubx", "sensitive.json")
	writeFile(t, path, `{"comment": "made up", "later": {"fake_vault": ["note"]}, "types": {"fake_vault": ["password", "one.token"]}}`)
	before := snapshot(t, h.root)
	refused := func(what, msg string) {
		t.Helper()
		saysAll(t, what, msg, []string{"sensitive.json", "newer ubx", `"later"`, "Upgrade ubx"})
		if strings.Contains(msg, "Clear-") || strings.Contains(msg, "Restore it") {
			t.Errorf("%s: %s", what, msg)
		}
	}
	for tool, args := range map[string]map[string]any{
		"stacks":  {},
		"state":   {"stack": "payments", "address": vaultAddr},
		"schema":  {"stack": "payments"},
		"why":     {"stack": "payments", "subject": created},
		"history": {"stack": "payments"},
		"scan":    {"stack": "payments"},
		"plan":    planArgs("payments", change("the note", vault("modify", map[string]any{"note": "two"}))),
		"apply":   {"stack": "payments", "proposal_hash": created},
	} {
		refused(tool, callToolError(t, h.session, tool, args))
	}
	for _, args := range [][]string{
		{"scan", "--provider", fakeProviderBinary, "--stack", "payments"},
		{"stats", "--stack", "payments"},
		{"verify"},
	} {
		out, err := runUbx(t, nil, append(args, "--ledger-dir", h.root)...)
		if err == nil {
			t.Errorf("ubx %s went through:\n%s", args[0], out)
		}
		refused("ubx "+args[0], out+errText(err))
	}
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused call left %v", got)
	}
}

// TestClear_TheResourceCanStillBeChanged: it can be modified, given a declared
// secret and destroyed, and nothing that is written on the way repeats the
// value.
func TestClear_TheResourceCanStillBeChanged(t *testing.T) {
	h, _, _ := clearStack(t)
	files := ledgerFiles(t, h.root)
	config := func(note string, token any) map[string]any {
		return map[string]any{"note": note, "password": ref("db_password"), "one": map[string]any{"label": "a", "token": token}}
	}
	msg := callToolError(t, h.session, "plan", planArgs("payments", change("the note", vault("modify", config("two", "Clear-second-token")))))
	saysAll(t, "typed again", msg, []string{"a value is written into a sensitive attribute", "one.token"})

	vaultApplied(t, h, change("declared", vault("modify", config("two", ref("other")))))
	if held, _ := json.Marshal(inAPI(t)); !strings.Contains(string(held), otherValue) || !strings.Contains(string(held), `"two"`) || strings.Contains(string(held), "Clear-") {
		t.Errorf("the provider holds %s", held)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
	vaultApplied(t, h, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{vaultAddr}})
	for path, content := range snapshot(t, h.root) {
		if files[path] == "" && strings.Contains(content, "Clear-") {
			t.Errorf("%s has a value", path)
		}
	}
}

// TestClear_DestroyFromTheCLI: with no scan before it, by a server or ubx that
// has never had the provider's schema.
func TestClear_DestroyFromTheCLI(t *testing.T) {
	h, _, _ := clearStack(t)
	files := ledgerFiles(t, h.root)
	out, err := planDestroy(t, nil, h.root, vaultAddr, "--provider", fakeProviderBinary)
	if err != nil {
		t.Fatalf("plan the destroy: %v\n%s", err, out)
	}
	hash := mustExtractPlanHash(t, h.root, out)
	shipped, err := runUbx(t, nil, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--yes", "--confirm-destroys")
	if err != nil {
		t.Fatalf("ship: %v\n%s", err, shipped)
	}
	if strings.Contains(out+shipped, "Clear-") {
		t.Errorf("a value is shown:\n%s\n%s", out, shipped)
	}
	for path, content := range snapshot(t, h.root) {
		if files[path] == "" && strings.Contains(content, "Clear-") {
			t.Errorf("%s has a value", path)
		}
	}
}

// TestClear_RestoreShowsNoOldValue: restoring the state before the token was
// changed neither shows nor plans the old value.
func TestClear_RestoreShowsNoOldValue(t *testing.T) {
	h, created, _ := clearStack(t)
	files := ledgerFiles(t, h.root)
	refusal := callToolError(t, h.session, "plan", restoreArgs(created))
	saysAll(t, "the refusal", refusal, []string{"one.token", "Set the attribute from a secret"})
	if strings.Contains(refusal, "Clear-") {
		t.Errorf("the value is shown: %s", refusal)
	}
	for path, content := range snapshot(t, h.root) {
		if files[path] == "" && strings.Contains(content, "Clear-") {
			t.Errorf("%s has a value", path)
		}
	}
}

// TestClear_PlansMadeBefore: plans that an older ubx made, and somebody
// approved, before anything knew that the ledger holds a value in clear. They
// say what the resource was by a hash of that value, or repeat it, so they
// are refused with nothing applied, and the refusal says to plan again.
func TestClear_PlansMadeBefore(t *testing.T) {
	addr := paymentsAddr("fake_vault", "b")
	lookup := json.RawMessage(`{"id":"vault-vault-b","name":"vault-b"}`)
	for name, c := range map[string]struct {
		delta  func(state json.RawMessage) core.Delta
		kind   string
		radius core.BlastRadius
	}{
		"a modify of something else": {func(json.RawMessage) core.Delta {
			return core.Delta{Modifies: []core.Modification{{Target: addr, Provider: &core.ProviderRef{},
				Before: map[string]json.RawMessage{"note": json.RawMessage(`"one"`)}, After: map[string]json.RawMessage{"note": json.RawMessage(`"two"`)}}}}
		}, "live_state", core.BlastRadius{Modifies: 1}},
		"a destroy": {func(state json.RawMessage) core.Delta {
			return core.Delta{Destroys: []core.DestroyEntry{{Address: addr, State: state, Provider: &core.ProviderRef{}}}}
		}, "destroy_target", core.BlastRadius{Destroys: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := clearStack(t)
			l := core.Open(h.root)
			state, _, err := l.FoldState(addr)
			if err != nil || !strings.Contains(string(state), "Clear-second-token") {
				t.Fatalf("%v: %s", err, state)
			}
			hash, err := core.ObservedHash(state)
			if err != nil {
				t.Fatal(err)
			}
			p := stackChange("payments", ledgerHead(t, h.root), "b")
			p.Delta, p.BlastRadius = c.delta(state), c.radius
			p.Resolution.Inputs = []core.ResolutionInput{{Kind: c.kind, Resource: vaultAddr, ObservedHash: hash, Lookup: lookup}}
			rh, _, err := l.StageRender(p)
			if err != nil {
				t.Fatal(err)
			}
			a, err := core.AcceptFromLoopback(l, p, rh)
			if err != nil {
				t.Fatal(err)
			}
			before := inAPI(t)
			res := callTool(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": a.ID})
			text := toolTextContent(t, res)
			if strings.Contains(text, "Clear-") {
				t.Errorf("the answer has a value: %s", text)
			}
			if !res.IsError || !strings.Contains(text, "nothing was applied") || !strings.Contains(text, "Plan the change again") || fmt.Sprint(inAPI(t)) != fmt.Sprint(before) {
				t.Errorf("not refused: %s", text)
			}
		})
	}
}

// TestClear_ACrossDoesNotBringItOver: another stack that reads the token
// through a $cross gets no value, and its plan and refusal have none.
func TestClear_ACrossDoesNotBringItOver(t *testing.T) {
	h, _, _ := clearStack(t)
	other := t.TempDir()
	intent := filepath.Join(other, "intent.json")
	writeFile(t, intent, `{"schema_version":1,"kind":"ubx:intent/v1","stack":"billing","intent":{"summary":"copy it"},"resources":[{"type":"fake_vault","name":"c","op":"create",`+
		`"config":{"name":"vault-c","note":{"$cross":{"ledger_dir":"`+h.root+`","to":"`+vaultAddr+`.one.token"}}}}]}`)
	out, err := runUbx(t, nil, "plan", intent, "--provider", fakeProviderBinary, "--ledger-dir", other)
	if err == nil || !strings.Contains(err.Error(), "redacted value can't be applied") {
		t.Errorf("%v\n%s", err, out)
	}
	if all := out + fmt.Sprint(err) + fmt.Sprint(snapshot(t, other)); strings.Contains(all, "Clear-") {
		t.Errorf("a value came over: %s", all)
	}
}

// TestClear_APlanFindsItToo: with no scan before it.
func TestClear_APlanFindsItToo(t *testing.T) {
	h, _, _ := clearStack(t)
	state := func() string {
		return toolTextContent(t, callTool(t, h.session, "state", map[string]any{"stack": "payments", "address": vaultAddr}))
	}
	if !strings.Contains(state(), "Clear-second-token") {
		t.Fatalf("hidden before anything had the schema: %s", state())
	}
	h.plan(t, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{vaultAddr}})
	if strings.Contains(state(), "Clear-") {
		t.Errorf("shown after the plan: %s", state())
	}
}
