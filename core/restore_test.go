package core

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// restoreOf is the draft of a restore to target that gives a its old name
// back.
func restoreOf(t *testing.T, l *Ledger, target *Proposal) *Proposal {
	t.Helper()
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	state, _, err := l.FoldState(a)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := ObservedHash(state)
	if err != nil {
		t.Fatal(err)
	}
	about, err := l.RestoreTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	p := inputForTest(t, l, KindChange, "2026-12-26T00:00:00Z",
		Delta{Modifies: []Modification{{Target: a, Before: jsonMap("name", `"new"`), After: jsonMap("name", `"old"`)}}},
		ResolutionInput{Kind: "live_state", Resource: a.String(), ObservedHash: hash, Lookup: json.RawMessage(`{"id":"` + a.String() + `"}`)}, about)
	p.Intent.Sources = []IntentSource{{Kind: IntentSourceRestore, Ref: target.ID}}
	return p
}

// TestVerifyPlan_RestoreTarget: what the page says about the restored
// proposal is checked against the ledger, like the rest of a plan.
func TestVerifyPlan_RestoreTarget(t *testing.T) {
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	ledger := func(t *testing.T) (*Ledger, *Proposal) {
		l := Open(t.TempDir())
		target := adoptForTest(t, l, a, json.RawMessage(`{"name":"old"}`))
		shipChangeModifyForTest(t, l, a, jsonMap("name", `"old"`), jsonMap("name", `"new"`), true, true)
		return l, target
	}
	for name, c := range map[string]struct {
		edit func(p *Proposal)
		says string
	}{
		"as planned":     {func(*Proposal) {}, ""},
		"another time":   {func(p *Proposal) { p.Resolution.Inputs[1].Status = "applied 2020-01-01T00:00:00Z" }, "what became of that one has changed"},
		"another effect": {func(p *Proposal) { p.Resolution.Inputs[1].Status = effectNone }, "what became of that one has changed"},
		"another source": {func(p *Proposal) { p.Intent.Sources[0].Ref = strings.Repeat("ab", 32) }, "its intent names"},
		"no source":      {func(p *Proposal) { p.Intent.Sources = nil }, "its intent names"},
		"one that is not there": {func(p *Proposal) {
			p.Intent.Sources[0].Ref, p.Resolution.Inputs[1].From = strings.Repeat("ab", 32), strings.Repeat("ab", 32)
		}, "did not have when this was planned"},
		"two": {func(p *Proposal) { p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[1]) }, "names two proposals"},
	} {
		t.Run(name, func(t *testing.T) {
			l, target := ledger(t)
			p := restoreOf(t, l, target)
			c.edit(p)
			err := l.VerifyPlan(p, nil)
			if c.says == "" && err != nil || c.says != "" && (!errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), c.says)) {
				t.Errorf("got %v, want %q", err, c.says)
			}
		})
	}
	t.Run("another stack's", func(t *testing.T) {
		l, _ := ledger(t)
		other := adoptForTest(t, l, Address{Stack: "billing", Type: "fake_widget", Name: "a"}, json.RawMessage(`{"name":"x"}`))
		if err := l.VerifyPlan(restoreOf(t, l, other), nil); !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("got %v", err)
		}
	})
}

