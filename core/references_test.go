package core

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// appliedForTest records p as accepted and applied, with what the provider
// answered for each resource.
func appliedForTest(t *testing.T, l *Ledger, delta Delta, results map[string]string) *Proposal {
	t.Helper()
	p := sampleProposal()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p.Kind, p.Parent, p.Delta, p.Resolution.Inputs = KindChange, head, delta, nil
	for _, m := range delta.Modifies {
		p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: "live_state", Resource: m.Target.String(), ObservedHash: "sha256:abc", Lookup: json.RawMessage(`{"id":"2"}`)})
	}
	p.BlastRadius = BlastRadius{Creates: int64(len(delta.Creates)), Modifies: int64(len(delta.Modifies)), Destroys: int64(len(delta.Destroys))}
	p = acceptForTest(t, l, p)
	applyForTest(t, l, p, results)
	return p
}

// applyForTest seals an apply of p that made results, by name.
func applyForTest(t *testing.T, l *Ledger, p *Proposal, results map[string]string) {
	t.Helper()
	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-12-26T00:00:00Z"
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range results {
			if !yield(name) {
				return
			}
		}
	}) {
		rec.Resources = append(rec.Resources, &ResourceApply{Address: Address{Stack: "payments", Type: "fake_widget", Name: name},
			Transitions: []Transition{{State: ResourceApplied, At: at}}, ProviderResult: json.RawMessage(results[name])})
	}
	if _, err := l.SealApply(rec, ApplySummary{Outcome: "applied", StartedAt: at, FinishedAt: at, ResourcesApplied: int64(len(results))}); err != nil {
		t.Fatal(err)
	}
}

func createForTest(name, config string, after ...string) json.RawMessage {
	node := map[string]any{"stack": "payments", "type": "fake_widget", "name": name, "config": json.RawMessage(config)}
	if len(after) > 0 {
		node["depends_on"] = after
	}
	raw, _ := json.Marshal(node)
	return raw
}

// TestReferencesAt: a reference is known for as long as the resource has the
// value it was sent as, and where the provider put that. A state never has a
// marker.
func TestReferencesAt(t *testing.T) {
	const a, c = `{"$computed":{"from":"payments.fake_widget.a.id"}}`, `{"$computed":{"from":"payments.fake_widget.c.id"}}`
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	l := Open(t.TempDir())
	check := func(when string, state string, needs []string, want map[string]string) {
		t.Helper()
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		refs, found, err := l.ReferencesAt(head, addr)
		if err != nil || !found {
			t.Fatalf("%s: %v, %v", when, found, err)
		}
		got := map[string]string{}
		for path, v := range refs.Computed {
			raw, _ := json.Marshal(v)
			got[path] = string(raw)
		}
		if !reflect.DeepEqual(got, want) || !slices.Equal(refs.Needs, needs) {
			t.Errorf("%s: %v, after %v", when, got, refs.Needs)
		}
		if is, _, err := l.FoldState(addr); err != nil || !sameJSON(is, json.RawMessage(state)) {
			t.Errorf("%s: %s, %v", when, is, err)
		}
	}
	created := appliedForTest(t, l, Delta{Creates: []json.RawMessage{
		createForTest("a", `{}`), createForTest("c", `{}`), createForTest("d", `{}`),
		createForTest("b", `{"note":`+a+`,"zone":`+c+`,"groups":[`+a+`,"x",`+c+`],"policy":"{\"to\":{\"$computed\":{\"from\":\"payments.fake_widget.a.id\"}}}"}`,
			"payments.fake_widget.a", "payments.fake_widget.c", "payments.fake_widget.d"),
	}}, map[string]string{"a": `{"id":"1"}`, "c": `{"id":"3"}`, "d": `{"id":"4"}`,
		// The provider sorts the list, writes the policy its own way and
		// has another zone.
		"b": `{"id":"2","note":"1","zone":"other","groups":["3","x","1"],"policy":"{ \"to\": \"1\" }"}`})
	policy := `"{\"to\":{\"$computed\":{\"from\":\"payments.fake_widget.a.id\"}}}"`
	// zone is c's id as the provider has it, so c is still needed.
	c1, d := "payments.fake_widget.c", []string{"payments.fake_widget.d"}
	check("created", `{"id":"2","note":"1","zone":"other","groups":["3","x","1"],"policy":"{ \"to\": \"1\" }"}`, []string{c1, d[0]},
		map[string]string{"note": a, "groups.0": c, "groups.2": a, "policy": policy})

	appliedForTest(t, l, Delta{Creates: []json.RawMessage{createForTest("e", `{}`)}, Modifies: []Modification{{Target: addr,
		Before: jsonMap("note", `"1"`, "zone", `"other"`), After: jsonMap("note", `"mine"`, "zone", `{"$computed":{"from":"payments.fake_widget.e.id"}}`), DependsOn: []string{"payments.fake_widget.e"}}}},
		map[string]string{"e": `{"id":"5"}`, "b": `{"id":"2"}`})
	check("changed", `{"id":"2","note":"mine","zone":"5","groups":["3","x","1"],"policy":"{ \"to\": \"1\" }"}`, d,
		map[string]string{"zone": `{"$computed":{"from":"payments.fake_widget.e.id"}}`, "groups.0": c, "groups.2": a, "policy": policy})

	refs, _, err := l.ReferencesAt(created.ID, addr)
	if err != nil || refs.Computed["note"] == nil || refs.CreatedBy != created.ID {
		t.Errorf("then: %+v, %v", refs, err)
	}
}
