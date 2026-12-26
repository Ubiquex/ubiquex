package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func rawMap(kv ...string) map[string]json.RawMessage {
	m := map[string]json.RawMessage{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = json.RawMessage(kv[i+1])
	}
	return m
}

func finger(sha string) string { return `{"$redacted":{"sha256":"` + sha + `"}}` }
func named(name string) string { return `{"$secret":{"name":"` + name + `"}}` }

func wantJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var a, w any
	if json.Unmarshal(b, &a) != nil || json.Unmarshal([]byte(want), &w) != nil || !reflect.DeepEqual(a, w) {
		t.Errorf("%s: %s; want %s", what, b, want)
	}
}

// TestPlaceUses: the ledger has a reference beside its own fingerprint, also
// if a provider gave a list back in another order, or no value at all.
func TestPlaceUses(t *testing.T) {
	use := func(sha string) SecretUse { return SecretUse{SHA256: sha} }
	for _, c := range []struct {
		name, state string
		uses        map[string]SecretUse
		want        map[string]string
	}{
		{"where it was sent", `{"p":` + finger("a") + `}`, map[string]SecretUse{"p": use("a")}, map[string]string{"p": "p"}},
		{"another order", `{"u":[{"p":` + finger("b") + `},{"p":` + finger("a") + `}]}`,
			map[string]SecretUse{"u.0.p": use("a"), "u.1.p": use("b")}, map[string]string{"u.0.p": "u.1.p", "u.1.p": "u.0.p"}},
		{"one of them is typed", `{"u":[{"p":` + finger("x") + `},{"p":` + finger("a") + `}]}`,
			map[string]SecretUse{"u.0.p": use("a")}, map[string]string{"u.0.p": "u.1.p"}},
		{"given back as null", `{"p":null}`, map[string]SecretUse{"p": use("a")}, map[string]string{"p": "p"}},
		{"given back changed", `{"p":` + finger("other") + `}`, map[string]SecretUse{"p": use("a")}, map[string]string{"p": "p"}},
		{"the same value twice", `{"p":` + finger("a") + `,"q":` + finger("a") + `}`,
			map[string]SecretUse{"p": use("a"), "q": use("a")}, map[string]string{"p": "p", "q": "q"}},
		{"another attribute has the same value", `{"p":null,"q":` + finger("a") + `}`, map[string]SecretUse{"p": use("a")}, map[string]string{"p": "p"}},
	} {
		var state any
		if err := json.Unmarshal([]byte(c.state), &state); err != nil {
			t.Fatal(err)
		}
		if got := placeUses(state, c.uses); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v; want %v", c.name, got, c.want)
		}
	}
}

// TestWithoutKeptSecrets: a config that has the same name as the ledger is
// no change, and one that has another name, or a value, is.
func TestWithoutKeptSecrets(t *testing.T) {
	state := `{"name":"n","p":` + finger("a") + `,"u":[{"p":` + finger("b") + `},{"p":` + finger("c") + `}],"hidden":null}`
	refs := rawMap("p", named("one"), "u.0.p", named("two"), "u.1.p", named("three"), "hidden", named("four"))
	for _, c := range []struct{ name, config, before, after string }{
		{"the same", `{"name":"n","p":` + named("one") + `,"u":[{"p":` + named("two") + `},{"p":` + named("three") + `}],"hidden":` + named("four") + `}`, `{}`, `{}`},
		{"another name", `{"name":"n","p":` + named("other") + `,"u":[{"p":` + named("two") + `},{"p":` + named("three") + `}],"hidden":null}`,
			`{"p":` + finger("a") + `}`, `{"p":` + named("other") + `}`},
		{"a value", `{"name":"n","p":"typed","u":[{"p":` + named("two") + `},{"p":` + named("three") + `}],"hidden":null}`,
			`{"p":` + finger("a") + `}`, `{"p":"typed"}`},
		{"an element less", `{"name":"n","p":` + named("one") + `,"u":[{"p":` + named("three") + `}],"hidden":null}`,
			`{"u":[{"p":` + finger("b") + `},{"p":` + finger("c") + `}]}`, `{"u":[{"p":` + finger("c") + `}]}`},
	} {
		var config map[string]any
		if err := json.Unmarshal([]byte(c.config), &config); err != nil {
			t.Fatal(err)
		}
		kept, err := WithoutKeptSecrets(config, json.RawMessage(state), refs)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(kept)
		before, after, err := DiffAttributes(json.RawMessage(state), b)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, c.name+", before", before, c.before)
		wantJSON(t, c.name+", after", after, c.after)
	}
}

