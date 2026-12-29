package cli

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// UBI-351, ADR 0013: a sensitive attribute is set by naming a secret that
// the stack's config declares. Every value here is made up.

const (
	pwVar    = "UBX_TEST_DB_PASSWORD"
	otherVar = "UBX_TEST_OTHER_PASSWORD"
	// pwValue is written differently in each encoding an error could use.
	pwValue    = `Made-up "pw" <&> 1/2+é\x`
	otherValue = "Made-up-other-one"
)

func ref(name string) map[string]any {
	return map[string]any{"$secret": map[string]any{"name": name}}
}

func widget(op, name string, password any) map[string]any {
	config := map[string]any{"name": "widget-" + name}
	if password != nil {
		config["password"] = password
	}
	return map[string]any{"type": "fake_widget", "name": name, "op": op, "config": config}
}

func change(summary string, resources ...any) map[string]any {
	return map[string]any{"intent": map[string]any{"summary": summary}, "resources": resources}
}

// secretStack is a served stack that declares db_password and other, with
// both set.
func secretStack(t *testing.T) *changeHarness {
	t.Helper()
	root, addr := servedFixtureStack(t)
	config, err := os.ReadFile(filepath.Join(root, ".ubx", "config"))
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, root, string(config)+"\n[secrets]\ndb_password = { env = \""+pwVar+"\" }\nother = { env = \""+otherVar+"\" }\n")
	t.Setenv(pwVar, pwValue)
	t.Setenv(otherVar, otherValue)
	return newChangeHarnessFor(t, root, addr)
}

// atProvider is what the provider holds for widget name, as it keeps it.
func atProvider(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "widget-"+name+".msgpack"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lastApply(t *testing.T, root, id string) *core.ResourceApply {
	t.Helper()
	attempts, err := core.Open(root).ApplyAttempts(id)
	if err != nil || len(attempts) == 0 {
		t.Fatalf("%d attempts, %v", len(attempts), err)
	}
	return attempts[len(attempts)-1].Resources[0]
}

// valueForms is v in every form something could have written it in.
func valueForms(v string) []string {
	j, _ := json.Marshal(v)
	jj, _ := json.Marshal(string(j))
	trim := func(s string) string { return strings.Trim(s, `"`) }
	return []string{v, trim(string(j)), trim(string(jj)), trim(strconv.Quote(v)), trim(strconv.QuoteToASCII(v)), url.QueryEscape(v), url.PathEscape(v), html.EscapeString(v),
		base64.StdEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)), fmt.Sprintf("%x", v)}
}

