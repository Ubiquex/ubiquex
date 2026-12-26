package core

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func widget(name string) Address { return Address{Stack: "payments", Type: "fake_widget", Name: name} }

// referring is a plan on l's head that creates b with config, and says that
// each path of refs came from there.
func referring(t *testing.T, l *Ledger, config string, refs map[string]string) *Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := sampleProposal()
	p.Kind, p.Parent, p.Resolution.Inputs = KindChange, head, nil
	p.Delta = Delta{Creates: []json.RawMessage{createForTest("b", config)}}
	p.BlastRadius = BlastRadius{Creates: 1}
	for _, path := range slices.Sorted(maps.Keys(refs)) {
		p.Resolution.Inputs = append(p.Resolution.Inputs, Reference{Resource: widget("b"), Path: path, From: refs[path]}.input())
	}
	return p
}

// TestVerifyPlan_References: a reference is believed only if the value is what
// the other resource had when the change was planned.
func TestVerifyPlan_References(t *testing.T) {
	l := Open(t.TempDir())
	appliedForTest(t, l, Delta{Creates: []json.RawMessage{createForTest("a", `{"note":"n"}`), createForTest("c", `{}`)}},
		map[string]string{"a": `{"id":"id-a","note":"n","tags":{"x.y":"dotted"},"empty":null}`, "c": `{"id":"id-c"}`})
	const a = "payments.fake_widget.a"
	const config = `{"note":"id-a","list":["x","id-a"],"policy":"{\"to\":\"id-a\"}","tag":"dotted","empty":null}`
	good := map[string]string{"note": a + ".id", "list.1": a + ".id", "policy.to": a + ".id", "tag": a + `.tags["x.y"]`}
	if err := l.VerifyPlan(referring(t, l, config, good), nil); err != nil {
		t.Fatalf("the plan itself: %v", err)
	}

	for name, edit := range map[string]func(p *Proposal){
		"another value": func(p *Proposal) {
			p.Delta.Creates[0] = createForTest("b", strings.Replace(config, `"note":"id-a"`, `"note":"id-c"`, 1))
		},
		"another value in a string": func(p *Proposal) {
			p.Delta.Creates[0] = createForTest("b", strings.Replace(config, `\"to\":\"id-a\"`, `\"to\":\"id-c\"`, 1))
		},
		"another source":          func(p *Proposal) { p.Resolution.Inputs[1].Status = "payments.fake_widget.c.id" },
		"another attribute of it": func(p *Proposal) { p.Resolution.Inputs[1].Status = a + ".note" },
		"another place":           func(p *Proposal) { p.Resolution.Inputs[1].From = "list.0" },
		"a place that is not set": func(p *Proposal) { p.Resolution.Inputs[1].From = "zone" },
		"nothing on either side":  func(p *Proposal) { p.Resolution.Inputs[1].From, p.Resolution.Inputs[1].Status = "empty", a+".empty" },
		"a resource not there":    func(p *Proposal) { p.Resolution.Inputs[1].Status = "payments.fake_widget.d.id" },
		"another stack":           func(p *Proposal) { p.Resolution.Inputs[1].Status = "other.fake_widget.a.id" },
		"itself":                  func(p *Proposal) { p.Resolution.Inputs[1].Status = "payments.fake_widget.b.note" },
		"no attribute":            func(p *Proposal) { p.Resolution.Inputs[1].Status = a },
		"on what it does not set": func(p *Proposal) { p.Resolution.Inputs[1].Resource = "payments.fake_widget.c" },
		"twice for one place":     func(p *Proposal) { p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[1]) },
	} {
		p := referring(t, l, config, good)
		edit(p)
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "about what its resources refer to") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestAddReferences_OnlyWhatIsSet: what the change does not set has no
// reference, and the plan checks out.
func TestAddReferences_OnlyWhatIsSet(t *testing.T) {
	l := Open(t.TempDir())
	appliedForTest(t, l, Delta{Creates: []json.RawMessage{createForTest("a", `{}`)}}, map[string]string{"a": `{"id":"id-a"}`})
	p := referring(t, l, `{"note":"id-a","zone":{"$computed":{"from":"payments.fake_widget.a.id"}}}`, nil)
	var refs []Reference
	for _, path := range []string{"note", "note", "zone", "id"} {
		refs = append(refs, Reference{Resource: widget("b"), Path: path, From: "payments.fake_widget.a.id"})
	}
	if err := l.AddReferences(p, refs); err != nil {
		t.Fatal(err)
	}
	if in := p.Resolution.Inputs; len(in) != 1 || in[0].From != "note" {
		t.Errorf("%+v", in)
	}
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Error(err)
	}
}

