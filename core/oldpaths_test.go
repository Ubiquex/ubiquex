package core

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// UBI-357. testdata/ledger_v2_dotted in cli has what an older ubx really
// wrote. These are the cases that its fake provider had no types for.

func TestSettle(t *testing.T) {
	const x, xy = `m.x["y.z"]`, `m["x.y"].z`
	both := `{"m":{"x":{"y.z":"1"},"x.y":{"z":"2"}}}`
	for name, c := range map[string]struct {
		kind          ProposalKind
		then          string
		before, after map[string]json.RawMessage
		means         []string
	}{
		"one has it":                    {KindChange, `{"m":{"x":{"y.z":"1"}}}`, jsonMap("m.x.y.z", `"1"`), jsonMap("m.x.y.z", `"3"`), []string{x}},
		"the other has it":              {KindChange, `{"m":{"x.y":{"z":"1"}}}`, jsonMap("m.x.y.z", `"1"`), nil, []string{xy}},
		"each dot is a step":            {KindChange, `{"m":{"x":{"y":{"z":"1"}}}}`, jsonMap("m.x.y.z", `"1"`), jsonMap("m.x.y.z", `"3"`), []string{"m.x.y.z"}},
		"all of it is one key":          {KindChange, `{"m":{"x.y.z":"1"}}`, jsonMap("m.x.y.z", `"1"`), jsonMap("m.x.y.z", `"3"`), []string{`m["x.y.z"]`}},
		"both, and the value says":      {KindChange, both, jsonMap("m.x.y.z", `"2"`), jsonMap("m.x.y.z", `"3"`), []string{xy}},
		"both, with one value":          {KindChange, strings.ReplaceAll(both, "2", "1"), jsonMap("m.x.y.z", `"1"`), jsonMap("m.x.y.z", `"3"`), []string{x, xy}},
		"both, one is a fingerprint":    {KindChange, `{"m":{"x":{"y.z":` + fp("aa") + `},"x.y":{"z":"2"}}}`, jsonMap("m.x.y.z", fp("bb")), nil, []string{x, xy}},
		"added, in either":              {KindChange, `{"m":{"x":{},"x.y":{}}}`, nil, jsonMap("m.x.y.z", `"3"`), []string{x, xy, `m["x.y.z"]`}},
		"added, where it isn't yet":     {KindChange, `{"m":{"x.y.z":"1","x.y":{}}}`, nil, jsonMap("m.x.y.z", `"3"`), []string{xy}},
		"added, to a map with neither":  {KindChange, `{"m":{"k":"1"}}`, nil, jsonMap("m.x.y.z", `"3"`), []string{`m["x.y.z"]`}},
		"an adopted drift":              {KindDriftAdopt, both, jsonMap("m.x.y.z", `"1"`), jsonMap("m.x.y.z", `"3"`), []string{x}},
		"a revert, by what it restores": {KindDriftRevert, both, jsonMap("m.x.y.z", `"9"`), jsonMap("m.x.y.z", `"2"`), []string{xy}},
		"a revert that takes away":      {KindDriftRevert, `{"m":{"x.y":{"z":"1"}}}`, jsonMap("m.x.y", `"9"`), nil, []string{"m.x.y", `m["x.y"]`}},
		"nothing fits":                  {KindChange, `{"m":{"k":"1"}}`, jsonMap("m.x.y", `"1"`), jsonMap("m.x.y", `"3"`), []string{"m.x.y", `m["x.y"]`}},
		"two parts have one reading":    {KindChange, `{"m":{"k":"1"}}`, jsonMap("m.x", `"1"`), nil, []string{"m.x"}},
	} {
		var then map[string]any
		if err := json.Unmarshal([]byte(c.then), &then); err != nil {
			t.Fatal(err)
		}
		p := &Proposal{SchemaVersion: 2, Kind: c.kind, ID: "p"}
		s, err := settle(p, &Modification{Before: c.before, After: c.after}, then)
		if err != nil {
			t.Fatal(err)
		}
		var means []string
		if len(s.twoReadings) == 1 {
			means = s.twoReadings[0].Meant
		} else {
			means = sortedPaths(s.Before, s.After)
		}
		if got, want := sorted(means), sorted(c.means); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if settled := len(sortedPaths(s.Before, s.After)) == 1; settled != (len(c.means) == 1) || settled == (len(s.unsettled()) > 0) {
			t.Errorf("%s: %+v", name, s)
		}
		// In a new proposal the same text has one reading.
		p.SchemaVersion = SchemaVersion
		s, err = settle(p, &Modification{Before: c.before, After: c.after}, then)
		if err != nil || len(s.twoReadings) > 0 || !reflect.DeepEqual(s.Before, c.before) || !reflect.DeepEqual(s.After, c.after) {
			t.Errorf("%s, in a new proposal: %+v, %v", name, s, err)
		}
	}
}