// TestAsSent: what a read is compared with holds the fingerprints of what
// was sent, and leaves out what the provider gives no value back for.
func TestAsSent(t *testing.T) {
	mod := Modification{Before: rawMap("p", finger("old"), "note", `"x"`), After: rawMap("p", named("pw"), "note", `"y"`)}
	uses := map[string]SecretUse{"p": {Reference: json.RawMessage(named("pw")), SHA256: "new"}}
	for _, c := range []struct{ name, observed, before, after, unseen string }{
		{"it went through", `{"p":` + finger("new") + `,"note":"y"}`, `{"p":` + finger("old") + `,"note":"x"}`, `{"p":` + finger("new") + `,"note":"y"}`, `null`},
		{"no value given back", `{"p":null,"note":"y"}`, `{"note":"x"}`, `{"note":"y"}`, `["p"]`},
		{"not even the attribute", `{"note":"y"}`, `{"note":"x"}`, `{"note":"y"}`, `["p"]`},
	} {
		sent, unseen, err := AsSent(mod, uses, json.RawMessage(c.observed))
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, c.name+", before", sent.Before, c.before)
		wantJSON(t, c.name+", after", sent.After, c.after)
		wantJSON(t, c.name+", unseen", unseen, c.unseen)
	}
	// In a list, which is compared whole.
	list := Modification{Before: rawMap("u", `[{"n":1,"p":`+finger("old")+`}]`), After: rawMap("u", `[{"n":1,"p":`+named("pw")+`}]`)}
	uses = map[string]SecretUse{"u.0.p": {SHA256: "new"}}
	sent, _, err := AsSent(list, uses, json.RawMessage(`{"u":[{"n":1,"p":`+finger("new")+`}]}`))
	if err != nil {
		t.Fatal(err)
	}
	wantJSON(t, "in a list", sent.After, `{"u":[{"n":1,"p":`+finger("new")+`}]}`)
	sent, unseen, err := AsSent(list, uses, json.RawMessage(`{"u":[{"n":1,"p":null}]}`))
	if err != nil || len(sent.Before)+len(sent.After) != 0 || len(unseen) != 1 {
		t.Errorf("in a list, not shown: %+v, %v, %v", sent, unseen, err)
	}
	if got, _, err := AsSent(mod, nil, json.RawMessage(`{}`)); err != nil || !reflect.DeepEqual(got, mod) {
		t.Errorf("nothing from a secret: %+v, %v", got, err)
	}
}

// TestSecretName: exactly the one shape.
func TestSecretName(t *testing.T) {
	for raw, want := range map[string]string{
		named("a"): "a", `{"$secret":{"name":""}}`: "", `{"$secret":{"name":"a","x":1}}`: "", `{"$secret":{"name":"a"},"x":1}`: "",
		`{"$secret":"a"}`: "", `"$secret"`: "", `{"$secret":{"backend":"b","path":"p"}}`: "",
	} {
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		if got, ok := SecretName(v); got != want || ok != (want != "") {
			t.Errorf("%s: %q, %v", raw, got, ok)
		}
	}
	if _, ok := SecretNames(json.RawMessage(`[{"$secret":{"backend":"b"}}]`)); ok {
		t.Error("the old shape is taken as a reference")
	}
	if names, ok := SecretNames(json.RawMessage(`{"a":[` + named("z") + `],"b":` + named("a") + `,"c":` + named("z") + `}`)); !ok || strings.Join(names, " ") != "a z" {
		t.Errorf("%v, %v", names, ok)
	}
}
