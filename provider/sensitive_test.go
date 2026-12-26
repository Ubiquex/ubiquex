package provider

import (
	"encoding/json"
	"slices"
	"testing"
)

// TestSensitivity_Places: the list that a ledger's reader without a schema
// goes by has every place that At knows, a map's key as * and a list with no
// segment.
func TestSensitivity_Places(t *testing.T) {
	token := []Attribute{{Name: "label"}, {Name: "token", Sensitive: true}}
	block := Block{
		Attributes: []Attribute{
			{Name: "password", Type: json.RawMessage(`"string"`), Sensitive: true},
			{Name: "note", Type: json.RawMessage(`"string"`)},
			{Name: "one", Type: json.RawMessage(`["object",{"label":"string","token":"string"}]`), NestedAttributes: token},
			{Name: "keyed", Type: json.RawMessage(`["map",["object",{"label":"string","token":"string"}]]`), NestedAttributes: token},
		},
		NestedBlocks: []NestedBlock{
			{TypeName: "login", Nesting: NestingList, Block: Block{Attributes: token}},
			{TypeName: "by_key", Nesting: NestingMap, Block: Block{Attributes: token}},
		},
	}
	s := SensitivityOf("", "t", block)
	if got, want := s.Places(), []string{"by_key.*.token", "keyed.*.token", "login.token", "one.token", "password"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	for path, want := range map[string]bool{
		"password": true, "one.token": true, "keyed.k.token": true, `keyed["a.b"].token`: true, "login.0.token": true, "login.token": true, "by_key.k.token": true,
		"note": false, "one": false, "one.label": false, "keyed.token": false, "keyed.a.b.token": false, "login.0.label": false, "nothing": false, "nothing.token": false,
	} {
		if s.At(path) != want {
			t.Errorf("At(%s) is %v", path, !want)
		}
	}
}

// TestFitState: what the schema no longer has, or has another type for now,
// is left out, and everything else stays.
func TestFitState(t *testing.T) {
	block := Block{Attributes: []Attribute{
		{Name: "id", Type: json.RawMessage(`"string"`)}, {Name: "size", Type: json.RawMessage(`"number"`)}, {Name: "tags", Type: json.RawMessage(`["map","string"]`)}}}
	for state, want := range map[string]string{
		`{"id":"a","size":3,"tags":{"x":"y"}}`:              `{"id":"a","size":3,"tags":{"x":"y"}}`,
		`{"id":"a","dropped":true,"size":{"now":"object"}}`: `{"id":"a"}`,
		`{"id":null}`: `{"id":null}`,
		`[]`:          ``,
		`null`:        ``,
	} {
		if got := string(FitState(block, json.RawMessage(state))); got != want {
			t.Errorf("%s: %s, want %s", state, got, want)
		}
	}
}
