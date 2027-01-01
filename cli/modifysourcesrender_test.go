package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestRenderModifies_ShowsProvenance: a create says where it came from, and so
// does a modify (UBI-281).
func TestRenderModifies_ShowsProvenance(t *testing.T) {
	var buf bytes.Buffer
	renderModifies(&buf, &styler{}, []core.Modification{{
		Target: core.Address{Stack: "payments", Type: "aws_vpc", Name: "main"},
		Before: map[string]json.RawMessage{"cidr_block": json.RawMessage(`"10.0.0.0/16"`)},
		After:  map[string]json.RawMessage{"cidr_block": json.RawMessage(`"10.1.0.0/16"`)},
		Sources: []core.IntentSource{{
			Kind: "issue", Ref: "PAY-1", ContentHash: "sha256:1b84872b",
		}},
	}}, "  ")

	out := buf.String()
	for _, want := range []string{
		"aws_vpc.main change", // the change itself
		"issue PAY-1 (content_hash=sha256:1b84872b)",
		"10.1.0.0/16", // and the attribute that moved
	} {
		if !strings.Contains(out, want) {
			t.Errorf("a modify does not show %q:\n%s", want, out)
		}
	}
}

// TestRenderModifies_SilentWithoutSources: a hand-written modify has no
// provenance and must not gain a line saying so, or every ordinary change
// grows an empty section.
func TestRenderModifies_SilentWithoutSources(t *testing.T) {
	var buf bytes.Buffer
	renderModifies(&buf, &styler{}, []core.Modification{{
		Target: core.Address{Stack: "payments", Type: "aws_vpc", Name: "main"},
		After:  map[string]json.RawMessage{"cidr_block": json.RawMessage(`"10.1.0.0/16"`)},
	}}, "  ")
	out := buf.String()
	if strings.Contains(out, "source") {
		t.Errorf("a hand-written modify gained a provenance line:\n%s", out)
	}
	if !strings.Contains(out, "aws_vpc.main change") {
		t.Errorf("the change itself no longer renders:\n%s", out)
	}
}

// TestRenderCreatesAndModifies_AgreeOnProvenance pins the asymmetry that
// caused this, rather than only its symptom.
//
// The two renderers sit next to each other and only one looped over
// sources. Nothing in the code showed that, and nothing failed. A reader
// comparing them was the only detector, which is why the same source
// could explain a create and say nothing about the modify right under it.
func TestRenderCreatesAndModifies_AgreeOnProvenance(t *testing.T) {
	src := core.IntentSource{Kind: "issue", Ref: "PAY-1", ContentHash: "sha256:abc123"}

	node, err := json.Marshal(map[string]interface{}{
		"stack": "payments", "type": "aws_vpc", "name": "main",
		"config":  map[string]interface{}{"cidr_block": "10.0.0.0/16"},
		"sources": []core.IntentSource{src},
	})
	if err != nil {
		t.Fatal(err)
	}

	var creates, modifies bytes.Buffer
	renderCreates(&creates, &styler{}, []json.RawMessage{node}, "  ")
	renderModifies(&modifies, &styler{}, []core.Modification{{
		Target:  core.Address{Stack: "payments", Type: "aws_vpc", Name: "main"},
		After:   map[string]json.RawMessage{"cidr_block": json.RawMessage(`"10.1.0.0/16"`)},
		Sources: []core.IntentSource{src},
	}}, "  ")

	for _, want := range []string{"issue PAY-1", "sha256:abc123"} {
		if !strings.Contains(creates.String(), want) {
			t.Errorf("creates no longer show %q:\n%s", want, creates.String())
		}
		if !strings.Contains(modifies.String(), want) {
			t.Errorf("modifies do not show %q, so the two renderers disagree again:\n%s", want, modifies.String())
		}
	}
}

// TestRenderModifies_InAList (UBI-426): the terminal says what changes in a list, as
// the approval page does, and not for anything else.
func TestRenderModifies_InAList(t *testing.T) {
	render := func(path, before, after string) string {
		var buf bytes.Buffer
		renderModifies(&buf, &styler{}, []core.Modification{{
			Target: core.Address{Stack: "payments", Type: "fake_deployment", Name: "web"},
			Before: map[string]json.RawMessage{path: json.RawMessage(before)},
			After:  map[string]json.RawMessage{path: json.RawMessage(after)},
		}}, "")
		return buf.String()
	}
	const was = `[{"name":"web","image":"web:1","cpu":1},{"name":"log","image":"log:1"}]`
	for _, c := range []struct{ name, after, want string }{
		{"one attribute", `[{"name":"web","image":"web:2","cpu":1},{"name":"log","image":"log:1"}]`,
			"    what changes in spec.containers:\n      spec.containers.0.image: \"web:1\" -> \"web:2\"\n    spec.containers: ["},
		{"a new one", `[{"name":"web","image":"web:1","cpu":1},{"name":"log","image":"log:1"},{"name":"db"}]`,
			"    what changes in spec.containers:\n      spec.containers.2 is new: the whole element with name \"db\"\n    spec.containers: ["},
		{"one less", `[{"name":"web","image":"web:1","cpu":1}]`, "change\n    taken out of spec.containers:\n      "},
	} {
		if got := render("spec.containers", was, c.after); !strings.Contains(got, c.want) {
			t.Errorf("%s:\n%s", c.name, got)
		}
	}
	for path, v := range map[string][2]string{"cidrs": {`["a"]`, `["b"]`}, "image": {`"a"`, `"b"`}, "tags": {`{"a":"b"}`, `{"a":"c"}`}} {
		if got := render(path, v[0], v[1]); strings.Count(got, "\n") != 2 {
			t.Errorf("%s:\n%s", path, got)
		}
	}
}
