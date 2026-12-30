package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestApply_ElementsWithDifferentOpenValues: two elements with different values
// in an open attribute, and one without, are created, read, changed and read
// again, and what comes back is what was sent (UBI-410).
func TestApply_ElementsWithDifferentOpenValues(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FAKEPROVIDER_MODE", "open-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	withSettings(t, root, "payments")
	h := newChangeHarnessFor(t, root, "payments.fake_open.b")

	parts := []any{obj{"name": "a", "open": "text"}, obj{"name": "b", "open": obj{"in": []any{15, "two"}}}, obj{"name": "c", "open": nil}}
	config := func(parts []any) obj {
		return obj{"name": "b", "in_list": parts, "in_set": parts, "in_block": parts, "in_map": obj{"one": parts[0], "two": parts[len(parts)-1]}}
	}
	inState := func(want obj) {
		t.Helper()
		var state stateJSON
		callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": "payments.fake_open.b"}, &state)
		var got, sent map[string]any
		if err := json.Unmarshal(state.State, &got); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Fatal(err)
		}
		if got, sent := withoutNulls(got), withoutNulls(sent); !reflect.DeepEqual(got, sent) {
			t.Errorf("the state has\n%v and\n%v was sent", got, sent)
		}
		if res := h.scan(t, nil); res.IsError || !strings.Contains(toolTextContent(t, res), `"status":"clean"`) {
			t.Errorf("a scan right after says %s", toolTextContent(t, res))
		}
	}
	open := func(op string, config obj) obj {
		return obj{"type": "fake_open", "name": "b", "op": op, "config": config}
	}
	h.applied(t, open("create", config(parts)))
	inState(config(parts))
	h.applied(t, open("modify", config(parts[1:])))
	inState(config(parts[1:]))

	// What no provider takes is refused before it is asked to change anything.
	refused := config(parts[1:])
	refused["any"] = obj{"x": 1, "y": "two"}
	out := h.apply(t, h.planFor(t, open("modify", refused)))
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Outcome == outcomeApplied {
		t.Error("applied")
	}
	for _, want := range []string{`attribute \"any\"`, "y: ", "all of them have to be of the same one"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the answer doesn't have %s: %s", want, raw)
		}
	}
	inState(config(parts[1:]))
}

func withoutNulls(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			if e != nil {
				out[k] = withoutNulls(e)
			}
		}
		return out
	case []any:
		out := []any{}
		for _, e := range v {
			out = append(out, withoutNulls(e))
		}
		return out
	default:
		return v
	}
}