// captured is everything written to this process's stdout and stderr while
// do runs.
func captured(t *testing.T, do func()) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	do()
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestSecrets_ValueGoesOnlyToTheProvider looks for the value everywhere it
// must not be: a plan, a render, the page, every file under the stack's root
// (the ledger, the apply records, the plan files), every tool's answer, what
// the CLI prints, stdout, stderr and errors. It does so for a provider that
// works, one that quotes the value in its error in five forms and on its own
// stderr, before and after making the change, and one that copies the value
// into an attribute that is not sensitive.
func TestSecrets_ValueGoesOnlyToTheProvider(t *testing.T) {
	for _, mode := range []string{"ok", "fail-quoting-password", "apply-then-fail-quoting-password", "copy-password"} {
		for _, by := range []string{"mcp", "cli"} {
			t.Run(mode+", "+by, func(t *testing.T) {
				h := secretStack(t)
				seen := map[string]string{}
				say := func(what string, v any) {
					s, ok := v.(string)
					if !ok {
						b, err := json.Marshal(v)
						if err != nil {
							t.Fatal(err)
						}
						s = string(b)
					}
					seen[what] += s + "\n"
				}
				call := func(what, tool string, args map[string]any) string {
					args["stack"] = "payments"
					text := toolTextContent(t, callTool(t, h.session, tool, args))
					say(what, text)
					return text
				}
				cli := func(args ...string) string {
					out, err := runUbx(t, nil, append(args, "--ledger-dir", h.root)...)
					say("ubx "+args[0], out+errText(err))
					return out
				}
				withConfigSearchDir(t, h.root)
				last := ""
				output := captured(t, func() {
					for i, intent := range []map[string]any{
						change("add b", widget("create", "b", ref("db_password"))),
						change("another password", widget("modify", "b", ref("other"))),
						change("the first again", widget("modify", "b", ref("db_password"))),
					} {
						if i > 0 && strings.HasSuffix(mode, "quoting-password") {
							break // the create's result is unknown
						}
						if i > 1 && mode == "copy-password" {
							break // the copy changed, which is drift
						}
						last = []string{pwValue, otherValue, pwValue}[i]
						t.Setenv("FAKEPROVIDER_APPLY_MODE", "ok")
						var id string
						if by == "mcp" {
							plan := h.plan(t, intent)
							say("plan", plan)
							_, page := getPage(t, plan.ApprovalURL)
							say("the page", page)
							h.approve(t, plan.ApprovalURL)
							_, page = getPage(t, plan.ApprovalURL)
							say("the page", page)
							id = plan.ProposalHash
							t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
							call("apply", "apply", map[string]any{"proposal_hash": id})
						} else {
							// ubx plan takes a file with the stack in it.
							intent["stack"], intent["kind"], intent["schema_version"] = "payments", "ubx:intent/v1", 1
							raw, _ := json.Marshal(intent)
							file := filepath.Join(t.TempDir(), "intent.json")
							writeFile(t, file, string(raw))
							planned := mustExtractPlanHash(t, h.root, cli("plan", file))
							cli("resolve", file, "--out", filepath.Join(h.root, "resolved.json"))
							t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
							cli("ship", planned, "--yes")
							id = ledgerHead(t, h.root)
						}
						if ra := lastApply(t, h.root, id); len(ra.Secrets) != 1 {
							t.Errorf("the apply record's secrets: %+v", ra)
						}
					}
					call("why", "why", map[string]any{"subject": ledgerHead(t, h.root)})
					call("why", "why", map[string]any{"subject": widgetBAddr})
					call("history", "history", map[string]any{})
					call("state", "state", map[string]any{"address": widgetBAddr})
					call("schema", "schema", map[string]any{})
					call("schema", "schema", map[string]any{"type": "fake_widget"})
					call("scan", "scan", map[string]any{"address": widgetBAddr})
					say("stacks", toolTextContent(t, callTool(t, h.session, "stacks", map[string]any{})))
					cli("verify")
				})
				say("stdout and stderr", output)
				for path, content := range snapshot(t, h.root) {
					say("the file "+path, content)
				}

				if mode != "fail-quoting-password" && !strings.Contains(atProvider(t, "b"), last) {
					t.Fatal("the provider was not sent the value, so this test shows nothing")
				}
				all := ""
				for what, text := range seen {
					all += text
					for _, v := range []string{pwValue, otherValue} {
						for _, form := range valueForms(v) {
							if strings.Contains(text, form) {
								t.Errorf("%s has %s:\n%s", what, form, text)
							}
						}
					}
					// Where the values come from is for the person who wrote
					// the config.
					if what != "the file .ubx/config" && (strings.Contains(text, pwVar) || strings.Contains(text, otherVar)) {
						t.Errorf("%s names the variable:\n%s", what, text)
					}
				}
				if strings.HasSuffix(mode, "quoting-password") && !strings.Contains(all, "was not accepted") {
					t.Error("the provider's error is nowhere, so this test shows nothing about it")
				}
			})
		}
	}
}

