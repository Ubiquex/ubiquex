package core

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// settledFixture is a proposal that settles payments.aws_db_instance.db, with
// something of everything the page has a line for.
func settledFixture(kind ProposalKind, delta Delta) *Proposal {
	addr := Address{Stack: "payments", Type: "aws_db_instance", Name: "db"}
	p := &Proposal{
		SchemaVersion: SchemaVersion,
		Stack:         "payments",
		Parent:        "sha256:" + strings.Repeat("cd", 32),
		Kind:          kind,
		Intent:        Intent{Summary: "settle what was changed in the console"},
		Delta:         delta,
		Resolution: Resolution{ResolvedAt: "2026-12-26T12:00:00Z", Inputs: []ResolutionInput{
			{Kind: "live_state", Resource: addr.String(), ObservedHash: "sha256:def", Lookup: json.RawMessage(`{"id":"db-1"}`)},
		}},
		CostDelta: CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		Status:    StatusDraft,
	}
	p.QuotesKeys()
	return p
}

var settledAddr = Address{Stack: "payments", Type: "aws_db_instance", Name: "db"}

func fingerprint(of string) string { return `{"$redacted":{"sha256":"` + of + `"}}` }

func keepFixture() *Proposal {
	p := settledFixture(KindDriftAdopt, Delta{Modifies: []Modification{{
		Target:        settledAddr,
		Before:        jsonMap("tags.env", `"prod"`, "size", `1`, "password", fingerprint("aa"), "users", `[{"name":"a","password":`+fingerprint("bb")+`}]`, `labels["a.b"]`, `{"$unsettled":{"path":"a.b","proposal":"x"}}`),
		After:         jsonMap("tags.env", `"test"`, "tags.owner", `"me"`, "password", fingerprint("cc"), "users", `[{"name":"b","password":`+fingerprint("dd")+`}]`, `labels["a.b"]`, `"c"`),
		BeforeSecrets: jsonMap("password", `{"$secret":{"name":"db_password"}}`),
	}}})
	p.Intent.Sources = []IntentSource{
		{Kind: "dialogue", Ref: "chat.json", ContentHash: "sha256:1"},
		{Kind: "gcp_audit", Ref: "e1", ContentHash: "sha256:2", EventID: "e1", EventName: "UpdateDB", EventTime: "2026-12-26T11:00:00Z", ActorARN: "sam@example.com", SourceIP: "10.0.0.1"},
	}
	p.AsReconcile(settledAddr, ReconcileKeep, "hashicorp/aws", []string{"master_key"})
	return p
}

func undoFixture() *Proposal {
	p := settledFixture(KindDriftRevert, Delta{Modifies: []Modification{{
		Target:           settledAddr,
		Before:           jsonMap("tags.env", `"test"`, "tags.owner", `"me"`, "password", fingerprint("cc")),
		After:            jsonMap("tags.env", `"prod"`, "size", `1`, "password", `{"$secret":{"name":"db_password"}}`),
		UnchangedSecrets: jsonMap("replica_password", `{"$secret":{"name":"replica_password"}}`),
	}}})
	p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: inputKindReconcileLeft, Resource: settledAddr.String(), From: "status"})
	p.BlastRadius.Modifies = 1
	p.AsReconcile(settledAddr, ReconcileUndo, "hashicorp/aws", []string{"master_key"})
	return p
}

func goneFixture() *Proposal {
	p := settledFixture(KindChange, Delta{Destroys: []DestroyEntry{{Address: settledAddr, State: json.RawMessage(`{"id":"db-1","size":1}`)}}})
	p.BlastRadius.Destroys = 1
	p.AsReconcile(settledAddr, ReconcileGone, "hashicorp/aws", nil)
	return p
}

// asFirstWritten makes p, a plan to record a resource as gone, what an ubx
// from before UBI-359 made.
func asFirstWritten(p *Proposal) *Proposal {
	p.Resolution.Inputs = slices.DeleteFunc(p.Resolution.Inputs, ResolutionInput.isOlderUbxNote)
	for i := range p.Delta.Destroys {
		p.Delta.Destroys[i].OnlyIfGone = false
	}
	return p
}

// driftOf is a scan of addr that found live, with a hash of its own.
func driftOf(t *testing.T, l *Ledger, addr Address, live string, schema any) *ScanResult {
	t.Helper()
	hash, err := ObservedHash(json.RawMessage(live))
	if err != nil {
		t.Fatal(err)
	}
	lookup, _, err := l.LastLookup(addr)
	if err != nil {
		t.Fatal(err)
	}
	return &ScanResult{Outcome: ScanDrifted, Address: addr, Observed: json.RawMessage(live), ObservedHash: hash, ResourceSchema: schema, Lookup: lookup}
}

