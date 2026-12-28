package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestFlattenAttrs_DottedLeaves(t *testing.T) {
	raw := []byte(`{"env":"prod","nested":{"a":1,"b":[true,null]},"empty":{},"none":[]}`)
	got := map[string]string{}
	flattenRaw("tags", raw, got)
	want := map[string]string{
		"tags.env":         `"prod"`,
		"tags.nested.a":    "1",
		"tags.nested.b[0]": "true",
		"tags.nested.b[1]": "null",
		"tags.empty":       "{}",
		"tags.none":        "[]",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d leaves, want %d: %v", len(got), len(want), got)
	}
}

// The quoting is what tells a reader a string from a number, so it has
// to survive.
func TestFlattenAttrs_QuotingDistinguishesTypes(t *testing.T) {
	got := map[string]string{}
	flattenRaw("v", []byte(`{"s":"1","n":1}`), got)
	if got["v.s"] != `"1"` || got["v.n"] != "1" {
		t.Errorf(`got s=%q n=%q, want "1" and 1`, got["v.s"], got["v.n"])
	}
}

// The case ubiquex-knowledge/records/retired/cli-output-spec.md exists for: a string that itself
// contains JSON is a policy document, and it renders as a readable block
// rather than an escaped single line. Flattening treated it as an
// ordinary scalar and produced exactly the escaped form the spec
// forbids, which is why renderConfigAttr discriminates on the decoded
// type rather than flattening everything.
func TestRenderConfigAttr_EmbeddedJSONStringStaysABlock(t *testing.T) {
	var buf bytes.Buffer
	policy, _ := json.Marshal(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow"}]}`)
	renderConfigAttr(&buf, plainStyler(), "  ", "policy", policy)
	out := buf.String()
	if strings.Contains(out, `\"Version\"`) {
		t.Fatalf("an embedded JSON string rendered escaped, which the spec forbids:\n%s", out)
	}
	if !strings.Contains(out, `"Version": "2012-10-17"`) {
		t.Fatalf("expected the decoded policy formatted, got:\n%s", out)
	}
}

// A number is printed as it is in the plan: a reader who approves one with
// more digits than a float holds must not see another one.
func TestRenderConfigAttr_NumbersKeepTheirDigits(t *testing.T) {
	for name, raw := range map[string]string{
		"a number":         `9007199254740993`,
		"in an object":     `{"id":9007199254740993}`,
		"in a list":        `[9007199254740993]`,
		"in a JSON string": `"{\"id\":9007199254740993,\"more\":[123456789012345678901.5]}"`,
	} {
		var buf bytes.Buffer
		renderConfigAttr(&buf, plainStyler(), "  ", "attr", []byte(raw))
		if out := buf.String(); !strings.Contains(out, "9007199254740993") || strings.Contains(raw, "8901.5") && !strings.Contains(out, "123456789012345678901.5") {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestRenderConfigAttr_ObjectFlattens(t *testing.T) {
	var buf bytes.Buffer
	renderConfigAttr(&buf, plainStyler(), "  ", "tags", []byte(`{"env":"prod","team":"billing"}`))
	out := buf.String()
	if !strings.Contains(out, `tags.env: "prod"`) || !strings.Contains(out, `tags.team: "billing"`) {
		t.Fatalf("expected flattened leaves, got:\n%s", out)
	}
	if strings.Contains(out, "{") {
		t.Fatalf("expected no JSON block for a plain object, got:\n%s", out)
	}
}

// Structure is dim, hashes yellow, values red. A
// disabled styler emits none of it, which is what NO_COLOR and a non-TTY
// both resolve to.
func TestReadViewPalette_PlainStylerEmitsNoANSI(t *testing.T) {
	st := plainStyler()
	line := st.Hash("abc123") + st.Dim("just now")
	if strings.Contains(line, "\x1b[") {
		t.Fatalf("a disabled styler emitted ANSI: %q", line)
	}
	var buf bytes.Buffer
	writeAttrs(&buf, st, "  ", map[string]string{"a": "1"})
	if strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("a disabled styler emitted ANSI for attributes: %q", buf.String())
	}
}

func TestReadViewPalette_EnabledUsesTheRatifiedColors(t *testing.T) {
	st := &styler{enabled: true}
	if !strings.Contains(st.Hash("abc123"), ansiYellow) {
		t.Error("a hash should render yellow")
	}
	attr := st.Attr("tags.env", `"prod"`)
	if !strings.Contains(attr, ansiYellow) || !strings.Contains(attr, ansiRed) {
		t.Errorf("an attribute should render a yellow name and a red value, got %q", attr)
	}
}