// TestMCPPlan_RefusesTypedSecrets: nothing is planned, and nothing is on
// disk, if a sensitive attribute has a value, or a secret is not declared or
// not in the one shape. Overrides are part of the change.
func TestMCPPlan_RefusesTypedSecrets(t *testing.T) {
	h := secretStack(t)
	before := snapshot(t, h.root)
	const typed = "Typed-made-up-1"
	refuse := func(what string, intent map[string]any, says ...string) {
		t.Helper()
		msg := callToolError(t, h.session, "plan", planArgs("payments", intent))
		saysAll(t, what, msg, append(says, "payments.fake_widget.b: password"))
		if strings.Contains(msg, "Typed") || strings.Contains(msg, "VEhp") {
			t.Errorf("%s: repeats what was typed: %s", what, msg)
		}
	}
	right := `{"$secret": {"name": "db_password"}}`
	for what, v := range map[string]any{"a value": typed, "JSON": `{"p":"` + typed + `"}`, "an object": map[string]any{"p": typed}, "a list": []any{typed}} {
		refuse(what, change("add b", widget("create", "b", v)), "a value is written into a sensitive attribute", right)
	}
	override := change("add b", widget("create", "b", nil))
	override["overrides"] = []any{map[string]any{"address": widgetBAddr, "config": map[string]any{"password": typed}}}
	refuse("an override", override, "a value is written into a sensitive attribute")
	refuse("undeclared", change("add b", widget("create", "b", ref("Typed"))), "does not declare", "It declares: db_password, other")
	refuse("the old shape", change("add b", widget("create", "b", map[string]any{"$secret": map[string]any{"backend": "x", "path": typed}})), "it has to be exactly "+right)
	bad := change("add b", map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": ref("db_password")}})
	if msg := callToolError(t, h.session, "plan", planArgs("payments", bad)); !strings.Contains(msg, "does not flag Sensitive: fake_widget.name") {
		t.Errorf("not sensitive: %s", msg)
	}
	if after := snapshot(t, h.root); !reflect.DeepEqual(after, before) {
		t.Error("a refused plan left something on disk")
	}
}

// TestMCPSchema_SaysHowToSetASecret: the format, the names, and not where
// the values come from.
func TestMCPSchema_SaysHowToSetASecret(t *testing.T) {
	h := secretStack(t)
	for _, args := range []map[string]any{{"stack": "payments"}, {"stack": "payments", "type": "fake_widget"}} {
		var out struct {
			Secrets []string `json:"secrets"`
		}
		callToolJSON(t, h.session, "schema", args, &out)
		if !slices.Equal(out.Secrets, []string{"db_password", "other"}) {
			t.Errorf("%v: %v", args, out.Secrets)
		}
		if text := toolTextContent(t, callTool(t, h.session, "schema", args)); strings.Contains(text, "UBX_TEST") || strings.Contains(text, `"env"`) {
			t.Errorf("says where they come from: %s", text)
		}
	}
	// What the description says to write is taken as it stands.
	desc := ""
	tools, err := h.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "schema" {
			desc = tool.Description
		}
	}
	_, form, _ := strings.Cut(desc, "Write exactly ")
	form, _, ok := strings.Cut(form, " in its place")
	var v any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(form, "<name>", "db_password")), &v); !ok || err != nil {
		t.Fatalf("%q: %v", form, err)
	}
	h.plan(t, change("add b", widget("create", "b", v)))

	bare := newChangeHarness(t)
	var out struct {
		Secrets []string `json:"secrets"`
	}
	callToolJSON(t, bare.session, "schema", map[string]any{"stack": "payments"}, &out)
	if out.Secrets == nil || len(out.Secrets) != 0 {
		t.Errorf("a stack that declares none: %v", out.Secrets)
	}
}