// TestRenderReconcile_NoSensitiveValue: neither a value nor a fingerprint of
// one is on the page, and a mixed attribute says whether that part changed.
func TestRenderReconcile_NoSensitiveValue(t *testing.T) {
	for name, p := range map[string]*Proposal{"keep": keepFixture(), "undo": undoFixture()} {
		if page := string(mustRender(t, p)); strings.Contains(page, RedactedMarkerKey) || strings.Contains(page, "(an element") {
			t.Errorf("%s:\n%s", name, page)
		}
	}
	list := func(name, sha string) map[string]json.RawMessage {
		return jsonMap("users", `[{"name":"`+name+`","password":`+fingerprint(sha)+`}]`)
	}
	for sha, says := range map[string]bool{"aa": false, "bb": true} {
		p := settledFixture(KindDriftAdopt, Delta{Modifies: []Modification{{Target: settledAddr, Before: list("a", "aa"), After: list("b", sha)}}})
		if page := string(mustRender(t, p)); strings.Contains(page, "Something sensitive in it changed too") != says || !strings.Contains(page, `users: recorded [{"name":"a","password":"(sensitive)"}], live [{"name":"b"`) {
			t.Errorf("%s:\n%s", sha, page)
		}
	}
}

// TestRenderReconcile_NotBeforeVersion8: the older versions, which approvals hold
// the bytes of, show a drift proposal as they did.
func TestRenderReconcile_NotBeforeVersion8(t *testing.T) {
	for _, version := range []string{rendererV1, rendererV2, rendererV3, rendererV4, rendererV5, rendererV6, rendererV7} {
		for name, p := range map[string]*Proposal{"keep": keepFixture(), "undo": undoFixture(), "gone": goneFixture()} {
			page, err := renderProposalAs(p, version)
			if err != nil {
				t.Fatal(err)
			}
			for _, words := range []string{" wins", "WHO CHANGED IT", "RECORD AS GONE"} {
				if strings.Contains(string(page), words) {
					t.Errorf("%s of version %s says %q", name, version, words)
				}
			}
		}
	}
}

// TestRevert_CountsOnlyOnceApplied: an accepted drift_revert that no apply has
// done is no part of what the ledger says is there, anywhere, and it is among
// the approved changes that wait.
func TestRevert_CountsOnlyOnceApplied(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	first := adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1}`))
	kept, err := GenerateProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":2}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	kept = acceptForTest(t, l, kept)
	revert, err := GenerateRevertProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":3}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	revert = acceptForTest(t, l, revert)

	says := func(id, state string) {
		t.Helper()
		if got, _, err := l.FoldState(addr); err != nil || !sameJSON(got, json.RawMessage(state)) {
			t.Errorf("the state is %s, %v", got, err)
		}
		blame, err := Blame(l, addr)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range blame.Entries {
			if want := map[string]string{"id": first.ID, "size": id}[e.Path]; e.ProposalID != want {
				t.Errorf("blame: %s is from %s, want %s", e.Path, e.ProposalID, want)
			}
		}
		if last, _, err := l.LastContributor(addr); err != nil || last.ID != id {
			t.Errorf("the last change is %s, %v, want %s", last.ID, err, id)
		}
		fleet, err := l.Fleet("payments")
		if err != nil || len(fleet) != 1 || fleet[0].ProposalID != id {
			t.Errorf("the fleet has %+v, %v, want %s", fleet, err, id)
		}
	}
	says(kept.ID, `{"id":"1","size":2}`)
	later, err := GenerateRevertProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":4}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	if waiting, err := l.UnappliedChanges(later, nil); err != nil || len(waiting) != 1 || waiting[0].ProposalID != revert.ID {
		t.Errorf("waiting: %+v, %v", waiting, err)
	}

	applyWithLookupForTest(t, l, revert.ID, addr, `{"id":"1"}`)
	says(revert.ID, `{"id":"1","size":2}`)
}

// TestRevert_WhatOnlyTheProviderSets: is left as it is and named, and alone it
// is nothing to put back.
func TestRevert_WhatOnlyTheProviderSets(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1,"status":"ok"}`))
	schema := ownershipFake{owned: map[string]bool{"status": true}}
	p, err := GenerateRevertProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":2,"status":"busy"}`, schema))
	if err != nil {
		t.Fatal(err)
	}
	if m := p.Delta.Modifies[0]; len(m.After) != 1 || len(m.Before) != 1 || strings.Join(p.NotUndone(addr), ",") != "status" {
		t.Errorf("%+v, left %v", m, p.NotUndone(addr))
	}
	// status goes on changing by itself, and that is no reason to plan again.
	if err := p.SameAsPlanned(l, driftOf(t, l, addr, `{"id":"1","size":2,"status":"idle"}`, schema)); err != nil {
		t.Error(err)
	}
	if err := p.SameAsPlanned(l, driftOf(t, l, addr, `{"id":"1","size":3,"status":"busy"}`, schema)); !errors.Is(err, ErrStaleObservation) || !strings.Contains(err.Error(), "at size") {
		t.Errorf("%v", err)
	}
	if _, err := GenerateRevertProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":1,"status":"busy"}`, schema)); !errors.Is(err, ErrOnlyProviderSets) || !strings.Contains(err.Error(), "status") {
		t.Errorf("%v", err)
	}
}

