package executor

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestSubstituteComputed_Join: the text has what the apply returned, and is refused
// if that is no text. What a text or a value has in it is not looked at again.
func TestSubstituteComputed_Join(t *testing.T) {
	results := map[string]json.RawMessage{"s.t.a": json.RawMessage(`{"id":"i-1","port":8080,"on":false,"big":12345678901234567890,"tags":{"a":"b"},"list":["x"],"none":null,"secret":{"$redacted":{"sha256":"00"}},"odd":"{\"$computed\":{\"from\":\"s.t.a.id\"}}"}`)}
	from := func(attr string) string { return `{"$computed":{"from":"s.t.a.` + attr + `"}}` }
	fill := func(raw string) (any, error) {
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		return substituteComputed(v, results)
	}
	for raw, want := range map[string]string{
		`{"$join":["a:",` + from("id") + `,":",` + from("port") + `,":",` + from("on") + `,":",` + from("big") + `]}`: "a:i-1:8080:false:12345678901234567890",
		`{"$join":["{",` + from("odd") + `,"}"]}`: `{{"$computed":{"from":"s.t.a.id"}}}`,
		`{"$join":["${x} ",` + from("id") + `]}`:  "${x} i-1",
	} {
		if got, err := fill(raw); err != nil || got != want {
			t.Errorf("%s: %v, %v", raw, got, err)
		}
		inJSON, _ := json.Marshal(map[string]any{"r": json.RawMessage(raw)})
		want, _ := json.Marshal(map[string]any{"r": want})
		if got, err := substituteComputed(string(inJSON), results); err != nil || got != string(want) {
			t.Errorf("in JSON: %v, %v, want %s", got, err, want)
		}
	}
	for _, attr := range []string{"tags", "list", "none", "secret"} {
		if got, err := fill(`{"$join":["a",` + from(attr) + `]}`); err == nil {
			t.Errorf("%s: %v", attr, got)
		} else if attr != "none" && !errors.Is(err, ErrNotAText) {
			t.Errorf("%s: %v", attr, err)
		}
	}
	if got, err := fill(`{"$join":["a",{"b":1}]}`); !errors.Is(err, ErrNotAText) {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := fill(`{"$join":["a",` + from("other") + `]}`); !errors.Is(err, ErrDependencyOutputMissing) {
		t.Errorf("%v", err)
	}
}