// TestMCPApply_MissingSecretAppliesNothing: plan says it, and apply applies
// and records nothing, whichever of the change's resources needs it.
func TestMCPApply_MissingSecretAppliesNothing(t *testing.T) {
	for name, value := range map[string]string{"empty": "", "only white space": " \n"} {
		t.Run(name, func(t *testing.T) {
			h := secretStack(t)
			t.Setenv(otherVar, value)
			p := h.plan(t, change("add a, b and c", widget("create", "a", nil), widget("create", "b", ref("db_password")), widget("create", "c", ref("other"))))
			if !slices.Equal(p.SecretsNotSet, []string{"other"}) {
				t.Errorf("secrets_not_set: %v", p.SecretsNotSet)
			}
			saysAll(t, "next", p.Next, []string{"no value for the secret other", "Tell the human before they approve"})
			h.approve(t, p.ApprovalURL)
			msg := callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": p.ProposalHash})
			saysAll(t, "the refusal", msg, []string{"nothing was applied", "the secret other", "not set, or is empty"})
			if strings.Contains(msg, "db_password") || strings.Contains(msg, "UBX_TEST") {
				t.Errorf("the refusal: %s", msg)
			}
			if got := madeAtProvider(t); got != "" {
				t.Errorf("the provider holds %q", got)
			}
			if attempts, err := core.Open(h.root).ApplyAttempts(p.ProposalHash); err != nil || len(attempts) != 0 {
				t.Errorf("%d attempts, %v", len(attempts), err)
			}
			// Nothing about it is final.
			t.Setenv(otherVar, otherValue)
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
				t.Errorf("%+v", out)
			}
			if p := h.plan(t, change("d", widget("create", "d", ref("other")))); p.SecretsNotSet != nil || strings.Contains(p.Next, "no value for") {
				t.Errorf("set, and plan says: %v, %s", p.SecretsNotSet, p.Next)
			}
		})
	}
}

// TestSecrets_ValueIsReadAtApply: the value is the one the variable has when
// the change is applied, not the one it had when it was planned or approved,
// and it is read once: every resource of the change gets the same.
func TestSecrets_ValueIsReadAtApply(t *testing.T) {
	h := secretStack(t)
	t.Setenv(pwVar, "made-up-at-plan-time")
	id := h.planApproved(t, change("add b and c", widget("create", "b", ref("db_password")), widget("create", "c", ref("db_password"))))
	t.Setenv(pwVar, "made-up-at-apply-time")
	h.apply(t, id)
	for _, name := range []string{"b", "c"} {
		if got := atProvider(t, name); !strings.Contains(got, "made-up-at-apply-time") {
			t.Errorf("%s: %q", name, got)
		}
	}

	reads := 0
	secrets := newStackSecrets(h.served.byName["payments"].file.Config, envSecrets{})
	p, err := core.Open(h.root).Read(h.planApproved(t, change("add d and e", widget("create", "d", ref("db_password")), widget("create", "e", ref("other")))))
	if err != nil {
		t.Fatal(err)
	}
	ledger := core.Open(h.root)
	salt, _ := ledger.Salt()
	pool, closePool, err := newShipPool(t.Context(), h.served.byName["payments"].file.Config, secrets, salt, fakeProviderBinary, "", "", "{}")
	if err != nil {
		t.Fatal(err)
	}
	defer closePool()
	if _, err := executor.Ship(t.Context(), ledger, pool, "", p, executor.ReadSecrets(func(names []string) error {
		reads++
		if !slices.Equal(names, []string{"db_password", "other"}) {
			t.Errorf("reads %v", names)
		}
		return secrets.read(t.Context(), names)
	})); err != nil || reads != 1 {
		t.Errorf("read %d times, %v", reads, err)
	}
	if _, err := executor.Ship(t.Context(), ledger, pool, "", p); err == nil {
		t.Error("applied again")
	}
}