// TestReconcile_BackToTheRecordedIsAChange: what a keep was to record is not
// there any more, although the ledger agrees with what is.
func TestReconcile_BackToTheRecordedIsAChange(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1}`))
	res := driftOf(t, l, addr, `{"id":"1","size":2}`, nil)
	for _, generate := range []func(*Ledger, string, *ScanResult) (*Proposal, error){GenerateProposal, GenerateRevertProposal} {
		p, err := generate(l, "payments", res)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SameAsPlanned(l, res); err != nil {
			t.Error(err)
		}
		if err := p.SameAsPlanned(l, driftOf(t, l, addr, `{"id":"1","size":1}`, nil)); !errors.Is(err, ErrStaleObservation) {
			t.Errorf("%s: %v", p.Kind, err)
		}
	}
}

// TestVerifyPlan_Reconcile: a proposal can say that it keeps, undoes or
// records as gone only what it does to its one resource.
func TestVerifyPlan_Reconcile(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	other := Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1}`))
	adoptForTest(t, l, other, json.RawMessage(`{"id":"2"}`))
	res := driftOf(t, l, addr, `{"id":"1","size":2}`, nil)
	plan := func(kind ProposalKind) *Proposal {
		t.Helper()
		var p *Proposal
		var err error
		switch kind {
		case KindDriftAdopt:
			p, err = GenerateProposal(l, "payments", res)
		case KindDriftRevert:
			p, err = GenerateRevertProposal(l, "payments", res)
		default:
			p = planOn(t, l, KindChange, addr, true, func(*Proposal) {})
		}
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	right := map[ProposalKind]string{KindDriftAdopt: ReconcileKeep, KindDriftRevert: ReconcileUndo, KindChange: ReconcileGone}
	for kind, own := range right {
		for _, action := range []string{ReconcileKeep, ReconcileUndo, ReconcileGone, "", "adopt"} {
			p := plan(kind)
			p.AsReconcile(addr, action, "", nil)
			if err := l.VerifyPlan(p, nil); (err == nil) != (action == own) {
				t.Errorf("a %s that says %q: %v", kind, action, err)
			}
		}
		p := plan(kind)
		p.AsReconcile(other, own, "", nil)
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("a %s that names another resource: %v", kind, err)
		}
		p = plan(kind)
		p.AsReconcile(addr, own, "", nil)
		p.AsReconcile(addr, own, "", nil)
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("a %s that says it twice: %v", kind, err)
		}
	}
}

// TestAccept_ReconcileWaitsForAnApply: whatever way it is accepted.
func TestAccept_ReconcileWaitsForAnApply(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1}`))
	keep, err := GenerateProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":2}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	undo, err := GenerateRevertProposal(l, "payments", driftOf(t, l, addr, `{"id":"1","size":2}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	gone := planOn(t, l, KindChange, addr, true, func(*Proposal) {})
	gone.AsReconcile(addr, ReconcileGone, "", nil)
	_, release, err := Open(l.Dir()).LockApply()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []*Proposal{keep, undo, gone} {
		if _, err := Accept(l, p); !errors.Is(err, ErrApplyRunning) || !strings.Contains(err.Error(), "Try again when it has ended") {
			t.Errorf("%s: %v", p.Kind, err)
		}
	}
	release()
	acceptForTest(t, l, keep)
}

