package cli

import (
	"encoding/json"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-357. A key of a map can have a dot in it, and every place that writes
// or reads the path of an attribute has to take it for one key.

type obj = map[string]any

// TestModify_DottedKey plans, approves and applies a change of one attribute
// from was to now. It has to be what the provider then holds, what the ledger
// says, and what a scan finds.
func TestModify_DottedKey(t *testing.T) {
	label := func(l string) obj { return obj{"label": l} }
	for name, c := range map[string]struct {
		attribute string
		was, now  any
	}{
		"no dot, changed":               {"tags", obj{"a": "1"}, obj{"a": "2"}},
		"no dot, added":                 {"tags", obj{"a": "1"}, obj{"a": "1", "b": "2"}},
		"no dot, removed":               {"tags", obj{"a": "1", "b": "2"}, obj{"a": "1"}},
		"strings, changed":              {"tags", obj{"a": "1", dotted: "1"}, obj{"a": "1", dotted: "2"}},
		"strings, added":                {"tags", obj{"a": "1"}, obj{"a": "1", dotted: "2"}},
		"strings, removed":              {"tags", obj{"a": "1", dotted: "1"}, obj{"a": "1"}},
		"objects, changed":              {"keyed", obj{"x.y": label("a")}, obj{"x.y": label("b")}},
		"objects, added":                {"keyed", obj{"k": label("a")}, obj{"k": label("a"), "x.y": label("b")}},
		"objects, removed":              {"keyed", obj{"k": label("a"), "x.y": label("b")}, obj{"k": label("a")}},
		"in a list element, changed":    {"hosts", []any{obj{"label": "h", "tags": obj{"x.y": "1"}, "users": nil}}, []any{obj{"label": "h", "tags": obj{"x.y": "2"}, "users": nil}}},
		"in a list element, added":      {"hosts", []any{obj{"label": "h", "tags": obj{"a": "1"}, "users": nil}}, []any{obj{"label": "h", "tags": obj{"a": "1", "x.y": "2"}, "users": nil}}},
		"in a list element, removed":    {"hosts", []any{obj{"label": "h", "tags": obj{"a": "1", "x.y": "2"}, "users": nil}}, []any{obj{"label": "h", "tags": obj{"a": "1"}, "users": nil}}},
		"x and x.y, the first":          {"tags", obj{"x": "1", "x.y": "1"}, obj{"x": "2", "x.y": "1"}},
		"x and x.y, the second":         {"tags", obj{"x": "1", "x.y": "1"}, obj{"x": "1", "x.y": "2"}},
		"x and x.y, removes the second": {"tags", obj{"x": "1", "x.y": "1"}, obj{"x": "1"}},
		"x and x.y, of objects":         {"keyed", obj{"x": label("a"), "x.y": label("a")}, obj{"x": label("a"), "x.y": label("b")}},
		"m.x.y.z in m.x":                {"groups", obj{"x": obj{"y.z": "1"}, "x.y": obj{"z": "1"}}, obj{"x": obj{"y.z": "2"}, "x.y": obj{"z": "1"}}},
		"m.x.y.z in m.x.y":              {"groups", obj{"x": obj{"y.z": "1"}, "x.y": obj{"z": "1"}}, obj{"x": obj{"y.z": "1"}, "x.y": obj{"z": "2"}}},
		"m.x.y.z in both":               {"groups", obj{"x": obj{"y.z": "1"}, "x.y": obj{"z": "1"}}, obj{"x": obj{"y.z": "2"}, "x.y": obj{"z": "3"}}},
		"a key that looks like a path":  {"tags", obj{`["a"]`: "1", `a["b.c"]`: "1", "": "1", `\.`: "1"}, obj{`["a"]`: "2", `a["b.c"]`: "3", "": "4", `\.`: "5"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", obj{c.attribute: c.was})))
			vaultApplied(t, h, change("change it", vault("modify", obj{c.attribute: c.now})))

			// The schema gives the parts that a config leaves out as null.
			want := asHeld(t, c.now)
			if got := asHeld(t, inAPI(t)[c.attribute]); got != want {
				t.Errorf("the provider has %s, want %s", got, want)
			}
			var out stateJSON
			callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": vaultAddr}, &out)
			var state obj
			if err := json.Unmarshal(out.State, &state); err != nil {
				t.Fatal(err)
			}
			if got := asHeld(t, state[c.attribute]); got != want {
				t.Errorf("the ledger has %s, want %s", got, want)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
		})
	}
}

// asHeld is v as JSON, without what is null in it.
func asHeld(t *testing.T, v any) string {
	t.Helper()
	var drop func(v any) any
	drop = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			out := obj{}
			for k, el := range t {
				if el != nil {
					out[k] = drop(el)
				}
			}
			return out
		case []any:
			out := make([]any, len(t))
			for i, el := range t {
				out[i] = drop(el)
			}
			return out
		}
		return v
	}
	raw, err := json.Marshal(drop(v))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const dotted = "app.kubernetes.io/name"

// TestReference_DottedKey: a $ref names such a key the way a modify does, and
// gets that value, also when the provider has it only once it is applied.
func TestReference_DottedKey(t *testing.T) {
	held := func(t *testing.T) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-reader.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m obj
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		note, _ := m["note"].(string)
		return note
	}
	reads := func(marker, path string) obj {
		to := obj{"to": vaultAddr + "." + path}
		return obj{"type": "fake_vault", "name": "reader", "op": "create", "config": obj{"name": "vault-reader", "note": obj{marker: to}}}
	}
	b := vault("create", obj{"tags": obj{"x": "of x", "x.y": "of x.y", dotted: "of k8s"}, "groups": obj{"x": obj{"y.z": "in x"}, "x.y": obj{"z": "in x.y"}}})
	for path, want := range map[string]string{
		`tags["x.y"]`: "of x.y", `tags.x`: "of x", `tags["x"]`: "of x", `tags["` + dotted + `"]`: "of k8s", `groups.x["y.z"]`: "in x", `groups["x.y"].z`: "in x.y",
	} {
		t.Run(path, func(t *testing.T) {
			h := vaultStack(t)
			// In one change, and then to what the ledger has.
			vaultApplied(t, h, change("both", b, reads("$ref", path)))
			if got := held(t); got != want {
				t.Errorf("in one change: %q, want %q", got, want)
			}
			h = vaultStack(t)
			vaultApplied(t, h, change("add b", b))
			vaultApplied(t, h, change("read it", reads("$ref", path)))
			if got := held(t); got != want {
				t.Errorf("to the ledger: %q, want %q", got, want)
			}
		})
	}

	h := vaultStack(t)
	vaultApplied(t, h, change("add b", b))
	for path, says := range map[string]string{
		"tags." + dotted: "A key with a dot in it has to be quoted: " + vaultAddr + `.tags["` + dotted + `"]`,
		`tags["x.y`:      "does not resolve",
		"tags..x":        "does not resolve",
	} {
		if msg := callToolError(t, h.session, "plan", planArgs("payments", change("read it", reads("$ref", path)))); !strings.Contains(msg, says) {
			t.Errorf("%s: %s", path, msg)
		}
	}
}