// TestSecrets_LaterChanges: with the name in the ledger beside the
// fingerprint, the same name is no change, another name is one and the page
// shows both, a value that changed under the name is not seen, and the
// resource can still be modified and destroyed.
func TestSecrets_LaterChanges(t *testing.T) {
	h := secretStack(t)
	addr, _ := core.ParseAddress(widgetBAddr)
	refs := func(want string) {
		t.Helper()
		got, err := core.Open(h.root).SecretReferences(addr)
		b, _ := json.Marshal(got)
		if err != nil || string(b) != want {
			t.Errorf("the ledger's references: %s, %v; want %s", b, err, want)
		}
	}
	apply := func(intent map[string]any) string {
		t.Helper()
		id := h.planApproved(t, intent)
		if out := h.apply(t, id); out.Outcome != outcomeApplied {
			t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
		}
		return id
	}
	created := apply(change("add b", widget("create", "b", ref("db_password"))))
	refs(`{"password":{"$secret":{"name":"db_password"}}}`)
	state, _, err := core.Open(h.root).FoldState(addr)
	if err != nil || !strings.Contains(string(state), lastApply(t, h.root, created).Secrets["password"].SHA256) {
		t.Errorf("the state: %s, %v", state, err)
	}

	// The same name. The value is another one, which the plan can't see.
	t.Setenv(pwVar, "made-up-rotated")
	tagged := widget("modify", "b", ref("db_password"))
	tagged["config"].(map[string]any)["tags"] = map[string]any{"env": "prod"}
	p := h.plan(t, change("tag b", tagged))
	if strings.Contains(p.Render, "password\n") || strings.Contains(p.Render, "You approve the names") {
		t.Errorf("the same name is shown as a change:\n%s", p.Render)
	}
	apply(change("tag b", tagged))
	refs(`{"password":{"$secret":{"name":"db_password"}}}`)
	if got := atProvider(t, "b"); !strings.Contains(got, pwValue) || !strings.Contains(got, "prod") {
		t.Errorf("the provider holds %q", got)
	}

	// Another name.
	renamed := widget("modify", "b", ref("other"))
	renamed["config"].(map[string]any)["tags"] = map[string]any{"env": "prod"}
	p = h.plan(t, change("the other password", renamed))
	_, page := getPage(t, p.ApprovalURL)
	saysAll(t, "the page", html.UnescapeString(page), []string{
		`set from {"$secret":{"name":"db_password"}}`, `after   {"$secret":{"name":"other"}}`, `It sets something from "other"`,
		"You approve the names, not the values", "whoever controls that environment decides what is sent"})
	modified := apply(change("the other password", renamed))
	if c := h.why(t, map[string]any{"subject": modified}).Records[0].Changes[0].Attributes; !slices.ContainsFunc(c, func(a whyServedAttrChange) bool {
		return a.Path == "password" && strings.Contains(string(a.Before), `"$redacted"`) && strings.Contains(string(a.After), `"other"`)
	}) {
		t.Errorf("why: %+v", c)
	}
	refs(`{"password":{"$secret":{"name":"other"}}}`)
	if got := atProvider(t, "b"); !strings.Contains(got, otherValue) {
		t.Errorf("the provider holds %q", got)
	}
	m, err := core.Open(h.root).Read(modified)
	if err != nil {
		t.Fatal(err)
	}
	was := func(refs map[string]json.RawMessage) string {
		b, _ := json.Marshal(refs)
		return string(b)
	}
	const first = `{"password":{"$secret":{"name":"db_password"}}}`
	if got := was(m.Delta.Modifies[0].BeforeSecrets); got != first {
		t.Errorf("before_secrets: %s", got)
	}
	// As it was, for a restore.
	old, err := core.Open(h.root).SecretReferencesAt(created, addr)
	if err != nil || was(old) != first {
		t.Errorf("at %s: %s, %v", created, was(old), err)
	}
	id := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{widgetBAddr}})
	if out := h.apply(t, id); out.Outcome != outcomeApplied {
		t.Errorf("destroy: %+v", out.ApplyRecord)
	}
	refs("null")
}