// TestDependentsOf_AsTheResourceChanges: which attributes still refer after
// each change to the resource.
func TestDependentsOf_AsTheResourceChanges(t *testing.T) {
	l := Open(t.TempDir())
	appliedForTest(t, l, Delta{Creates: []json.RawMessage{createForTest("a", `{}`)}}, map[string]string{"a": `{"id":"id-a"}`})
	const a = "payments.fake_widget.a"
	p := referring(t, l, `{"note":"id-a","list":["x","id-a"],"obj":{"k":{"l":"id-a"}},"policy":"{\"to\":[\"id-a\"],\"n\":1}","lost":"id-a"}`,
		map[string]string{"note": a + ".id", "list.1": a + ".id", "obj.k.l": a + ".id", "policy.to.0": a + ".id", "lost": a + ".id"})
	// The provider turns the list round and does not return lost.
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Fatal(err)
	}
	applyForTest(t, l, acceptForTest(t, l, p), map[string]string{"b": `{"id":"id-b","note":"id-a","list":["id-a","x"],"obj":{"k":{"l":"id-a"}},"policy":"{\"to\":[\"id-a\"],\"n\":1}"}`})

	check := func(when string, want ...string) {
		t.Helper()
		all, err := l.DependentsOf([]Address{widget("a")}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range all[a] {
			got = append(got, d.Paths...)
			if len(d.Paths) == 0 {
				got = append(got, "depends_on")
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	modify := func(before, after string) {
		t.Helper()
		m := Modification{Target: widget("b")}
		for side, raw := range map[*map[string]json.RawMessage]string{&m.Before: before, &m.After: after} {
			if err := json.Unmarshal([]byte(raw), side); err != nil {
				t.Fatal(err)
			}
		}
		appliedForTest(t, l, Delta{Modifies: []Modification{m}}, map[string]string{"b": `{"id":"id-b"}`})
	}
	check("created", "list.0", "lost", "note", "obj.k.l", "policy")
	modify(`{"list":["id-a","x"]}`, `{"list":["y","z","id-a"]}`)
	check("moved in the list", "list.2", "lost", "note", "obj.k.l", "policy")
	modify(`{"policy":"{\"to\":[\"id-a\"],\"n\":1}"}`, `{"policy":"{\"n\":2,\"to\":[\"id-a\"]}"}`)
	check("another part of the string", "list.2", "lost", "note", "obj.k.l", "policy")
	modify(`{"policy":"{\"n\":2,\"to\":[\"id-a\"]}"}`, `{"policy":"{\"n\":2,\"to\":[\"own\"]}"}`)
	check("that part of it", "list.2", "lost", "note", "obj.k.l")
	modify(`{"obj.k":{"l":"id-a"}}`, `{}`)
	check("something above it taken away", "list.2", "lost", "note")
	modify(`{"list":["y","z","id-a"]}`, `{"list":["y","z"]}`)
	check("the element taken away", "lost", "note")
	modify(`{}`, `{"lost":"own"}`)
	check("one that the provider does not return", "note")
	modify(`{"note":"id-a"}`, `{"note":"own"}`)
	check("the last one")
}

// TestVerifyPlan_Dependencies: a depends_on is believed only if it is on
// another resource of the stack that was there when the change was planned,
// and that the change leaves there (UBI-362).
func TestVerifyPlan_Dependencies(t *testing.T) {
	l := Open(t.TempDir())
	adoptForTest(t, l, widget("a"), json.RawMessage(`{"id":"id-a"}`))
	adoptForTest(t, l, widget("c"), json.RawMessage(`{"id":"id-c"}`))
	plan := func() *Proposal {
		p := referring(t, l, `{"note":"n"}`, nil)
		if err := l.AddDependencies(p, []Dependency{{widget("b"), widget("a")}, {widget("b"), widget("a")}}); err != nil {
			t.Fatal(err)
		}
		if len(p.Resolution.Inputs) != 1 {
			t.Fatalf("%+v", p.Resolution.Inputs)
		}
		return p
	}
	if err := l.VerifyPlan(plan(), nil); err != nil {
		t.Fatalf("the plan itself: %v", err)
	}
	for says, edit := range map[string]func(p *Proposal, in *ResolutionInput){
		"which was not there when the change was planned": func(_ *Proposal, in *ResolutionInput) { in.From = "payments.fake_widget.d" },
		"which the change destroys": func(p *Proposal, _ *ResolutionInput) {
			state, _, err := l.FoldState(widget("a"))
			if err != nil {
				t.Fatal(err)
			}
			p.Delta.Destroys = []DestroyEntry{{Address: widget("a"), State: state}}
			lookup, _, err := l.LastLookup(widget("a"))
			if err != nil {
				t.Fatal(err)
			}
			hash, err := ObservedHash(state)
			if err != nil {
				t.Fatal(err)
			}
			p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: "destroy_target", Resource: "payments.fake_widget.a", ObservedHash: hash, Lookup: lookup})
		},
		"is not another resource of the stack":                                     func(_ *Proposal, in *ResolutionInput) { in.From = "other.fake_widget.a" },
		"b: what it depends on is not another resource":                            func(_ *Proposal, in *ResolutionInput) { in.From = "payments.fake_widget.b" },
		"b: what it depends on is not another resource of the stack. Either":       func(_ *Proposal, in *ResolutionInput) { in.From = "a" },
		"c: it says what it depends on, and the change does nothing to it. Either": func(_ *Proposal, in *ResolutionInput) { in.Resource = "payments.fake_widget.c" },
		"it names payments.fake_widget.a twice": func(p *Proposal, in *ResolutionInput) {
			p.Resolution.Inputs = append(p.Resolution.Inputs, *in)
		},
	} {
		p := plan()
		edit(p, &p.Resolution.Inputs[0])
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", says, err)
		}
	}
}
