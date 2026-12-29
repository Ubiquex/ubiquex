package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/provider"
)

// UBI-355. fake_vault has a sensitive attribute of every kind, and its reads
// leave what the API never returns as it was sent. Every value is made up.

const vaultAddr = "payments.fake_vault.b"

// vaultStack is a served stack whose ledger has only its settings, with the
// secrets of secretStack.
func vaultStack(t *testing.T) *changeHarness { return vaultStackFrom(t, "") }

// vaultStackFrom is that over a copy of the ledger in the directory from, whose api/
// is what the provider has.
func vaultStackFrom(t *testing.T, from string) *changeHarness {
	t.Helper()
	root := t.TempDir()
	t.Setenv("FAKEPROVIDER_MODE", "vault-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	t.Setenv(pwVar, pwValue)
	t.Setenv(otherVar, otherValue)
	if from != "" {
		for path, content := range snapshot(t, from) {
			to := filepath.Join(root, path)
			if in, ok := strings.CutPrefix(filepath.ToSlash(path), "api/"); ok {
				to = filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), in)
			}
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, to, content)
		}
	}
	withSettings(t, root, "payments", secrets("db_password", "other"))
	// What no schema can say: every setting, and one field of a list of objects.
	was := provider.SensitiveOverrides
	provider.SensitiveOverrides = slices.Clone(was)
	for _, source := range []string{fakeSource, ""} { // "" is in ledgers of an older ubx
		provider.SensitiveOverrides = append(provider.SensitiveOverrides,
			provider.SensitiveOverride{Source: source, Type: "fake_vault", Path: "settings"}, provider.SensitiveOverride{Source: source, Type: "fake_vault", Path: "report.body"})
	}
	t.Cleanup(func() { provider.SensitiveOverrides = was })
	return newChangeHarnessFor(t, root, vaultAddr)
}

// vault is an intent's resource b with config, which has name in it already.
func vault(op string, config map[string]any) map[string]any {
	all := map[string]any{"name": "vault-b"}
	for k, v := range config {
		all[k] = v
	}
	return map[string]any{"type": "fake_vault", "name": "b", "op": op, "config": all}
}

// inAPI is what the provider's API holds for b, and set changes it there.
func inAPI(t *testing.T) (held map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &held); err != nil {
		t.Fatal(err)
	}
	return held
}

func setInAPI(t *testing.T, key string, v any) {
	t.Helper()
	held := inAPI(t)
	held[key] = v
	raw, err := json.Marshal(held)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"), string(raw))
}

func vaultApplied(t *testing.T, h *changeHarness, intent map[string]any) string {
	t.Helper()
	id := h.planApproved(t, intent)
	if out := h.apply(t, id); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	return id
}

func scanned(t *testing.T, h *changeHarness) scanServedResource {
	t.Helper()
	var out scanServedJSON
	callToolJSON(t, h.session, "scan", map[string]any{"stack": "payments", "address": vaultAddr}, &out)
	return out.Resources[0]
}

// sensitiveKinds is a config for each kind of sensitive attribute, with v in
// it, and the path that an apply record and a refusal name it by.
func sensitiveKinds(v any) map[string]struct {
	path   string
	config map[string]any
} {
	in := func(label string) map[string]any { return map[string]any{"label": label, "token": v} }
	type kind = struct {
		path   string
		config map[string]any
	}
	return map[string]kind{
		"top level":                     {"password", map[string]any{"password": v}},
		"nested block":                  {"login.0.token", map[string]any{"login": []any{in("a")}}},
		"nested attribute, single":      {"one.token", map[string]any{"one": in("a")}},
		"nested attribute, list":        {"many.0.token", map[string]any{"many": []any{in("a")}}},
		"nested attribute, set":         {"some.0.token", map[string]any{"some": []any{in("a")}}},
		"nested attribute, map":         {"keyed.k.token", map[string]any{"keyed": map[string]any{"k": in("a")}}},
		"nested attribute, dotted key":  {`keyed["x.y"].token`, map[string]any{"keyed": map[string]any{"x.y": in("a")}}},
		"in a list, dotted key":         {`hosts.0.users["x.y"].token`, map[string]any{"hosts": []any{map[string]any{"label": "h", "tags": nil, "users": map[string]any{"x.y": in("a")}}}}},
		"nested attribute, two levels":  {"deep.parts.0.token", map[string]any{"deep": map[string]any{"label": "d", "parts": []any{in("a")}}}},
		"override":                      {"settings", map[string]any{"settings": map[string]any{"KEY": v}}},
		"override in a list of objects": {"report.0.body", map[string]any{"report": []any{map[string]any{"title": "a", "body": v}}}},
	}
}