// TestSecrets_ModifyWithUnknownResult: a modify that went through while the
// provider said it failed is settled by comparing what is read with the
// fingerprint of what was sent. The record has no value, and no difference
// that is only the one between a reference and a fingerprint.
func TestSecrets_ModifyWithUnknownResult(t *testing.T) {
	h := secretStack(t)
	h.apply(t, h.planApproved(t, change("add b", widget("create", "b", ref("db_password")))))
	id := h.planApproved(t, change("other", widget("modify", "b", ref("other"))))
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "apply-then-fail-quoting-password")
	h.apply(t, id)
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "ok")
	ra := lastApply(t, h.root, id)
	state, _ := ra.LastState()
	if n := len(ra.Reconciliation); state != core.ResourceApplied || n != 1 || ra.Reconciliation[0].Detail != "" || len(ra.Secrets) != 1 {
		b, _ := json.Marshal(ra)
		t.Errorf("%s", b)
	}
	if out := h.apply(t, id); out.Outcome != "already_applied" {
		t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

// TestSecrets_ProviderThatGivesNoValueBack: many APIs do not return a
// password. A modify of one with an unknown result can't be settled by
// reading it. It ends, and says so, and is not called different.
func TestSecrets_ProviderThatGivesNoValueBack(t *testing.T) {
	h := secretStack(t)
	h.apply(t, h.planApproved(t, change("add b", widget("create", "b", nil))))
	t.Setenv("FAKEPROVIDER_HIDE_PASSWORD", "1")
	id := h.planApproved(t, change("a password", widget("modify", "b", ref("other"))))
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "apply-then-fail-quoting-password")
	h.apply(t, id)
	first, _ := json.Marshal(lastApply(t, h.root, id))
	if state, _ := lastApply(t, h.root, id).LastState(); state != core.ResourceStillUnknown {
		t.Errorf("the first attempt: %s", first)
	}
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "ok")
	out := h.apply(t, id)
	ra := lastApply(t, h.root, id)
	second, _ := json.Marshal(ra)
	if state, _ := ra.LastState(); state != core.ResourceFailed || ra.Reconciliation[len(ra.Reconciliation)-1].Outcome != executor.OutcomeNotShown {
		t.Errorf("the second attempt: %s", second)
	}
	saysAll(t, "the record", string(second), []string{"gives no value back for password", "Apply the change again"})
	if out.Words[executor.OutcomeNotShown] == "" || !strings.Contains(out.Note, "Calling apply again retries") {
		t.Errorf("words %v, note %s", out.Words, out.Note)
	}
	for _, rec := range []string{string(first), string(second)} {
		if strings.Contains(rec, executor.OutcomeNeither) || strings.Contains(rec, "Made-up") {
			t.Errorf("the record: %s", rec)
		}
	}
	// As the record says.
	if out := h.apply(t, id); out.Outcome != outcomeApplied || !strings.Contains(atProvider(t, "b"), otherValue) {
		t.Errorf("again: %+v", out.ApplyRecord)
	}
}