// TestCross_DottedKey is TestReference_DottedKey for another stack's ledger.
func TestCross_DottedKey(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"tags": obj{"x.y": "of x.y", "x": "of x"}})))
	root := t.TempDir()
	withSettings(t, root, "other")
	both := newChangeHarnessForRoots(t, root, h.root)
	plan := func(path string) string {
		return toolTextContent(t, callTool(t, both.session, "plan", planArgs("other", change("read it", obj{"type": "fake_vault", "name": "reader", "op": "create",
			"config": obj{"name": "vault-reader", "note": obj{"$cross": obj{"ledger_dir": h.root, "to": vaultAddr + "." + path}}}}))))
	}
	if got := plan(`tags["x.y"]`); !strings.Contains(got, `config.note = \"of x.y\"`) {
		t.Errorf("%s", got)
	}
	if got := plan("tags.x.y"); !strings.Contains(got, "has to be quoted") {
		t.Errorf("%s", got)
	}
}

// TestDrift_DottedKey: somebody else changes, adds and takes away such keys.
// Adopting it records what is there, and reverting it puts back what was.
func TestDrift_DottedKey(t *testing.T) {
	was := obj{"x": "1", "x.y": "1", dotted: "1"}
	now := obj{"x": "1", "x.y": "2", "p.q": "3"}
	for _, propose := range []string{"adopt", "revert"} {
		t.Run(propose, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", obj{"tags": was})))
			setInAPI(t, "tags", now)
			got := scanned(t, h)
			var paths []string
			for _, d := range got.Diff {
				paths = append(paths, d.Path)
			}
			if want := []string{`tags["` + dotted + `"]`, `tags["p.q"]`, `tags["x.y"]`}; !reflect.DeepEqual(paths, want) {
				t.Errorf("the diff has %q, want %q", paths, want)
			}
			p, out, err := proposed(t, h, "b", propose)
			if p == nil {
				t.Fatalf("%s %v", out, err)
			}
			id, want := accepted(t, h, p), now
			if propose == "revert" {
				ubx(t, "ship", id, "--yes", "--ledger", h.root)
				want = was
			}
			if got := asHeld(t, inAPI(t)["tags"]); got != asHeld(t, want) {
				t.Errorf("the provider has %s", got)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
		})
	}
}

