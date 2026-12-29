package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// planOn is a proposal of kind on addr that says what the ledger holds.
// edit changes it.
func planOn(t *testing.T, l *Ledger, kind ProposalKind, addr Address, destroy bool, edit func(p *Proposal)) *Proposal {
	t.Helper()
	state, _, err := l.FoldState(addr)
	if err != nil {
		t.Fatal(err)
	}
	lookup, _, err := l.LastLookup(addr)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := ObservedHash(state)
	if err != nil {
		t.Fatal(err)
	}
	in := ResolutionInput{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: lookup}
	delta := Delta{Modifies: []Modification{{Target: addr}}}
	if destroy {
		in.Kind = "destroy_target"
		delta = Delta{Destroys: []DestroyEntry{{Address: addr, State: state}}}
	}
	p := inputForTest(t, l, kind, "2026-12-25T00:00:00Z", delta, in)
	p.BlastRadius.Destroys = int64(len(delta.Destroys))
	if edit != nil {
		edit(p)
	}
	return p
}

func jsonMap(pairs ...string) map[string]json.RawMessage {
	m := map[string]json.RawMessage{}
	for i := 0; i < len(pairs); i += 2 {
		m[pairs[i]] = json.RawMessage(pairs[i+1])
	}
	return m
}

func TestVerifyPlan_ValuesAreTheRecordedOnes(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","big":9007199254740992,"size":1,"none":null,"list":[1,2],"tags":{"a.b":"dotted","a":{"b":"nested"}},"secret":{"$redacted":{"sha256":"x"}}}`))

	for _, c := range []struct {
		name          string
		before, after map[string]json.RawMessage
		says          string // "" if it agrees
	}{
		{"every kind of value", jsonMap("size", `1`, "none", `null`, "list", `[1,2]`, "secret", `{"$redacted":{"sha256":"x"}}`), nil, ""},
		{"a key with a dot in it", jsonMap(`tags["a.b"]`, `"dotted"`), nil, ""},
		{"a key in a key", jsonMap("tags.a.b", `"nested"`), nil, ""},
		{"the value of the other", jsonMap("tags.a.b", `"dotted"`), nil, "its before values differ at tags.a.b"},
		{"a new attribute", nil, jsonMap("color", `"red"`), ""},
		{"another value", jsonMap("size", `2`), jsonMap("size", `3`), "its before values differ at size"},
		{"a number that is one more", jsonMap("big", `9007199254740993`), nil, "its before values differ at big"},
		{"a value of another type", jsonMap("size", `"1"`), nil, "its before values differ at size"},
		{"an attribute there is not", jsonMap("color", `"red"`), nil, "its before values differ at color"},
		{"one that is there said to be new", nil, jsonMap("size", `3`), "its before values differ at size"},
		{"another fingerprint", jsonMap("secret", `{"$redacted":{"sha256":"y"}}`), nil, "its before values differ at secret"},
	} {
		// What a change says was there, a revert puts back.
		for kind, side := range map[ProposalKind]string{KindChange: "before", KindDriftAdopt: "before", KindDriftRevert: "after"} {
			p := planOn(t, l, kind, addr, false, func(p *Proposal) {
				m := &p.Delta.Modifies[0]
				if m.Before, m.After = c.before, c.after; kind == KindDriftRevert {
					m.Before, m.After = c.after, c.before
				}
			})
			err := l.VerifyPlan(p, nil)
			if c.says == "" {
				if err != nil {
					t.Errorf("%s, %s: %v", kind, c.name, err)
				}
				continue
			}
			if want := strings.Replace(c.says, "before", side, 1); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s, %s: got %v, want %q", kind, c.name, err, want)
			}
		}
	}

	// A destroy carries all of it.
	for state, says := range map[string]string{
		`{"big":9007199254740992,"none":null,"size":1,"id":"1","list":[1,2],"tags":{"a":{"b":"nested"},"a.b":"dotted"},"secret":{"$redacted":{"sha256":"x"}}}`: "",
		`{"id":"1"}`: "its state differs at big, list, none, secret, size, tags",
		`null`:       "its state differs at big, id, list, none, secret, size, tags",
		`[1]`:        "its state differs at some attribute",
	} {
		err := l.VerifyPlan(planOn(t, l, KindChange, addr, true, func(p *Proposal) { p.Delta.Destroys[0].State = json.RawMessage(state) }), nil)
		if says == "" && err != nil || says != "" && (err == nil || !strings.Contains(err.Error(), says)) {
			t.Errorf("destroy with %q: got %v, want %q", state, err, says)
		}
	}
}

