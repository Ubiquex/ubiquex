package core

import (
	"encoding/json"
	"testing"
)

// TestWithAnswer: what the ledger has after a modify is what the plan had, with
// what the provider answered where nobody had set anything.
func TestWithAnswer(t *testing.T) {
	decode := func(raw string) map[string]any {
		t.Helper()
		v, err := decodePlain(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		m, _ := v.(map[string]any)
		return m
	}
	const print = `{"$redacted":{"sha256":"aa"}}`
	for name, tc := range map[string]struct {
		was, given    string // before the change
		before, after map[string]string
		result        string
		want          string
	}{
		"what the provider made anew": {`{"a":1,"etag":"1","o":{"b":1,"rev":1}}`, `{"a":1}`, map[string]string{"a": `1`}, map[string]string{"a": `2`},
			`{"a":2,"etag":"2","o":{"b":1,"rev":2}}`, `{"a":2,"etag":"2","o":{"b":1,"rev":2}}`},
		"what a change set and the provider answers otherwise": {`{"a":1,"b":1}`, `{"a":1,"b":1}`, map[string]string{"a": `1`}, map[string]string{"a": `2`},
			`{"a":3,"b":4}`, `{"a":2,"b":1}`},
		"what is left open in a new object": {`{}`, `{}`, nil, map[string]string{"o": `{"a":1}`},
			`{"o":{"a":1,"made":"m","none":null}}`, `{"o":{"a":1,"made":"m"}}`},
		"what is left open in a new element": {`{"l":[]}`, `{}`, map[string]string{"l": `[]`}, map[string]string{"l": `[{"name":"x"}]`},
			`{"l":[{"name":"x","made":"m","none":null}]}`, `{"l":[{"made":"m","name":"x","none":null}]}`},
		"taken out, and the provider decides again": {`{"a":1}`, `{"a":1}`, map[string]string{"a": `1`}, nil, `{"a":5}`, `{"a":5}`},
		"taken out, and it stays":                   {`{"a":1}`, `{"a":1}`, map[string]string{"a": `1`}, nil, `{"a":1}`, `{}`},
		"taken out, and it is gone":                 {`{"a":1}`, `{"a":1}`, map[string]string{"a": `1`}, nil, `{"a":null}`, `{}`},
		"the provider's, taken out, and it stays":   {`{"a":1}`, `{}`, map[string]string{"a": `1`}, nil, `{"a":1}`, `{"a":1}`},
		"a secret taken out, and it comes back":     {`{"a":` + print + `}`, `{"a":"x"}`, map[string]string{"a": print}, nil, `{"a":{"$redacted":{"sha256":"bb"}}}`, `{}`},
		"the answer has another order":              {`{"l":["a"]}`, `{"l":["a"]}`, map[string]string{"l": `["a"]`}, map[string]string{"l": `["b","a"]`}, `{"l":["a","b"]}`, `{"l":["a","b"]}`},
		"the answer has another element":            {`{"l":["a"]}`, `{"l":["a"]}`, map[string]string{"l": `["a"]`}, map[string]string{"l": `["b","a"]`}, `{"l":["a","b","c"]}`, `{"l":["b","a"]}`},
	} {
		mod := &Modification{Before: map[string]json.RawMessage{}, After: map[string]json.RawMessage{}}
		for p, raw := range tc.before {
			mod.Before[p] = json.RawMessage(raw)
		}
		for p, raw := range tc.after {
			mod.After[p] = json.RawMessage(raw)
		}
		was, state, given := decode(tc.was), decode(tc.was), decode(tc.given)
		if err := mod.foldInto(state); err != nil {
			t.Fatal(err)
		}
		if err := mod.giveInto(given, was); err != nil {
			t.Fatal(err)
		}
		got, _ := withAnswer(state, decode(tc.result), given, true)
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != tc.want {
			t.Errorf("%s: %s, want %s", name, raw, tc.want)
		}
	}
}