// proposed has ubx scan propose to adopt or to revert, and gives the proposal.
func proposed(t *testing.T, h *changeHarness, name, propose string) (*core.Proposal, string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "p.json")
	out, err := runUbx(t, nil, "scan", "--type", "fake_vault", "--name", name, "--ledger", h.root, "--no-attribution", "--propose", propose, "--out", file)
	raw, rerr := os.ReadFile(file)
	if rerr != nil {
		return nil, out, err
	}
	var p core.Proposal
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return &p, out, nil
}

// TestReadBack_DottedKey: the provider makes the change and its answer is
// lost, or makes none. Reading it back tells the two apart.
func TestReadBack_DottedKey(t *testing.T) {
	for mode, want := range map[string]string{"apply-then-fail": "2", "fail": "1"} {
		t.Run(mode, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", obj{"tags": obj{"x": "1", "x.y": "1"}})))
			id := h.planApproved(t, change("change it", vault("modify", obj{"tags": obj{"x": "1", "x.y": "2"}})))
			t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
			if out := h.apply(t, id); (out.Outcome == outcomeApplied) != (want == "2") {
				t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			if got := asHeld(t, inAPI(t)["tags"]); got != `{"x":"1","x.y":"`+want+`"}` {
				t.Errorf("the provider has %s", got)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
		})
	}
}

// TestShown_DottedKey: the page and why show such a key as it was
// written, apart from two keys of the same letters. why takes the same path
// back, also as the page writes it.
func TestShown_DottedKey(t *testing.T) {
	h := vaultStack(t)
	groups := func(a, b string) obj {
		return obj{"groups": obj{"x": obj{"y.z": a}, "x.y": obj{"z": b}}, "tags": obj{"aws:owner": a}}
	}
	created := vaultApplied(t, h, change("add b", vault("create", groups("1", "1"))))
	for path, now := range map[string]obj{`groups.x["y.z"]`: {"groups": groups("2", "1")["groups"]}, `groups["x.y"].z`: {"groups": groups("1", "2")["groups"]}} {
		plan := h.plan(t, change("change one", vault("modify", now)))
		_, page := getPage(t, plan.ApprovalURL)
		page = html.UnescapeString(page)
		for what, text := range map[string]string{"the page": page, "render": plan.Render} {
			if !strings.Contains(text, "    "+path+"\n      before  \"1\"\n      after   \"2\"\n") || strings.Contains(text, "quoted_keys") {
				t.Errorf("%s does not show %s:\n%s", what, path, text)
			}
		}
	}
	id := vaultApplied(t, h, change("change one", vault("modify", groups("2", "1"))))
	if c := h.why(t, obj{"subject": id}).Records[0].Changes[0].Attributes; len(c) == 0 || c[0].Path != `groups.x["y.z"]` || string(c[0].Before) != `"1"` || string(c[0].After) != `"2"` {
		t.Errorf("why: %+v", c)
	}
	setBy := func(path string) string {
		var out whyServedJSON
		callToolJSON(t, h.session, "why", obj{"stack": "payments", "subject": vaultAddr, "attribute": path}, &out)
		if len(out.Attributes) != 1 {
			t.Fatalf("%s: %+v", path, out.Attributes)
		}
		return out.Records[*out.Attributes[0].SetBy].Proposal
	}
	for path, want := range map[string]string{`groups.x["y.z"]`: id, `groups["x.y"].z`: created, `groups["x.y"]["z"]`: created, `config.groups["x.y"].z`: created, `tags["aws:owner"]`: id} {
		if got := setBy(path); got != want {
			t.Errorf("%s was set by %s, want %s", path, got, want)
		}
	}
	msg := callToolError(t, h.session, "why", obj{"stack": "payments", "subject": vaultAddr, "attribute": "groups.x.y.z"})
	if !strings.Contains(msg, "has to be quoted") {
		t.Errorf("%s", msg)
	}
}