// TestVerifyPlan_WhatADriftAdoptMayBring: accepting one records what a
// scan read, under a lookup that may be new. What it says was recorded
// before still has to be right, and it cannot say two things.
func TestVerifyPlan_WhatADriftAdoptMayBring(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1"}`))
	set := func(i int, lookup, hash string) func(p *Proposal) {
		return func(p *Proposal) {
			for len(p.Resolution.Inputs) <= i {
				p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[0])
			}
			p.Resolution.Inputs[i].Lookup, p.Resolution.Inputs[i].ObservedHash = json.RawMessage(lookup), hash
		}
	}
	if err := l.VerifyPlan(planOn(t, l, KindDriftAdopt, addr, false, set(0, `{"id":"moved"}`, "read just now")), nil); err != nil {
		t.Error(err)
	}
	if err := l.VerifyPlan(planOn(t, l, KindDriftAdopt, addr, false, set(1, `{"id":"moved"}`, "read just now")), nil); err == nil ||
		!strings.Contains(err.Error(), "its lookup differs, its observed_hash differs") {
		t.Errorf("two inputs that disagree: %v", err)
	}
	gone := Address{Stack: "payments", Type: "fake_widget", Name: "gone"}
	p := planOn(t, l, KindDriftAdopt, addr, false, func(p *Proposal) {
		p.Delta.Modifies[0].Target, p.Resolution.Inputs[0].Resource = gone, gone.String()
	})
	if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Errorf("a resource the ledger does not hold: %v", err)
	}
}

func TestVerifyPlan_ProviderSource(t *testing.T) {
	l := Open(t.TempDir())
	created := Address{Stack: "payments", Type: "fake_widget", Name: "created"}
	adopted := Address{Stack: "payments", Type: "fake_widget", Name: "adopted"}
	adoptForTest(t, l, adopted, json.RawMessage(`{"id":"1"}`))
	adoptForTest(t, l, created, json.RawMessage(`{"id":"1"}`))
	apply := func(edit func(p *Proposal), applied bool) {
		t.Helper()
		p := acceptForTest(t, l, planOn(t, l, KindChange, created, false, edit))
		if applied {
			applyWithLookupForTest(t, l, p.ID, created, `{"id":"1"}`)
		}
	}
	by := func(source string) func(p *Proposal) {
		return func(p *Proposal) { p.Delta.Modifies[0].Provider = &ProviderRef{Source: source, Version: "1"} }
	}
	apply(by("one"), true)
	apply(by("two"), false) // accepted, never applied
	if got, err := l.ProviderSource(created); err != nil || got != "one" {
		t.Fatalf("ProviderSource %q, %v; want one", got, err)
	}

	only := func(sources ...string) StackProviders {
		stack := StackProviders{}
		for _, s := range sources {
			stack[s] = ProviderRef{Source: s, Version: "1"}
		}
		return stack
	}
	for _, c := range []struct {
		name     string
		addr     Address
		provider *ProviderRef
		declared StackProviders
		says     string
	}{
		{"the recorded one", created, &ProviderRef{Source: "one", Version: "1"}, nil, ""},
		{"another version of it", created, &ProviderRef{Source: "one", Version: "2"}, nil, ""},
		{"another one", created, &ProviderRef{Source: "two"}, nil, "its provider source differs"},
		{"another one, the recorded one declared", created, &ProviderRef{Source: "two", Version: "1"}, only("one", "two"), "its provider source differs"},
		{"another one, the recorded one gone", created, &ProviderRef{Source: "two", Version: "1"}, only("two"), ""},
		{"none", created, nil, only("one"), "does not say which provider it was made with"},
		{"one without a version", created, &ProviderRef{Source: "one"}, only("one"), "and which version of it"},
		{"nothing recorded", adopted, &ProviderRef{Source: "two"}, nil, ""},
	} {
		for _, destroy := range []bool{false, true} {
			err := l.VerifyPlan(planOn(t, l, KindChange, c.addr, destroy, func(p *Proposal) {
				if destroy {
					p.Delta.Destroys[0].Provider = c.provider
				} else {
					p.Delta.Modifies[0].Provider = c.provider
				}
			}), c.declared)
			if c.says == "" && err != nil || c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
				t.Errorf("%s, destroy %v: got %v, want %q", c.name, destroy, err, c.says)
			}
		}
	}
	// A revert records none, and that is not an omission.
	if err := l.VerifyPlan(planOn(t, l, KindDriftRevert, created, false, nil), nil); err != nil {
		t.Error(err)
	}
}

