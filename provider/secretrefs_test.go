package provider

import (
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

var refSalt = []byte("salt")

func declaredSecrets() *Secrets {
	var s Secrets
	s.Declare("pw", `made-up "pass" & word`)
	s.Declare("tok", "made-up-token")
	return &s
}

func mustRedact(t *testing.T, state json.RawMessage) string {
	t.Helper()
	r, err := Redact("", "t", secretsBlock, refSalt, state)
	if err != nil {
		t.Fatal(err)
	}
	return string(r)
}

// TestSecrets_Fill: every reference in a sensitive attribute becomes the
// value, at any depth, and uses has the reference and the fingerprint that
// Redact gives the same value.
func TestSecrets_Fill(t *testing.T) {
	s := declaredSecrets()
	filled, uses, err := s.Fill("", "", secretsBlock, refSalt, json.RawMessage(
		`{"name":"n","password":{"$secret":{"name":"pw"}},"keys":{"a":{"$secret":{"name":"tok"}},"b":"typed"},"login":[{"user":"u"},{"user":"v","token":{"$secret":{"name":"tok"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	_ = json.Unmarshal(filled, &got)
	_ = json.Unmarshal([]byte(`{"name":"n","password":"made-up \"pass\" & word","keys":{"a":"made-up-token","b":"typed"},"login":[{"user":"u"},{"user":"v","token":"made-up-token"}]}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sent: %s", filled)
	}
	if len(uses) != 3 {
		t.Fatalf("uses: %+v", uses)
	}
	redacted := mustRedact(t, filled)
	for path, u := range uses {
		if !strings.Contains(redacted, u.SHA256) || u.SHA256 == "" {
			t.Errorf("%s: %s is not in %s", path, u.SHA256, redacted)
		}
		if ref := string(u.Reference); strings.Contains(ref, "made-up") || strings.Contains(ref, "typed") || !strings.Contains(ref, `"$secret"`) {
			t.Errorf("%s: %s", path, ref)
		}
	}
	if ref := string(uses["login.1.token"].Reference); ref != `{"$secret":{"name":"tok"}}` {
		t.Errorf("in a block: %s", ref)
	}

	for name, state := range map[string]string{
		"not sensitive":           `{"name":{"$secret":{"name":"pw"}}}`,
		"not sensitive, in block": `{"login":[{"user":{"$secret":{"name":"pw"}}}]}`,
		"never read":              `{"password":{"$secret":{"name":"other"}}}`,
		"not a reference":         `{"password":{"$secret":{"path":"made-up-path"}}}`,
	} {
		if _, _, err := s.Fill("", "", secretsBlock, refSalt, json.RawMessage(state)); err == nil || strings.Contains(err.Error(), "made-up") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What a value looks like is not looked at.
	var odd Secrets
	odd.Declare("pw", `{"$secret":{"name":"pw"}}`)
	if filled, _, err := odd.Fill("", "", secretsBlock, refSalt, json.RawMessage(`{"password":{"$secret":{"name":"pw"}}}`)); err != nil || string(filled) != `{"password":"{\"$secret\":{\"name\":\"pw\"}}"}` {
		t.Errorf("a value like a reference: %s, %v", filled, err)
	}
	if same, uses, err := s.Fill("", "", secretsBlock, refSalt, json.RawMessage(`null`)); err != nil || string(same) != "null" || uses != nil {
		t.Errorf("null: %s, %v, %v", same, uses, err)
	}
}

// TestSecrets_Restore: what was read comes back as it was read, and what
// nobody has read stays a fingerprint.
func TestSecrets_Restore(t *testing.T) {
	read := json.RawMessage(`{"name":"n","password":"made-up","pin":90210,"keys":{"a":"b"},"login":[{"user":"u","token":"made-up"}]}`)
	redacted := json.RawMessage(mustRedact(t, read))
	var s Secrets
	if got := s.Restore("", "t", secretsBlock, refSalt, redacted); string(got) != string(redacted) {
		t.Errorf("not read yet: %s", got)
	}
	s.Learn("", "t", secretsBlock, refSalt, read)
	var got, want any
	_ = json.Unmarshal(s.Restore("", "t", secretsBlock, refSalt, redacted), &got)
	_ = json.Unmarshal(read, &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v; want %v", got, want)
	}
	// A fingerprint at an attribute that is not sensitive is not turned into
	// the value, which would then be stored.
	var m map[string]any
	_ = json.Unmarshal(redacted, &m)
	m["name"] = m["password"]
	moved, _ := json.Marshal(m)
	got = nil
	_ = json.Unmarshal(s.Restore("", "t", secretsBlock, refSalt, moved), &got)
	if m := got.(map[string]any); !isRedactedMarker(m["name"]) || m["password"] != "made-up" {
		t.Errorf("moved to a plain attribute: %v", got)
	}
	// Unless it was read right there.
	s.Read("t", refSalt, json.RawMessage(`{"name":"made-up"}`))
	_ = json.Unmarshal(s.Restore("", "t", secretsBlock, refSalt, moved), &got)
	if m := got.(map[string]any); m["name"] != "made-up" {
		t.Errorf("read there: %v", got)
	}
}

// TestSecrets_Hide: a provider's answer that has the value in an attribute
// nothing marks sensitive.
func TestSecrets_Hide(t *testing.T) {
	s := declaredSecrets()
	result := json.RawMessage(`{"name":"db://app:made-up-token@host","url":"x=` + url.QueryEscape(`made-up "pass" & word`) + `","list":["a","made-up-token"],"planned":"made-up-token","n":12345678901234567890,"password":{"$redacted":{"sha256":"ab"}}}`)
	got, err := s.Hide(refSalt, result, json.RawMessage(`{"planned":"made-up-token"}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if !isRedactedMarker(m["name"]) || !isRedactedMarker(m["url"]) || !isRedactedMarker(m["list"].([]any)[1]) || m["list"].([]any)[0] != "a" {
		t.Errorf("still there: %s", got)
	}
	if m["planned"] != "made-up-token" { // the plan, which is in the ledger, has it written out
		t.Errorf("planned: %v", m["planned"])
	}
	if !strings.Contains(string(got), "12345678901234567890") || !strings.Contains(string(got), `{"sha256":"ab"}`) {
		t.Errorf("changed something else: %s", got)
	}
	// What went out as a fingerprint is one again, whatever it is now.
	if got, err := s.Hide(refSalt, json.RawMessage(`{"dsn":"changed","gone":null}`), json.RawMessage(`{"dsn":{"$redacted":{"sha256":"ab"}},"gone":{"$redacted":{"sha256":"cd"}}}`)); err != nil || strings.Contains(string(got), "changed") || !strings.Contains(string(got), `"gone":null`) {
		t.Errorf("%s, %v", got, err)
	}
	clean := json.RawMessage(`{"name":"n"}`)
	if got, err := s.Hide(refSalt, clean, nil); err != nil || string(got) != string(clean) {
		t.Errorf("%s, %v", got, err)
	}
	var none Secrets
	if got, err := none.Hide(refSalt, result, nil); err != nil || string(got) != string(result) {
		t.Errorf("nothing declared: %s, %v", got, err)
	}
	if err := s.Clean(errors.New("bad: made-up-token")); err.Error() != "bad: "+SecretMark {
		t.Error(err)
	}
}

// TestSecrets_FillSettings: a reference anywhere in a provider's settings
// becomes the value, and nothing else changes.
func TestSecrets_FillSettings(t *testing.T) {
	got, err := declaredSecrets().FillSettings(json.RawMessage(`{"id":12345678901234567890,"a":[{"b":{"$secret":{"name":"tok"}}}],"c":{"$secret":{"name":"pw"}}}`))
	if want := `{"a":[{"b":"made-up-token"}],"c":"made-up \"pass\" \u0026 word","id":12345678901234567890}`; err != nil || string(got) != want {
		t.Errorf("%s, %v", got, err)
	}
	if got, err := declaredSecrets().FillSettings(json.RawMessage(`{"a":{"$secret":{"name":"other"}}}`)); err == nil || got != nil {
		t.Errorf("%s, %v", got, err)
	}
}

// TestWrittenOut names each sensitive setting with a value, and no value.
func TestWrittenOut(t *testing.T) {
	for config, want := range map[string][]string{
		`{"password":"a","pin":0,"name":"n"}`:                                                   {"password", "pin"},
		`{"password":{"$secret":{"name":"pw"}},"keys":{"a":{"$secret":{"name":"tok"}},"b":""}}`: nil,
		`{"password":"","keys":{},"login":null}`:                                                nil,
		`{"login":[{"user":"u","token":"a"}],"keys":{"a":{"$secret":{"name":"tok"}},"b":"c"}}`:  {"keys", "login.0.token"},
		`null`: nil,
	} {
		if got, err := WrittenOut("", secretsBlock, json.RawMessage(config)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, %v", config, got, err)
		}
	}
}
