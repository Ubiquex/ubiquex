package provider

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

func answerBlock() Block {
	return Block{Attributes: []Attribute{
		{Name: "id", Type: json.RawMessage(`"string"`), Computed: true},
		{Name: "size", Type: json.RawMessage(`"number"`), Computed: true},
		{Name: "note", Type: json.RawMessage(`"string"`), Optional: true},
		{Name: "tags", Type: json.RawMessage(`["map","number"]`), Optional: true},
		{Name: "open", Type: json.RawMessage(`"dynamic"`), Optional: true},
	}}
}

// deepValue is an open value that goes n lists deep.
func deepValue(n int) any {
	ty, v := `"string"`, any("x")
	for range n {
		ty, v = `["list",`+ty+`]`, []any{v}
	}
	return []any{[]byte(ty), v}
}

// TestDecodeAnswer: what can be read is given back beside the reason, and the
// reason has nothing of a value in it (UBI-414).
func TestDecodeAnswer(t *testing.T) {
	const secret = "hunter2"
	unknown := msgpack.RawMessage{msgpcode.FixExt1, 0, 0}
	for name, c := range map[string]struct {
		answer map[string]any
		why    string
		unread []string
	}{
		"a number that is none":  {map[string]any{"size": math.NaN()}, `the attribute "size": the provider says NaN`, []string{"size"}},
		"a number too long":      {map[string]any{"size": strings.Repeat("4", 500)}, `the attribute "size": a number can have 160 digits`, []string{"size"}},
		"text for a number":      {map[string]any{"size": secret}, `the attribute "size": `, []string{"size"}},
		"in a map":               {map[string]any{"tags": map[string]any{secret: math.Inf(1)}}, `the attribute "tags": `, []string{"tags"}},
		"not known":              {map[string]any{"size": unknown, "tags": unknown}, `the attribute "size": `, []string{"size", "tags"}},
		"too deep":               {map[string]any{"open": deepValue(1100)}, `the attribute "open": it goes more than 1000 levels deep`, []string{"open"}},
		"an attribute it hasn't": {map[string]any{"extra": 1}, "the schema has no attribute", nil},
	} {
		t.Run(name, func(t *testing.T) {
			full := map[string]any{"id": "i-1", "size": 1.5, "note": nil, "tags": nil, "open": nil}
			for k, v := range c.answer {
				full[k] = v
			}
			wire, err := msgpack.Marshal(full)
			if err != nil {
				t.Fatal(err)
			}
			state, err := decodeAnswer(answerBlock(), wire, nil)
			var answer *AnswerError
			if !errors.As(err, &answer) || len(state) > 0 {
				t.Fatalf("%s, %v", state, err)
			}
			if !strings.HasPrefix(err.Error(), c.why) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "444") {
				t.Errorf("it says %q", err)
			}
			if string(answer.Read["id"]) != `"i-1"` || string(answer.Read["note"]) != "null" {
				t.Errorf("read: %s", answer.Read)
			}
			if want := 5 - len(c.unread); len(answer.Read) != want {
				t.Errorf("%d attributes are read, not %d: %s", len(answer.Read), want, answer.Read)
			}
			for _, k := range c.unread {
				if _, ok := answer.Read[k]; ok {
					t.Errorf("%s is among what is read", k)
				}
			}
		})
	}

	for _, broken := range [][]byte{{}, {msgpcode.Array16}, []byte("\x81\xa2id")} {
		if state, err := decodeAnswer(answerBlock(), broken, nil); err == nil && len(state) > 0 && string(state) != "null" {
			t.Errorf("%x: %s", broken, state)
		}
	}
	if state, err := decodeAnswer(answerBlock(), nil, []byte(`{"id":"i-1","size":1e999999999}`)); err == nil {
		t.Errorf("as JSON: %s", state)
	}
	wire, _ := msgpack.Marshal(map[string]any{"id": "i-1", "size": 1.5, "note": nil, "tags": nil, "open": deepValue(100)})
	if _, err := decodeAnswer(answerBlock(), wire, nil); err != nil {
		t.Errorf("a hundred levels: %v", err)
	}
}
