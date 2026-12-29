package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// TestFold_Removed: a change that took an attribute away, and was applied,
// takes it out of the state. One that failed does not.
func TestFold_Removed(t *testing.T) {
	addr := Address{Stack: "payments", Type: "db", Name: "a"}
	for _, applied := range []bool{true, false} {
		l := Open(t.TempDir())
		adoptForTest(t, l, addr, json.RawMessage(`{"note":"x","tags":{"a":"1","b":"2"}}`))
		shipChangeModifyForTest(t, l, addr, jsonMap("tags.b", `"2"`, "note", `"x"`), nil, true, applied)
		want := `{"tags":{"a":"1"}}`
		if !applied {
			want = `{"note":"x","tags":{"a":"1","b":"2"}}`
		}
		if got, _, err := l.FoldState(addr); err != nil || !equalJSON(t, string(got), want) {
			t.Errorf("applied %v: %s, %v", applied, got, err)
		}
	}
}

// TestValidate_Paths: a new proposal is refused unless each path is written
// the one way it can be, and quoted_keys says whether one has a quoted key.
func TestValidate_Paths(t *testing.T) {
	for _, c := range []struct {
		path   string
		quoted bool
		says   string // "" if it is valid
	}{
		{"tags.a", false, ""},
		{"tags.aws:owner", false, ""},
		{`tags["x.y"]`, true, ""},
		{`tags["x.y"]`, false, "quoted_keys is false, and has to be true"},
		{"tags.a", true, "quoted_keys is true, and has to be false"},
		{`tags["a"]`, false, "has to be written tags.a"},
		{`tags["x.y`, false, "tags"},
		{"tags..a", false, "tags"},
	} {
		for _, where := range []string{"before", "after", "before_secrets", "unchanged_secrets"} {
			mod := Modification{Target: Address{Stack: "payments", Type: "db", Name: "a"}, QuotedKeys: c.quoted, After: jsonMap("size", `1`)}
			at := jsonMap(c.path, `{"$secret":{"name":"a"}}`)
			switch where {
			case "before":
				mod.Before = at
			case "after":
				mod.After = at
			case "before_secrets":
				mod.BeforeSecrets = at
			case "unchanged_secrets":
				mod.UnchangedSecrets = at
			}
			err := validatePaths(&Proposal{Delta: Delta{Modifies: []Modification{mod}}})
			if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s in %s, quoted_keys %v: %v", c.path, where, c.quoted, err)
			}
		}
	}
	p := sampleProposal()
	p.Delta = Delta{Modifies: []Modification{{Target: Address{Stack: "payments", Type: "db", Name: "a"}, After: jsonMap("tags..a", `1`)}}}
	p.BlastRadius = BlastRadius{Modifies: 1}
	p.Resolution.Inputs = []ResolutionInput{{Kind: "live_state", Resource: "payments.db.a", ObservedHash: "x", Lookup: json.RawMessage(`{}`)}}
	if err := Validate(p); !errors.Is(err, ErrInvalidProposal) || !strings.Contains(err.Error(), "tags..a") {
		t.Errorf("Validate: %v", err)
	}
}

// TestRender_PathsAreToldApart: no two paths look the same on the page, and a
// key is shown as a create shows it.
func TestRender_PathsAreToldApart(t *testing.T) {
	keys := []string{"x", "y", "x.y", `x"].y`, `x["y"]`, `["x"]`, "", ".", "0", "aws:owner", "x\u202ey", "x\ny", `x\ny`}
	page := func(path string) string {
		t.Helper()
		p := sampleProposal()
		p.Delta = Delta{Modifies: []Modification{{Target: Address{Stack: "payments", Type: "db", Name: "a"}, After: jsonMap(path, `1`)}}}
		p.QuotesKeys()
		_, after, _ := strings.Cut(string(mustRender(t, p)), "~ modify payments.db.a\n")
		shown, _, _ := strings.Cut(after, "\n      before")
		if strings.Contains(after, "quoted_keys") {
			t.Errorf("%s: the page has quoted_keys", path)
		}
		return strings.TrimSpace(shown)
	}
	seen := map[string]string{}
	for _, a := range keys {
		paths := []string{attrpath.Of("tags", a)}
		for _, b := range keys {
			paths = append(paths, attrpath.Of("tags", a, b))
		}
		for _, path := range paths {
			shown := page(path)
			if other, ok := seen[shown]; ok && other != path {
				t.Errorf("%s and %s are both shown as %s", path, other, shown)
			}
			seen[shown] = path
		}
	}
	for path, want := range map[string]string{"tags.a": "tags.a", `tags["x.y"]`: `tags["x.y"]`, "tags.aws:owner": `tags["aws:owner"]`, `m["a.b"].c`: `m["a.b"].c`} {
		if got := page(path); got != want {
			t.Errorf("%s is shown as %s, want %s", path, got, want)
		}
	}
}