// TestVerifyPlan_RestoreTargetAppliedSince: a draft that says its target
// never took effect is refused once it has. An accepted one stands, because
// what was approved can't change any more.
func TestVerifyPlan_RestoreTargetAppliedSince(t *testing.T) {
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	b := Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	apply := func(l *Ledger, target *Proposal) {
		t.Helper()
		rec, err := l.BeginApply(target.ID)
		if err != nil {
			t.Fatal(err)
		}
		const at = "2026-12-26T01:00:00Z"
		rec.Resources = []*ResourceApply{{Address: b, ProviderResult: json.RawMessage(`{"name":"b2"}`),
			Transitions: []Transition{{State: ResourcePending, At: at}, {State: ResourceInFlight, At: at}, {State: ResourceApplied, At: at}}}}
		if _, err := l.SealApply(rec, ApplySummary{Outcome: "applied", StartedAt: at, FinishedAt: at, ResourcesApplied: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for name, accept := range map[string]bool{"a draft": false, "an accepted one": true} {
		l := Open(t.TempDir())
		adoptForTest(t, l, a, json.RawMessage(`{"name":"new"}`))
		adoptForTest(t, l, b, json.RawMessage(`{"name":"b1"}`))
		target := shipChangeModifyForTest(t, l, b, jsonMap("name", `"b1"`), jsonMap("name", `"b2"`), false, false)
		p := restoreOf(t, l, target)
		if got := p.Resolution.Inputs[1].Status; got != effectNone {
			t.Fatalf("%s: %q", name, got)
		}
		if accept {
			p = acceptForTest(t, l, p)
		}
		apply(l, target)
		if err := l.VerifyPlan(p, nil); accept && err != nil || !accept && !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestRestoreTarget_WhatBecameOfIt: the words that the page is made from.
func TestRestoreTarget_WhatBecameOfIt(t *testing.T) {
	const at = "2026-12-26T01:00:00Z"
	ends := func(states ...ResourceState) []Transition {
		var out []Transition
		for _, s := range states {
			out = append(out, Transition{State: s, At: at})
		}
		return out
	}
	applied := ends(ResourcePending, ResourceInFlight, ResourceApplied)
	failed := ends(ResourcePending, ResourceInFlight, ResourceFailed)
	unknown := ends(ResourcePending, ResourceInFlight, ResourceUnknownPostTimeout)
	for name, c := range map[string]struct {
		c, d []Transition // nil if no record has it
		want string
		says string
	}{
		"all":                       {applied, applied, "applied " + at, "That proposal took effect at " + at + "."},
		"one failed":                {applied, failed, "partially_applied " + at, "Only a part of that proposal took effect, the last of it at " + at + "."},
		"one not started":           {applied, nil, "partially_applied " + at, "Only a part of that proposal took effect"},
		"both failed":               {failed, failed, "not_applied", "That proposal never took effect."},
		"nobody ran it":             {nil, nil, "not_applied", "That proposal never took effect."},
		"nobody knows":              {unknown, failed, "unknown", "Nobody knows whether that proposal took effect."},
		"one applied, one unknown":  {applied, unknown, "partially_applied " + at, "Only a part"},
		"a restore from the future": {nil, nil, "", ""},
	} {
		if c.want == "" {
			if got := restoredEffect("undone yesterday"); !strings.Contains(got, `"undone yesterday"`) {
				t.Errorf("%s: %s", name, got)
			}
			continue
		}
		l := Open(t.TempDir())
		p := inputForTest(t, l, KindChange, "2026-12-26T00:00:00Z", widgetDelta([]string{"c", "d"}, nil, nil))
		p.BlastRadius.Creates = 2
		p = acceptForTest(t, l, p)
		if c.c != nil || c.d != nil {
			rec, err := l.BeginApply(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			for name, tr := range map[string][]Transition{"c": c.c, "d": c.d} {
				if tr != nil {
					rec.Resources = append(rec.Resources, &ResourceApply{Address: Address{Stack: "payments", Type: "fake_widget", Name: name}, Transitions: tr, ProviderResult: json.RawMessage(`{}`)})
				}
			}
			if err := l.SaveApplyProgress(rec); err != nil {
				t.Fatal(err)
			}
		}
		in, err := l.RestoreTarget(p)
		if err != nil {
			t.Fatal(err)
		}
		if in.Status != c.want || in.From != p.ID || !strings.Contains(restoredEffect(in.Status), c.says) {
			t.Errorf("%s: %+v, %s", name, in, restoredEffect(in.Status))
		}
	}
}

// TestRender_OnlyV7SaysRestore: an approval that was given with an earlier
// renderer is checked with that one, so its text can't change.
func TestRender_OnlyV7SaysRestore(t *testing.T) {
	p := sampleProposal()
	p.Intent.Sources = []IntentSource{{Kind: IntentSourceRestore, Ref: strings.Repeat("ab", 32)}}
	p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: inputKindRestoreTarget, From: strings.Repeat("ab", 32), Status: effectNone})
	for version, says := range map[string]bool{rendererV1: false, rendererV2: false, rendererV3: false, rendererV4: false, rendererV5: false, rendererV6: false, rendererV7: true} {
		out, err := renderProposalAs(p, version)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "It is a restore") != says {
			t.Errorf("%s:\n%s", version, out)
		}
	}
}

// TestSetByChangeAt: a value from an adoption or from the provider is not one
// that a change set, and ChangedSince counts applied changes only.
func TestSetByChangeAt(t *testing.T) {
	l := Open(t.TempDir())
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	first := adoptForTest(t, l, a, json.RawMessage(`{"name":"1","zone":"z","tags":{"k":"1"}}`))
	named := shipChangeModifyForTest(t, l, a, jsonMap("name", `"1"`), jsonMap("name", `"2"`), true, true)
	shipChangeModifyForTest(t, l, a, jsonMap("zone", `"z"`), jsonMap("zone", `"mine"`), true, false)
	shipChangeModifyForTest(t, l, a, jsonMap("tags.k", `"1"`), jsonMap("tags.k", `"2"`), true, true)
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{first.ID: nil, named.ID: {"name"}, head: {"name", "tags.k"}} {
		set, err := l.SetByChangeAt(id, a)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, path := range []string{"name", "tags.k", "zone"} {
			if ok, err := set(path); err != nil {
				t.Fatal(err)
			} else if ok {
				got = append(got, path)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("at %s: %v, want %v", id[:8], got, want)
		}
	}
	for path, want := range map[string]bool{"name": false, "zone": false, "tags.k": true, "tags": true} {
		if got, err := l.ChangedSince(named.ID, a, path); err != nil || got != want {
			t.Errorf("%s since the name: %v, %v", path, got, err)
		}
	}
}