// TestSecrets_EveryKind: what is sensitive is the same for the refusal of a
// typed value, for $secret, for the apply record, for what is read and shown
// and for the schema tool.
func TestSecrets_EveryKind(t *testing.T) {
	const typed = "Typed-made-up-1"
	for name, k := range sensitiveKinds(ref("db_password")) {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			before := snapshot(t, h.root)
			msg := callToolError(t, h.session, "plan", planArgs("payments", change("add b", vault("create", sensitiveKinds(typed)[name].config))))
			saysAll(t, "a typed value", msg, []string{"a value is written into a sensitive attribute", vaultAddr + ": " + k.path})
			if strings.Contains(msg, "Typed") {
				t.Errorf("repeats what was typed: %s", msg)
			}
			if after := snapshot(t, h.root); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Error("a refused plan left something on disk")
			}

			id := vaultApplied(t, h, change("add b", vault("create", k.config)))
			uses, _ := json.Marshal(lastApply(t, h.root, id).Secrets)
			use := lastApply(t, h.root, id).Secrets[k.path]
			if use.SHA256 == "" || !strings.Contains(string(uses), `{"$secret":{"name":"db_password"}}`) {
				t.Fatalf("the apply record: %s", uses)
			}
			if held, _ := json.Marshal(inAPI(t)); !strings.Contains(string(held), "Made-up") {
				t.Fatalf("the provider holds %s", held)
			}
			state := toolTextContent(t, callTool(t, h.session, "state", map[string]any{"stack": "payments", "address": vaultAddr}))
			if !strings.Contains(state, use.SHA256) {
				t.Errorf("the state: %s", state)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
			// The provider's error quotes the new value and the old one.
			t.Setenv("FAKEPROVIDER_APPLY_MODE", "fail-quoting")
			failed := h.planApproved(t, change("the other", vault("modify", sensitiveKinds(ref("other"))[name].config)))
			answer := toolTextContent(t, callTool(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": failed}))
			if !strings.Contains(answer, "bad request") || strings.Contains(answer, "ade-up") {
				t.Errorf("the failed apply: %s", answer)
			}
			t.Setenv("FAKEPROVIDER_APPLY_MODE", "")
			// Somebody changes it. The drift has it as fingerprints.
			held, _ := json.Marshal(inAPI(t))
			sent, _ := json.Marshal(pwValue)
			writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"), strings.Replace(string(held), string(sent), `"Changed-made-up"`, 1))
			drift := toolTextContent(t, callTool(t, h.session, "scan", map[string]any{"stack": "payments", "address": vaultAddr}))
			if !strings.Contains(drift, `"status":"drifted"`) || strings.Contains(drift, "ade-up") {
				t.Errorf("scan: %s", drift)
			}
			for path, content := range snapshot(t, h.root) {
				if strings.Contains(content, "ade-up") {
					t.Errorf("%s has the value", path)
				}
			}
		})
	}
}

// TestMCPSchema_MarksEveryKind: the schema tool says of every kind that it is
// sensitive, and says so of nothing else.
func TestMCPSchema_MarksEveryKind(t *testing.T) {
	h := vaultStack(t)
	var out schemaTypeJSON
	callToolJSON(t, h.session, "schema", map[string]any{"stack": "payments", "type": "fake_vault"}, &out)
	var got []string
	var walk func(prefix string, b schemaBlockJSON)
	attrs := func(prefix string, all []schemaAttrJSON) {
		var in func(string, []schemaAttrJSON)
		in = func(prefix string, all []schemaAttrJSON) {
			for _, a := range all {
				if a.Sensitive {
					got = append(got, prefix+a.Name)
				}
				for _, part := range a.SensitiveParts {
					got = append(got, prefix+a.Name+" has "+part)
				}
				in(prefix+a.Name+".", a.Nested)
			}
		}
		in(prefix, all)
	}
	walk = func(prefix string, b schemaBlockJSON) {
		attrs(prefix, b.Attributes)
		for _, nb := range b.Blocks {
			walk(prefix+nb.Name+".", nb.Block)
		}
	}
	walk("", out.Block)
	slices.Sort(got)
	want := []string{"api_key", "deep.parts.token", "hosts.users.token", "keyed.token", "login.token", "many.token", "one.token", "password", "report has body", "settings", "some.token"}
	if !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