func sorted(paths []string) []string {
	m := map[string]json.RawMessage{}
	for _, p := range paths {
		m[p] = nil
	}
	return sortedPaths(m)
}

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

// TestUnsettled_IsNotUsed: the marker is found at any depth, and is drift
// even where a null would not be.
func TestUnsettled_IsNotUsed(t *testing.T) {
	marker := `{"$unsettled":{"path":"m.x.y","proposal":"p"}}`
	for raw, want := range map[string]bool{marker: true, `{"a":[{"b":` + marker + `}]}`: true, `"$unsettled"`: false, `{"a":1}`: false, ``: false} {
		if HoldsUnsettled(json.RawMessage(raw)) != want {
			t.Errorf("%s: %v", raw, !want)
		}
	}
	before, after, err := DiffAttributes(json.RawMessage(`{"m":{"x":`+marker+`}}`), json.RawMessage(`{"m":{"x":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	if before, _ = FilterNormalizationNoise(before, after, nil); len(before) != 1 {
		t.Errorf("filtered as noise: %s", before)
	}
}

// TestValidate_Paths: a new proposal is refused unless each path is written
// the one way it can be, and quoted_keys says whether one has a quoted key.
func TestValidate_Paths(t *testing.T) {
	for _, c := range []struct {
		version int64
		path    string
		quoted  bool
		says    string // "" if it is valid
	}{
		{SchemaVersion, "tags.a", false, ""},
		{SchemaVersion, "tags.aws:owner", false, ""},
		{SchemaVersion, `tags["x.y"]`, true, ""},
		{SchemaVersion, `tags["x.y"]`, false, "quoted_keys is false, and has to be true"},
		{SchemaVersion, "tags.a", true, "quoted_keys is true, and has to be false"},
		{SchemaVersion, `tags["a"]`, false, "has to be written tags.a"},
		{SchemaVersion, `tags["x.y`, false, "tags"},
		{SchemaVersion, "tags..a", false, "tags"},
		{2, "tags.x.y", false, ""},
		{2, `tags["x.y"]`, false, ""}, // an older ubx wrote any key as it is
		{2, `tags["x.y"]`, true, "quoted_keys is true, and has to be false"},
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
			err := validatePaths(&Proposal{SchemaVersion: c.version, Delta: Delta{Modifies: []Modification{mod}}})
			if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("schema_version %d, %s in %s, quoted_keys %v: %v", c.version, c.path, where, c.quoted, err)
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
// key is shown as a create shows it. A page of an older ubx, and one of its
// proposals, show what is recorded.
func TestRender_PathsAreToldApart(t *testing.T) {
	keys := []string{"x", "y", "x.y", `x"].y`, `x["y"]`, `["x"]`, "", ".", "0", "aws:owner", "x\u202ey", "x\ny", `x\ny`}
	page := func(version int64, renderer string, path string) string {
		t.Helper()
		p := sampleProposal()
		p.SchemaVersion = version
		p.Delta = Delta{Modifies: []Modification{{Target: Address{Stack: "payments", Type: "db", Name: "a"}, After: jsonMap(path, `1`)}}}
		if version >= 3 {
			p.QuotesKeys()
		}
		out, err := renderProposalAs(p, renderer)
		if err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(string(out), "~ modify payments.db.a\n")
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
			shown := page(SchemaVersion, RendererVersion, path)
			if other, ok := seen[shown]; ok && other != path {
				t.Errorf("%s and %s are both shown as %s", path, other, shown)
			}
			seen[shown] = path
		}
	}
	for path, want := range map[string]string{"tags.a": "tags.a", `tags["x.y"]`: `tags["x.y"]`, "tags.aws:owner": `tags["aws:owner"]`, `m["a.b"].c`: `m["a.b"].c`} {
		if got := page(SchemaVersion, RendererVersion, path); got != want {
			t.Errorf("%s is shown as %s, want %s", path, got, want)
		}
	}
	for _, renderer := range []string{rendererV1, rendererV5, rendererV6} {
		if got := page(2, renderer, "tags.x.y"); got != "tags.x.y" {
			t.Errorf("%s: %s", renderer, got)
		}
		if got := page(2, renderer, "tags.aws:owner"); got != `"tags.aws:owner"` {
			t.Errorf("%s: %s", renderer, got)
		}
	}
}