// TestVerifyPlan_PassesOverWhatWasApplied: nothing more is done to a
// target that went through, so it does not stop the rest. The id is the
// proposal's hash, not what its file claims.
func TestVerifyPlan_PassesOverWhatWasApplied(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1"}`))
	wrong := func(p *Proposal) { p.Resolution.Inputs[0].Lookup = json.RawMessage(`{"id":"theirs"}`) }

	p := acceptForTest(t, l, planOn(t, l, KindChange, addr, false, wrong))
	if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Fatalf("before it was applied: %v", err)
	}
	applyWithLookupForTest(t, l, p.ID, addr, `{"id":"theirs"}`)
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Errorf("after: %v", err)
	}
	forged := planOn(t, l, KindChange, addr, false, func(p *Proposal) { p.Resolution.Inputs[0].Lookup = json.RawMessage(`{"id":"another"}`) })
	forged.ID = p.ID
	if err := l.VerifyPlan(forged, nil); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Errorf("another plan with its id: %v", err)
	}
}

// TestLastLookup_IgnoresWhatADishonestPlanSays: a ledger from before
// UBI-345 can hold one. Plans made after it are right all the same.
func TestLastLookup_IgnoresWhatADishonestPlanSays(t *testing.T) {
	for _, kind := range []ProposalKind{KindChange, KindDriftRevert} {
		l := Open(t.TempDir())
		addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
		adoptForTest(t, l, addr, json.RawMessage(`{"id":"1"}`))
		own, _, err := l.LastLookup(addr)
		if err != nil {
			t.Fatal(err)
		}
		acceptForTest(t, l, planOn(t, l, kind, addr, false, func(p *Proposal) { p.Resolution.Inputs[0].Lookup = json.RawMessage(`{"id":"theirs"}`) }))
		if got, _, err := l.LastLookup(addr); err != nil || !SameLookup(got, own) {
			t.Errorf("after a %s: LastLookup %s, %v; want %s", kind, got, err, own)
		}
	}
}