// TestOnlyIfGone_SaidTheThreeWaysOrNone: the resolution input tells this ubx,
// the field one that doesn't know that input, and the note one that drops a
// field it doesn't know (UBI-359). A draft that has only some of them is
// refused. An accepted entry can be from before the last two, and is as good;
// one that has the field and not the input is not, and still destroys nothing.
func TestOnlyIfGone_SaidTheThreeWaysOrNone(t *testing.T) {
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	field := func(p *Proposal, v bool) { p.Delta.Destroys[0].OnlyIfGone = v }
	without := func(p *Proposal, is func(ResolutionInput) bool) {
		p.Resolution.Inputs = slices.DeleteFunc(p.Resolution.Inputs, is)
	}
	marker := func(in ResolutionInput) bool { return in.Kind == inputKindReconcile }
	for name, c := range map[string]struct {
		edit           func(*Proposal)
		good, accepted bool // whether it is let through as a draft, and as an accepted entry
	}{
		"all three":   {func(*Proposal) {}, true, true},
		"none":        {func(p *Proposal) { asFirstWritten(p); without(p, marker) }, true, true},
		"first form":  {func(p *Proposal) { asFirstWritten(p) }, false, true},
		"no field":    {func(p *Proposal) { field(p, false) }, false, true},
		"no note":     {func(p *Proposal) { without(p, ResolutionInput.isOlderUbxNote) }, false, true},
		"no marker":   {func(p *Proposal) { without(p, marker) }, false, false},
		"field alone": {func(p *Proposal) { asFirstWritten(p); without(p, marker); field(p, true) }, false, false},
		"note alone":  {func(p *Proposal) { field(p, false); without(p, marker) }, false, false},
		"note twice": {func(p *Proposal) {
			p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[len(p.Resolution.Inputs)-1])
		}, false, true},
		"another word": {func(p *Proposal) {
			asFirstWritten(p)
			p.AsReconcile(addr, ReconcileGone, "", nil)
			p.Resolution.Inputs = slices.DeleteFunc(p.Resolution.Inputs, marker)
			p.AsReconcile(addr, ReconcileKeep, "", nil)
		}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := Open(t.TempDir())
			adoptForTest(t, l, addr, json.RawMessage(`{"id":"1","size":1}`))
			p := planOn(t, l, KindChange, addr, true, func(p *Proposal) {
				p.AsReconcile(addr, ReconcileGone, "", nil)
				c.edit(p)
			})
			if err := l.VerifyPlan(p, nil); (err == nil) != c.good || err != nil && !errors.Is(err, ErrDisagreesWithLedger) {
				t.Errorf("a draft, by VerifyPlan: %v", err)
			}
			if err := Validate(p); (err == nil) != c.good || err != nil && !errors.Is(err, ErrInvalidProposal) {
				t.Errorf("by Validate: %v", err)
			}
			p.Acceptance = &Acceptance{Method: "local"}
			if err := l.VerifyPlan(p, nil); (err == nil) != c.accepted {
				t.Errorf("accepted: %v", err)
			}
			if name != "none" && name != "note alone" && name != "another word" && !p.RecordsGone(addr) {
				t.Error("it would destroy")
			}
		})
	}
}

// TestOlderUbxNote_IsRefusedByThem: what makes an ubx refuse that drops a field
// it doesn't know is that this is a data_source whose resource is not an
// address. This ubx does not take it for one.
func TestOlderUbxNote_IsRefusedByThem(t *testing.T) {
	p := goneFixture()
	in := p.Resolution.Inputs[len(p.Resolution.Inputs)-1]
	if _, address := ParseAddress(in.Resource); address || in.Kind != "data_source" || !strings.Contains(in.Resource, "upgrade ubx") {
		t.Errorf("%+v", in)
	}
	if in.IsDataSource() {
		t.Error("it counts as a data source here")
	}
	if err := VerifyDataSourceFreshness(t.Context(), nil, "", nil, p); err != nil {
		t.Error(err)
	}
}

// TestRenderGone_OneReading: nothing on the page says that something is
// destroyed without saying that nothing is.
func TestRenderGone_OneReading(t *testing.T) {
	page := string(mustRender(t, goneFixture()))
	for line := range strings.Lines(page) {
		if strings.Contains(line, "destroys = 1") && !strings.Contains(line, "Nothing is destroyed") {
			t.Errorf("%q", line)
		}
	}
	if !strings.Contains(page, "blast_radius.destroys = 1") || !strings.Contains(page, olderUbxNote) || strings.Contains(page, "only_if_gone") {
		t.Error(page)
	}
	// Whatever it doesn't explain is shown as it is.
	p := goneFixture()
	p.Resolution.Inputs[len(p.Resolution.Inputs)-1].Status = "x"
	if page := string(mustRender(t, p)); !strings.Contains(page, `.resource = "`+olderUbxNote+`"`) {
		t.Error(page)
	}
}
