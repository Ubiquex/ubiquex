package provider

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

var secretsBlock = Block{
	Attributes: []Attribute{{Name: "name", Type: []byte(`"string"`)}, {Name: "password", Type: []byte(`"string"`), Sensitive: true},
		{Name: "pin", Type: []byte(`"number"`), Sensitive: true}, {Name: "keys", Type: []byte(`["map","string"]`), Sensitive: true}},
	NestedBlocks: []NestedBlock{{TypeName: "login", Nesting: NestingList, Block: Block{Attributes: []Attribute{{Name: "user"}, {Name: "token", Sensitive: true}}}}},
}

// TestSecrets_Clean: a sensitive value is taken out of an error in the
// forms an error message quotes it in, and nothing else is.
func TestSecrets_Clean(t *testing.T) {
	const password = `hunter2"<&> \x/é`
	state, err := json.Marshal(map[string]any{"name": "orders", "password": password, "pin": 90210, "keys": map[string]any{"api": "key-in-a-map"},
		"login": []any{map[string]any{"user": "dana", "token": "nested-token"}}})
	if err != nil {
		t.Fatal(err)
	}
	var s Secrets
	s.Learn("", "t", secretsBlock, nil, state)
	quoted, _ := json.Marshal(password)
	for what, form := range map[string]string{
		"raw": password, "JSON": string(quoted), "%q": fmt.Sprintf("%q", password), "%+q": fmt.Sprintf("%+q", password),
		"query": url.QueryEscape(password), "path": url.PathEscape(password), "base64": base64.StdEncoding.EncodeToString([]byte(password)),
		"number": "90210", "in a map": "key-in-a-map", "in a block": "nested-token",
	} {
		got := s.Clean(errors.New("orders for dana: bad value " + form + ", try again")).Error()
		if strings.Contains(got, form) || !strings.Contains(got, SecretMark) || !strings.HasPrefix(got, "orders for dana: bad value ") || !strings.HasSuffix(got, ", try again") {
			t.Errorf("%s: %s", what, got)
		}
	}
	plain := errors.New("orders for dana: no such thing")
	if got := s.Clean(plain); got != plain {
		t.Errorf("an error with no secret in it was changed: %v", got)
	}
	if s.Clean(nil) != nil {
		t.Error("nil became an error")
	}
}

func TestSecrets_CleanKeepsWhatTheErrorIs(t *testing.T) {
	var s Secrets
	s.Learn("", "t", secretsBlock, nil, json.RawMessage(`{"password":"swordfish"}`))
	err := s.Clean(fmt.Errorf("apply: %w", &DiagnosticError{Messages: []string{"swordfish is too short"}}))
	var diag *DiagnosticError
	if !errors.As(err, &diag) || strings.Contains(err.Error(), "swordfish") {
		t.Errorf("%v", err)
	}
}

func TestSecrets_ShortAndPartValues(t *testing.T) {
	var s Secrets
	s.Learn("", "t", secretsBlock, nil, json.RawMessage(`{"password":"ab","pin":7}`))
	if got := s.Clean(errors.New("table ab, 'ab', code 7, 17 tables")).Error(); got != "table (sensitive value), '(sensitive value)', code (sensitive value), 17 tables" {
		t.Error(got)
	}
	var k Secrets
	k.Learn("", "t", secretsBlock, nil, json.RawMessage(`{"password":"-----BEGIN KEY-----\nline-one\nline-two\n","keys":{"json":"{\"secret_id\":\"inner-secret\"}"}}`))
	if got := k.Clean(errors.New("line 2: line-one is bad; inner-secret was refused")).Error(); got != "line 2: (sensitive value) is bad; (sensitive value) was refused" {
		t.Error(got)
	}
	// A value that holds another goes whole.
	var w Secrets
	w.Learn("", "t", secretsBlock, nil, json.RawMessage(`{"password":"abcd","keys":{"long":"abcd-efgh"}}`))
	if got := w.Clean(errors.New("got abcd-efgh")).Error(); got != "got (sensitive value)" {
		t.Error(got)
	}
}

// TestSecrets_WhatIsNotASecret: a fingerprint, an empty value, a boolean
// and an attribute not marked sensitive are left where they stand.
func TestSecrets_WhatIsNotASecret(t *testing.T) {
	var s Secrets
	s.Learn("", "t", secretsBlock, nil, json.RawMessage(`{"name":"orders","password":{"$redacted":{"sha256":"abcdef0123"}},"keys":{"a":"","b":true}}`))
	s.Learn("", "t", secretsBlock, nil, json.RawMessage(`null`))
	s.Learn("", "t", secretsBlock, nil, nil)
	msg := "orders: abcdef0123 is true"
	if got := s.Clean(errors.New(msg)).Error(); got != msg {
		t.Error(got)
	}
}

func TestSecrets_Overrides(t *testing.T) {
	withOverrides(t, []SensitiveOverride{{Source: "x/y", Type: "t", Path: "name"}})
	var s Secrets
	s.Learn("x/y", "t", secretsBlock, nil, json.RawMessage(`{"name":"overridden"}`))
	if got := s.Clean(errors.New("bad: overridden")).Error(); got != "bad: "+SecretMark {
		t.Error(got)
	}
}