// TestVerifyPlan_Creates: a change creates only where the ledger holds
// nothing live, and does not state what it creates (UBI-346).
func TestVerifyPlan_Creates(t *testing.T) {
	l := Open(t.TempDir())
	live, gone := Address{Stack: "payments", Type: "fake_widget", Name: "live"}, Address{Stack: "payments", Type: "fake_widget", Name: "gone"}
	adoptForTest(t, l, live, json.RawMessage(`{"id":"1"}`))
	adoptForTest(t, l, gone, json.RawMessage(`{"id":"2"}`))
	destroy := acceptForTest(t, l, planOn(t, l, KindChange, gone, true, nil))
	create := func(kind ProposalKind, node string) *Proposal {
		p := inputForTest(t, l, kind, "2026-12-25T00:00:00Z", Delta{Creates: []json.RawMessage{json.RawMessage(node)}})
		if kind == KindChange {
			p.BlastRadius.Creates = 1
		}
		return p
	}
	const isLive, states = "the ledger already holds a live one there", "states what it is"
	notYet := create(KindChange, `{"stack":"payments","type":"fake_widget","name":"gone","config":{}}`)
	if err := l.VerifyPlan(notYet, nil); err == nil || !strings.Contains(err.Error(), isLive) {
		t.Errorf("a destroy that was only approved: %v", err)
	}
	applyWithLookupForTest(t, l, destroy.ID, gone, "")

	for _, c := range []struct {
		node string
		says []string
	}{
		{`{"stack":"payments","type":"fake_widget","name":"new","config":{}}`, nil},
		{`{"stack":"payments","type":"fake_widget","name":"gone","config":{}}`, nil},
		{`{"stack":"payments","type":"fake_widget","name":"new","config":{"state":"on"}}`, nil},
		{`{"stack":"payments","type":"fake_widget","name":"live","config":{}}`, []string{isLive}},
		{`{"stack":"payments","type":"fake_widget","name":"new","config":{},"state":{"id":"9"}}`, []string{states}},
		{`{"stack":"payments","type":"fake_widget","name":"new","state":{"id":"9"}}`, []string{states}},
		{`{"stack":"payments","type":"fake_widget","name":"new","config":{},"state":null}`, []string{states}},
		{`{"stack":"payments","type":"fake_widget","name":"live","config":{},"state":{"id":"9"}}`, []string{isLive, states}},
	} {
		err := l.VerifyPlan(create(KindChange, c.node), nil)
		if len(c.says) == 0 && err != nil || len(c.says) > 0 && !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("%s: %v", c.node, err)
		}
		for _, say := range c.says {
			if err != nil && !strings.Contains(err.Error(), say) {
				t.Errorf("%s: %v, want %q", c.node, err, say)
			}
		}
	}
	// An adoption is what states a resource.
	if err := l.VerifyPlan(create(KindAdoption, `{"stack":"payments","type":"fake_widget","name":"new","state":{"id":"9"}}`), nil); err != nil {
		t.Errorf("an adoption: %v", err)
	}

	// Its own create, once applied, is not held against a change.
	p := acceptForTest(t, l, create(KindChange, `{"stack":"payments","type":"fake_widget","name":"new","config":{}}`))
	applyWithLookupForTest(t, l, p.ID, Address{Stack: "payments", Type: "fake_widget", Name: "new"}, `{"id":"3"}`)
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Errorf("a change applied already: %v", err)
	}
	// Nor is one from before this check that created over a live resource.
	over := acceptForTest(t, l, create(KindChange, `{"stack":"payments","type":"fake_widget","name":"live","config":{}}`))
	if err := l.VerifyPlan(over, nil); err == nil {
		t.Error("approved and not applied: accepted")
	}
	applyWithLookupForTest(t, l, over.ID, live, `{"id":"4"}`)
	if err := l.VerifyPlan(over, nil); err != nil {
		t.Errorf("applied already: %v", err)
	}
}

// TestVerifyPlan_SecretsAreTheRecordedOnes: which secret an attribute was set
// from before is on the page an approver reads, so a plan can't say another
// one than the ledger.
func TestVerifyPlan_SecretsAreTheRecordedOnes(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","secret":{"$redacted":{"sha256":"x"}}}`))
	p := planOn(t, l, KindChange, addr, false, func(p *Proposal) {
		m := &p.Delta.Modifies[0]
		m.Before, m.After = jsonMap("secret", `{"$redacted":{"sha256":"x"}}`), jsonMap("secret", `{"$secret":{"name":"new"}}`)
	})
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Errorf("%v", err)
	}
	p = planOn(t, l, KindChange, addr, false, func(p *Proposal) {
		m := &p.Delta.Modifies[0]
		m.Before, m.After = jsonMap("secret", `{"$redacted":{"sha256":"x"}}`), jsonMap("secret", `{"$secret":{"name":"new"}}`)
		m.BeforeSecrets = jsonMap("secret", `{"$secret":{"name":"new"}}`)
	})
	if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "it names other secrets than were recorded at secret") {
		t.Errorf("%v", err)
	}
	// Nor which one may be sent again, in a revert either (UBI-355).
	for _, kind := range []ProposalKind{KindChange, KindDriftRevert} {
		p = planOn(t, l, kind, addr, false, func(p *Proposal) {
			p.Delta.Modifies[0].UnchangedSecrets = jsonMap("secret", `{"$secret":{"name":"new"}}`)
		})
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "it names other secrets than were recorded at secret") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}