// TestCLI_SecretsBeforeApproval: nobody is asked to approve, and nothing is
// accepted, if the change can't be applied for want of a secret, and
// ubx accept takes no reference that nothing declares.
func TestCLI_SecretsBeforeApproval(t *testing.T) {
	h := secretStack(t)
	withConfigSearchDir(t, h.root)
	intent := change("add b", widget("create", "b", ref("other")))
	intent["stack"], intent["kind"], intent["schema_version"] = "payments", "ubx:intent/v1", 1
	raw, _ := json.Marshal(intent)
	file := filepath.Join(t.TempDir(), "intent.json")
	writeFile(t, file, string(raw))
	planned, err := runUbx(t, nil, "plan", file, "--ledger-dir", h.root)
	if err != nil || !strings.Contains(planned, "$secret:other") {
		t.Fatalf("ubx plan: %v\n%s", err, planned)
	}
	head := ledgerHead(t, h.root)

	t.Setenv(otherVar, "")
	out, err := runUbx(t, nil, "ship", mustExtractPlanHash(t, h.root, planned), "--yes", "--ledger-dir", h.root)
	saysAll(t, "ubx ship", errText(err), []string{"nothing was accepted or applied", "the secret other", "not set, or is empty"})
	if exitCode(err) != 2 || strings.Contains(out, "blast radius") {
		t.Errorf("exit code %d\n%s", exitCode(err), out)
	}
	t.Setenv(otherVar, otherValue)

	resolved := filepath.Join(t.TempDir(), "resolved.json")
	if out, err := runUbx(t, nil, "resolve", file, "--out", resolved, "--ledger-dir", h.root); err != nil {
		t.Fatalf("ubx resolve: %v\n%s", err, out)
	}
	good, err := os.ReadFile(resolved)
	if err != nil {
		t.Fatal(err)
	}
	var p core.Proposal
	if err := json.Unmarshal(good, &p); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct{ ref, says string }{
		"undeclared":    {`{"$secret":{"name":"nobody"}}`, "the secret nobody, which the stack's .ubx/config does not declare. It declares: db_password, other"},
		"the old shape": {`{"$secret":{"backend":"x","path":"y"}}`, "not a reference to a declared secret"},
	} {
		bad := p
		bad.ID = ""
		bad.Delta.Creates = []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"b","config":{"name":"widget-b","password":` + c.ref + `}}`)}
		data, _ := json.Marshal(bad)
		badFile := filepath.Join(t.TempDir(), "bad.json")
		writeFile(t, badFile, string(data))
		if _, err := runUbx(t, nil, "accept", badFile, "--ledger-dir", h.root); !strings.Contains(errText(err), c.says) {
			t.Errorf("ubx accept, %s: %v", what, err)
		}
	}
	if got := ledgerHead(t, h.root); got != head {
		t.Errorf("the ledger moved to %s", got)
	}
	if out, err := runUbx(t, nil, "accept", resolved, "--ledger-dir", h.root); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}
	if out, err := runUbx(t, nil, "ship", ledgerHead(t, h.root), "--ledger-dir", h.root); err != nil || !strings.Contains(atProvider(t, "b"), otherValue) {
		t.Errorf("ubx ship: %v\n%s", err, out)
	}
}

// TestCLI_RefusesTypedSecrets: every command that makes a plan from an intent
// refuses a value typed into a sensitive attribute, does not repeat it, and
// leaves nothing on disk. An SDK program is refused in the same way, and one
// that names a declared secret is planned.
func TestCLI_RefusesTypedSecrets(t *testing.T) {
	const typed = "Typed-made-up-1"
	programs, err := filepath.Abs("testdata/sdk_resolve")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(t *testing.T, h *changeHarness, args ...string) {
		t.Helper()
		withConfigSearchDir(t, h.root)
		before := snapshot(t, h.root)
		out, err := runUbx(t, nil, append(args, "--provider", fakeProviderBinary)...)
		if err == nil {
			t.Fatalf("ubx %s took it:\n%s", args[0], out)
		}
		saysAll(t, "ubx "+args[0], err.Error(), []string{"a value is written into a sensitive attribute", ": password: ", `{"$secret": {"name": "db_password"}}`})
		if strings.Contains(out+err.Error(), "Typed") {
			t.Errorf("ubx %s repeats it: %v\n%s", args[0], err, out)
		}
		if after := snapshot(t, h.root); !maps.Equal(before, after) {
			t.Errorf("ubx %s left something on disk", args[0])
		}
	}
	for _, cmd := range []string{"plan", "resolve"} {
		t.Run(cmd, func(t *testing.T) {
			h := secretStack(t)
			intent := filepath.Join(t.TempDir(), "intent.json")
			writeFile(t, intent, `{"schema_version":1,"kind":"ubx:intent/v1","stack":"payments","intent":{"summary":"add b"},"resources":[`+
				`{"type":"fake_widget","name":"b","op":"create","config":{"name":"b","password":"`+typed+`"}}]}`)
			refused(t, h, cmd, intent, "--ledger-dir", h.root)
		})
		t.Run(cmd+", SDK program", func(t *testing.T) {
			requireDeno(t)
			h := secretStack(t)
			refused(t, h, cmd, filepath.Join(programs, "password_widget.ts"), "--ledger-dir", h.root)
			if out, err := runUbx(t, nil, cmd, filepath.Join(programs, "secret_widget.ts"), "--ledger-dir", h.root, "--provider", fakeProviderBinary); err != nil {
				t.Errorf("a declared secret: %v\n%s", err, out)
			}
		})
	}
	t.Run("promote", func(t *testing.T) {
		requireDeno(t)
		h, source := secretStack(t), t.TempDir()
		program := filepath.Join(programs, "password_widget.ts")
		b, err := os.ReadFile(program)
		if err != nil {
			t.Fatal(err)
		}
		id := appendAcceptedProposal(t, source, "payments", []core.IntentSource{{Kind: "document", Ref: program, ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}}).ID
		refused(t, h, "promote", id, "--ledger-dir", source, "--to", h.root)
	})
}
