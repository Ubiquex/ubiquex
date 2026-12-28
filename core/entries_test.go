package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// UBI-348: a proposal says one thing about each address, in one way.

func widgetDelta(creates, modifies, destroys []string) Delta {
	var d Delta
	at := func(name string) Address { return Address{Stack: "payments", Type: "fake_widget", Name: name} }
	for _, name := range creates {
		d.Creates = append(d.Creates, json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"`+name+`","config":{}}`))
	}
	for _, name := range modifies {
		d.Modifies = append(d.Modifies, Modification{Target: at(name)})
	}
	for _, name := range destroys {
		d.Destroys = append(d.Destroys, DestroyEntry{Address: at(name)})
	}
	return d
}

// TestValidate_OneEntryPerAddress: every way to accept a proposal goes
// through Validate.
func TestValidate_OneEntryPerAddress(t *testing.T) {
	names := func(n ...string) []string { return n }
	for name, c := range map[string]struct {
		delta Delta
		says  string
	}{
		"different addresses":    {widgetDelta(names("a"), names("b"), names("c")), ""},
		"two creates":            {widgetDelta(names("a", "b", "a"), nil, nil), "two entries for payments.fake_widget.a, one that creates it and one that creates it"},
		"two modifies":           {widgetDelta(nil, names("a", "a"), nil), "two entries for payments.fake_widget.a, one that modifies it and one that modifies it"},
		"two destroys":           {widgetDelta(nil, nil, names("a", "a")), "two entries for payments.fake_widget.a, one that destroys it and one that destroys it"},
		"a modify and a destroy": {widgetDelta(nil, names("a"), names("a")), "two entries for payments.fake_widget.a, one that modifies it and one that destroys it"},
		"a create and a destroy": {widgetDelta(names("a"), nil, names("a")), "two entries for payments.fake_widget.a, one that creates it and one that destroys it"},
		"a create and a modify":  {widgetDelta(names("a"), names("a"), nil), "two entries for payments.fake_widget.a, one that creates it and one that modifies it"},
	} {
		p := sampleProposal()
		p.Delta = c.delta
		p.BlastRadius = BlastRadius{Creates: int64(len(c.delta.Creates)), Modifies: int64(len(c.delta.Modifies)), Destroys: int64(len(c.delta.Destroys))}
		p.Resolution.Inputs = nil
		for _, m := range c.delta.Modifies {
			p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: "live_state", Resource: m.Target.String(), ObservedHash: "sha256:1"})
		}
		for _, d := range c.delta.Destroys {
			p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: "destroy_target", Resource: d.Address.String(), ObservedHash: "sha256:1", Lookup: json.RawMessage(`{"id":"1"}`)})
		}
		err := Validate(p)
		if c.says == "" && err != nil || c.says != "" && (!errors.Is(err, ErrTwoEntries) || !errors.Is(err, ErrInvalidProposal) || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: got %v, want %q", name, err, c.says)
		}
	}
}

// TestDecodeProposal_OneKeyPerField: a decode keeps the last of two keys
// for one field. What a resource holds is its own business.
func TestDecodeProposal_OneKeyPerField(t *testing.T) {
	const create = `{"stack":"payments","type":"fake_widget","name":"a","config":{"tags":{"env":"a","Env":"b"},"Config":1,"config":2}}`
	const honest = `{"stack":"payments","kind":"change","delta":{"creates":[` + create + `],
		"modifies":[{"target":{"stack":"payments","type":"fake_widget","name":"b"},"before":{"tags.env":1,"tags.Env":2},"after":{"tags.env":3,"tags.Env":4}}],
		"destroys":[{"address":{"stack":"payments","type":"fake_widget","name":"c"},"state":{"tags":{"env":"a","Env":"b"}}}]},
		"resolution":{"inputs":[{"kind":"live_state","resource":"payments.fake_widget.b","lookup":{"id":"1","ID":"2"}}]}}`
	if _, err := DecodeProposal([]byte(honest)); err != nil {
		t.Errorf("a resource's own keys: %v", err)
	}
	for name, c := range map[string]struct{ from, to, says string }{
		"a create's config":    {`"name":"a",`, `"name":"a","Config":{},`, `delta.creates[0] has both "Config" and "config"`},
		"a create's name":      {`"name":"a",`, `"name":"a","NAME":"z",`, `delta.creates[0] has both "name" and "NAME"`},
		"the same case":        {`"name":"a",`, `"name":"a","name":"z",`, `delta.creates[0] has both "name" and "name"`},
		"another letter for s": {`"name":"a",`, `"name":"a","ſtack":"z",`, `delta.creates[0] has both "stack" and "ſtack"`},
		"the proposal's delta": {`"kind":"change",`, `"kind":"change","Delta":{},`, `it has both "Delta" and "delta"`},
		"a delta's modifies":   {`"modifies":[`, `"Modifies":[],"modifies":[`, `delta has both "Modifies" and "modifies"`},
		"a modify's before":    {`"before":`, `"Before":{},"before":`, `delta.modifies[0] has both "Before" and "before"`},
		"a modify's target":    {`"name":"b"`, `"name":"b","Name":"z"`, `delta.modifies[0].target has both "name" and "Name"`},
		"a destroy's state":    {`"state":`, `"State":{},"state":`, `delta.destroys[0] has both "State" and "state"`},
		"an input's lookup":    {`"lookup":`, `"Lookup":{},"lookup":`, `resolution.inputs[0] has both "Lookup" and "lookup"`},
	} {
		edited := strings.Replace(honest, c.from, c.to, 1)
		if edited == honest {
			t.Fatalf("%s: the edit did nothing", name)
		}
		p, err := DecodeProposal([]byte(edited))
		if err == nil {
			err = p.CheckEntries() // a create is still raw in p
		}
		if !errors.Is(err, ErrAmbiguousKeys) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %v, want %q", name, err, c.says)
		}
	}

	p := sampleProposal()
	p.Delta.Creates = []json.RawMessage{json.RawMessage(strings.Replace(create, `"name":"a",`, `"name":"a","Config":{},`, 1))}
	if err := Validate(p); !errors.Is(err, ErrAmbiguousKeys) {
		t.Errorf("Validate: %v", err)
	}
	p.Delta.Creates = []json.RawMessage{json.RawMessage(create)}
	if err := Validate(p); err != nil {
		t.Errorf("Validate, a resource's own keys: %v", err)
	}
}

// TestVerifyPlan_CheckedBeforeItRuns: a ledger can hold a proposal that was
// accepted before Validate refused it. The executor asks VerifyPlan first.
func TestVerifyPlan_CheckedBeforeItRuns(t *testing.T) {
	l := Open(t.TempDir())
	p := inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", widgetDelta([]string{"a", "a"}, nil, nil))
	if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrTwoEntries) {
		t.Errorf("two entries: %v", err)
	}
	p = inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", widgetDelta([]string{"a"}, nil, nil))
	p.Stack = "billing"
	if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrOutsideStack) {
		t.Errorf("another stack's address: %v", err)
	}
}

// TestVerifyPlan_CreateMadeLiveSince: two approved changes create one
// address. Once one is applied, or the address is adopted, the other is
// refused, whichever of them was planned first.
func TestVerifyPlan_CreateMadeLiveSince(t *testing.T) {
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	approve := func(t *testing.T, l *Ledger, at string, names ...string) *Proposal {
		t.Helper()
		p := inputForTest(t, l, KindChange, at, widgetDelta(names, nil, nil))
		p.BlastRadius.Creates = int64(len(names))
		return acceptForTest(t, l, p)
	}
	refused := func(t *testing.T, l *Ledger, p *Proposal, by string) {
		t.Helper()
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), a.String()) || !strings.Contains(err.Error(), by) {
			t.Errorf("got %v, want a refusal naming %s and %s", err, a, by)
		}
	}
	for _, firstApplied := range []bool{true, false} {
		l := Open(t.TempDir())
		one := approve(t, l, "2026-12-25T00:00:00Z", "a")
		two := approve(t, l, "2026-12-25T00:00:01Z", "a", "b")
		for _, p := range []*Proposal{one, two} {
			if err := l.VerifyPlan(p, nil); err != nil {
				t.Errorf("nothing applied yet: %v", err)
			}
		}
		applied, other := one, two
		if !firstApplied {
			applied, other = two, one
		}
		applyWithLookupForTest(t, l, applied.ID, a, `{"id":"1"}`)
		if err := l.VerifyPlan(applied, nil); err != nil {
			t.Errorf("what it created itself: %v", err)
		}
		refused(t, l, other, applied.ID)
	}

	t.Run("adopted", func(t *testing.T) {
		l := Open(t.TempDir())
		p := approve(t, l, "2026-12-25T00:00:00Z", "a")
		adoptForTest(t, l, a, json.RawMessage(`{"id":"1"}`))
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		refused(t, l, p, head)
	})

	// The ledger is read in the order of acceptance, so what the old create
	// made would count as destroyed.
	t.Run("destroyed again", func(t *testing.T) {
		for _, firstApplied := range []bool{true, false} {
			l := Open(t.TempDir())
			one, two := approve(t, l, "2026-12-25T00:00:00Z", "a"), approve(t, l, "2026-12-25T00:00:01Z", "a")
			applied, other := one, two
			if !firstApplied {
				applied, other = two, one
			}
			applyWithLookupForTest(t, l, applied.ID, a, `{"id":"1"}`)
			destroy := acceptForTest(t, l, planOn(t, l, KindChange, a, true, nil))
			applyWithLookupForTest(t, l, destroy.ID, a, "")
			refused(t, l, other, applied.ID)

			again := inputForTest(t, l, KindChange, "2026-12-25T00:00:02Z", widgetDelta([]string{"a"}, nil, nil))
			if err := l.VerifyPlan(again, nil); err != nil {
				t.Errorf("a create planned after the destroy: %v", err)
			}
			if got, err := l.UnappliedChanges(again, nil); err != nil || len(got) != 0 {
				t.Errorf("one that can never be applied is listed: %v, %v", got, err)
			}
			applyWithLookupForTest(t, l, other.ID, a, `{"id":"2"}`)
			if _, found, err := l.FoldState(a); err != nil || found {
				t.Errorf("the reason for the refusal is gone: found %v, %v", found, err)
			}
		}
	})
}

// TestCreate_MisspelledKeyIsRefused: a create's key in another case than the
// field's is refused wherever a proposal is checked, because the executor
// reads it and the fold does not (UBI-353). Reading a ledger that has one
// goes on as before. What is inside config is not ubx's to spell.
func TestCreate_MisspelledKeyIsRefused(t *testing.T) {
	const good = `{"stack":"payments","type":"fake_widget","name":"a","config":{"Name":"x"},"provider":{"source":"s","version":"1"}}`
	l := Open(t.TempDir())
	propose := func(node string) *Proposal {
		p := inputForTest(t, l, KindChange, "2026-12-26T00:00:00Z", Delta{Creates: []json.RawMessage{json.RawMessage(node)}})
		p.BlastRadius.Creates = 1
		return p
	}
	for _, key := range []string{"stack", "type", "name", "config", "provider", "source", "version"} {
		wrong := strings.ToUpper(key[:1]) + key[1:]
		p := propose(strings.Replace(good, `"`+key+`":`, `"`+wrong+`":`, 1))
		want := fmt.Sprintf("has %q, which has to be %q", wrong, key)
		for name, err := range map[string]error{"Validate": Validate(p), "VerifyPlan": l.VerifyPlan(p, nil)} {
			if !errors.Is(err, ErrMisspelledKey) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", name, err, want)
			}
		}
		if _, err := Accept(l, p); !errors.Is(err, ErrMisspelledKey) {
			t.Errorf("Accept, %s: %v", wrong, err)
		}
	}
	if err := l.VerifyPlan(propose(strings.Replace(good, `"config"`, `"Config":1,"config"`, 1)), nil); !errors.Is(err, ErrAmbiguousKeys) {
		t.Errorf("both spellings: %v", err)
	}
	if err := Validate(propose(good)); err != nil {
		t.Error(err)
	}

	// One that is in a ledger already, as an older ubx accepted it.
	old := propose(strings.Replace(good, `"config":`, `"Config":`, 1))
	var err error
	if old.ID, err = Hash(old); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := l.store.WriteProposalIfAbsent(ctx, old.ID, data); err != nil {
		t.Fatal(err)
	}
	if err := l.store.AdvanceHead(ctx, "", old.ID); err != nil {
		t.Fatal(err)
	}
	if chain, err := l.Chain(); err != nil || len(chain) != 1 || string(chain[0].Delta.Creates[0]) != string(old.Delta.Creates[0]) {
		t.Errorf("reading it back: %d entries, %v", len(chain), err)
	}
	if err := l.VerifyPlan(old, nil); !errors.Is(err, ErrMisspelledKey) {
		t.Errorf("applying it: %v", err)
	}
}

func TestUnappliedChanges(t *testing.T) {
	l := Open(t.TempDir())
	approve := func(at string, names ...string) *Proposal {
		t.Helper()
		p := inputForTest(t, l, KindChange, at, widgetDelta(names, nil, nil))
		p.BlastRadius.Creates = int64(len(names))
		return acceptForTest(t, l, p)
	}
	ids := func(names ...string) string {
		t.Helper()
		got, err := l.UnappliedChanges(inputForTest(t, l, KindChange, "2026-12-26T00:00:00Z", widgetDelta(names, nil, nil)), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, u := range got {
			out = append(out, u.Address+" "+u.ProposalID)
		}
		return strings.Join(out, "\n")
	}
	if got := ids("a"); got != "" {
		t.Errorf("an empty ledger: %s", got)
	}
	one, two := approve("2026-12-25T00:00:00Z", "a", "b"), approve("2026-12-25T00:00:01Z", "a")
	if got, want := ids("a"), "payments.fake_widget.a "+one.ID+"\npayments.fake_widget.a "+two.ID; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := ids("c"); got != "" {
		t.Errorf("another address: %s", got)
	}
	applyWithLookupForTest(t, l, one.ID, Address{Stack: "payments", Type: "fake_widget", Name: "a"}, `{"id":"1"}`)
	if got, want := ids("a", "b"), "payments.fake_widget.b "+one.ID; got != want {
		t.Errorf("half of one applied, which stopped the other: got\n%s\nwant\n%s", got, want)
	}

	// Modifies and destroys, listed for each other.
	a := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	modify, destroy := acceptForTest(t, l, planOn(t, l, KindChange, a, false, nil)), acceptForTest(t, l, planOn(t, l, KindChange, a, true, nil))
	unapplied := func() []UnappliedChange {
		t.Helper()
		got, err := l.UnappliedChanges(planOn(t, l, KindChange, a, false, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	both := []UnappliedChange{{Address: a.String(), Op: OpModify, ProposalID: modify.ID}, {Address: a.String(), Op: OpDestroy, ProposalID: destroy.ID}}
	if got := unapplied(); !slices.Equal(got, both) {
		t.Errorf("got %+v", got)
	}
	rec, err := l.BeginApply(modify.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*ResourceApply{{Address: a, Transitions: []Transition{{State: ResourcePending}, {State: ResourceInFlight}}}}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	// The destroy was planned after the modify, which has now been tried.
	// Nothing says yet that it did anything, so both can still be applied.
	both[0].ResultUnknown = true
	if got := unapplied(); !slices.Equal(got, both) {
		t.Errorf("once one was tried: %+v", got)
	}
	applyWithLookupForTest(t, l, destroy.ID, a, "")
	again := inputForTest(t, l, KindChange, "2026-12-26T00:00:01Z", widgetDelta([]string{"a"}, nil, nil))
	if got, err := l.UnappliedChanges(again, nil); err != nil || len(got) != 0 {
		t.Errorf("changes to what was destroyed can't be applied: %+v, %v", got, err)
	}
}

// TestVerifyPlan_AdoptedLookupIsNotAnothers: a lookup is one resource, so
// it has one address in a stack.
func TestVerifyPlan_AdoptedLookupIsNotAnothers(t *testing.T) {
	l := Open(t.TempDir())
	addr := func(typ, name string) Address { return Address{Stack: "payments", Type: typ, Name: name} }
	a, b := addr("fake_widget", "a"), addr("fake_widget", "b")
	adoptForTest(t, l, a, json.RawMessage(`{"id":"1"}`))
	adoptForTest(t, l, b, json.RawMessage(`{"id":"2"}`))
	const lookupA, lookupB = `{"id":"payments.fake_widget.a"}`, ` { "id": "payments.fake_widget.b" } `

	input := func(at Address, lookup string) ResolutionInput {
		in := ResolutionInput{Kind: "live_state", Resource: at.String(), ObservedHash: "sha256:1"}
		if lookup != "" {
			in.Lookup = json.RawMessage(lookup)
		}
		return in
	}
	adoption := func(at Address, inputs ...ResolutionInput) *Proposal {
		node, _ := json.Marshal(map[string]any{"stack": at.Stack, "type": at.Type, "name": at.Name, "state": map[string]any{}})
		return inputForTest(t, l, KindAdoption, "2026-12-25T00:00:00Z", Delta{Creates: []json.RawMessage{node}}, inputs...)
	}
	drift := func(at Address, lookup string) *Proposal {
		return planOn(t, l, KindDriftAdopt, at, false, func(p *Proposal) { p.Resolution.Inputs[0].Lookup = json.RawMessage(lookup) })
	}
	c := addr("fake_widget", "c")
	two := adoption(c, input(c, `{"id":"3"}`), input(addr("fake_widget", "d"), `{"id":"3"}`))
	two.Delta.Creates = append(two.Delta.Creates, adoption(addr("fake_widget", "d")).Delta.Creates...)

	for name, c := range map[string]struct {
		p    *Proposal
		says string
	}{
		"a new one":                          {adoption(c, input(c, `{"id":"3"}`)), ""},
		"another type":                       {adoption(addr("fake_gadget", "c"), input(addr("fake_gadget", "c"), lookupB)), ""},
		"no lookup":                          {adoption(c, input(c, "")), ""},
		"its own":                            {drift(a, lookupA), ""},
		"another's":                          {adoption(c, input(c, lookupA)), "payments.fake_widget.c has the lookup of payments.fake_widget.a"},
		"another's, after one with none":     {adoption(c, input(c, ""), input(c, lookupB)), "payments.fake_widget.c has the lookup of payments.fake_widget.b"},
		"another's, in a drift_adopt":        {drift(a, lookupB), "payments.fake_widget.a has the lookup of payments.fake_widget.b"},
		"another's, for a third resource":    {adoption(c, input(c, `{"id":"3"}`), input(b, lookupA)), "payments.fake_widget.b has the lookup of payments.fake_widget.a"},
		"one lookup for two in one adoption": {two, "payments.fake_widget.d has the lookup of payments.fake_widget.c"},
	} {
		err := l.VerifyPlan(c.p, nil)
		if c.says == "" && err != nil || c.says != "" && (!errors.Is(err, ErrAlreadyManaged) || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: got %v, want %q", name, err, c.says)
		}
	}

	outside := adoption(c, input(c, `{"id":"3"}`), input(Address{Stack: "billing", Type: "fake_widget", Name: "z"}, `{"id":"4"}`))
	if err := l.VerifyPlan(outside, nil); !errors.Is(err, ErrOutsideStack) {
		t.Errorf("a lookup for another stack's address: %v", err)
	}
}

// TestDecodeProposal_NewerFormat: the decode would drop a field that this ubx
// does not know, wherever it is, but for a create, which stays as it is.
func TestDecodeProposal_NewerFormat(t *testing.T) {
	const known = `{"stack":"payments","kind":"change","delta":{"creates":[{"stack":"payments","type":"fake_widget","name":"a","config":{"later":1},"later":1}],
		"modifies":[{"target":{"stack":"payments","type":"fake_widget","name":"b"},"after":{"later":3},"provider":{"source":"aws","version":"1.4.0"}}]},
		"resolution":{"inputs":[{"kind":"live_state","resource":"payments.fake_widget.b","lookup":{"later":"1"}}]}}`
	if _, err := DecodeProposal([]byte(known)); err != nil {
		t.Errorf("a resource's own keys: %v", err)
	}
	for _, at := range []string{`"kind":"change"`, `"modifies":[{`, `"name":"b"`, `"version":"1.4.0"`, `"kind":"live_state"`} {
		more := at + `,"later":1`
		if strings.HasSuffix(at, "{") {
			more = at + `"later":1,`
		}
		_, err := DecodeProposal([]byte(strings.Replace(known, at, more, 1)))
		if !errors.Is(err, ErrProposalNewerFormat) || !strings.Contains(err.Error(), `"later"`) || !strings.Contains(err.Error(), "Upgrade ubx") {
			t.Errorf("after %s: %v", at, err)
		}
	}
}
