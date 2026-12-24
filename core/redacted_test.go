package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIsRedactedValue(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{"redacted marker", json.RawMessage(`{"$redacted":{"sha256":"abc"}}`), true},
		{"plain string", json.RawMessage(`"hunter2"`), false},
		{"plain object", json.RawMessage(`{"name":"widget"}`), false},
		{"redacted key with extra sibling", json.RawMessage(`{"$redacted":{"sha256":"abc"},"extra":1}`), false},
		{"redacted key with non-object value", json.RawMessage(`{"$redacted":"abc"}`), false},
		{"null", json.RawMessage(`null`), false},
		{"array", json.RawMessage(`[1,2,3]`), false},
		{"malformed json", json.RawMessage(`{not json`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRedactedValue(tc.raw); got != tc.want {
				t.Errorf("IsRedactedValue(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCountRedacted(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		want int
	}{
		{"none", json.RawMessage(`{"name":"widget"}`), 0},
		{"one top-level", json.RawMessage(`{"password":{"$redacted":{"sha256":"a"}}}`), 1},
		{
			"nested in object",
			json.RawMessage(`{"auth":{"password":{"$redacted":{"sha256":"a"}},"username":"alice"}}`),
			1,
		},
		{
			"nested in array",
			json.RawMessage(`{"credentials":[{"secret":{"$redacted":{"sha256":"a"}}},{"secret":{"$redacted":{"sha256":"b"}}}]}`),
			2,
		},
		{
			"multiple at different levels",
			json.RawMessage(`{"top_secret":{"$redacted":{"sha256":"a"}},"nested":{"deep_secret":{"$redacted":{"sha256":"b"}}}}`),
			2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CountRedacted(tc.raw); got != tc.want {
				t.Errorf("CountRedacted(%s) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRedactedPaths(t *testing.T) {
	const m = `{"$redacted":{"sha256":"ab"}}`
	embedded, _ := json.Marshal(`{"p":` + m + `}`)
	twice, _ := json.Marshal(`{"inner":` + string(embedded) + `}`)
	cases := []struct {
		name, raw string
		want      []string
	}{
		{"none", `{"a":"x","b":{"c":[1,"2"]}}`, nil},
		{"the root", m, []string{""}},
		{"top level", `{"a":` + m + `,"b":"x"}`, []string{"a"}},
		{"nested", `{"a":{"b":` + m + `}}`, []string{"a.b"}},
		{"in an array", `{"a":["x",` + m + `]}`, []string{"a.1"}},
		{"in a JSON-encoded string, reported at the string", `{"policy":` + string(embedded) + `}`, []string{"policy"}},
		{"in a string inside a string", `{"policy":` + string(twice) + `}`, []string{"policy"}},
		{"several, sorted", `{"z":` + m + `,"a":` + m + `}`, []string{"a", "z"}},
		{"a marker with another key is not a marker", `{"a":{"$redacted":{"sha256":"ab"},"x":1}}`, nil},
		{"a string that decodes to a scalar", `{"a":"3","b":"\"x\""}`, nil},
		{"undecodable", `{`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := RedactedPaths(json.RawMessage(c.raw))
			if strings.Join(got, ",") != strings.Join(c.want, ",") || len(got) != len(c.want) {
				t.Fatalf("RedactedPaths(%s) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}
