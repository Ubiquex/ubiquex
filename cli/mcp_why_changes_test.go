package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// What why says a proposal changed (UBI-337).

// changesText writes a record's changes one per line, attributes in the
// order returned: "op address outcome path:before>after ...". A value that
// was not recorded is "-".
func changesText(rec whyServedRecord) string {
	val := func(raw json.RawMessage) string {
		if raw == nil {
			return "-"
		}
		return string(raw)
	}
	var lines []string
	for _, c := range rec.Changes {
		line := c.Op + " " + c.Address + " " + c.Outcome
		for _, a := range c.Attributes {
			line += " " + a.Path + ":" + val(a.Before) + ">" + val(a.After)
		}
		if c.AttributesOmitted != 0 {
			line += fmt.Sprintf(" omitted:%d", c.AttributesOmitted)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func wantChanges(t *testing.T, what string, rec whyServedRecord, want ...string) {
	t.Helper()
	if got := changesText(rec); got != strings.Join(want, "\n") {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, strings.Join(want, "\n"))
	}
}

// appendDelta accepts a proposal of payments with this delta. Not applied.
func appendDelta(t *testing.T, root string, kind core.ProposalKind, d core.Delta) string {
	t.Helper()
	p := stackChange("payments", ledgerHead(t, root), "unused")
	p.Kind, p.Delta, p.BlastRadius = kind, d, core.BlastRadius{}
	if kind == core.KindChange {
		p.BlastRadius = core.BlastRadius{Creates: int64(len(d.Creates)), Modifies: int64(len(d.Modifies)), Destroys: int64(len(d.Destroys))}
	}
	for _, m := range d.Modifies {
		p.Resolution.Inputs = append(p.Resolution.Inputs, core.ResolutionInput{Kind: "live_state", Resource: m.Target.String(), ObservedHash: "sha256:01"})
	}
	if kind == core.KindAdoption {
		p.Resolution.Inputs = []core.ResolutionInput{{Kind: "live_state", Resource: "payments.fake_widget.a", ObservedHash: "sha256:01"}}
	}
	for _, d := range d.Destroys {
		p.Resolution.Inputs = append(p.Resolution.Inputs, core.ResolutionInput{Kind: "destroy_target", Resource: d.Address.String(), ObservedHash: "sha256:01", Lookup: json.RawMessage(`{"id":"b"}`)})
	}
	if _, err := core.Accept(core.Open(root), p); err != nil {
		t.Fatal(err)
	}
	return ledgerHead(t, root)
}

func widgetNode(name, config string) json.RawMessage {
	return json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"` + name + `","config":` + config + `}`)
}

// recordApply records one apply attempt of id that left each widget in the
// given state. With no outcome the attempt is left unsealed, as a crash
// would leave it.
func recordApply(t *testing.T, root, id, outcome string, states map[string]core.ResourceState) {
	t.Helper()
	l := core.Open(root)
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c"} {
		st, ok := states[name]
		if !ok {
			continue
		}
		steps := []core.Transition{{State: core.ResourcePending, At: "2026-12-20T00:01:00Z"}}
		if st != core.ResourceInFlight {
			steps = append(steps, core.Transition{State: core.ResourceInFlight, At: "2026-12-20T00:01:00Z"})
		}
		rec.Resources = append(rec.Resources, &core.ResourceApply{
			Address:        paymentsAddr("fake_widget", name),
			Transitions:    append(steps, core.Transition{State: st, At: "2026-12-20T00:01:01Z"}),
			ProviderResult: json.RawMessage(`{"id":"` + name + `","name":"` + name + `"}`),
		})
	}
	if outcome == "" {
		if err := l.SaveApplyProgress(rec); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := l.SealApply(rec, core.ApplySummary{Outcome: outcome, StartedAt: "2026-12-20T00:01:00Z", FinishedAt: "2026-12-20T00:01:01Z"}); err != nil {
		t.Fatal(err)
	}
}

// TestMCPWhy_ChangesCreateModifyDestroy ships a create, a modify and a
// destroy through the fake provider and asks for each, by address and by
// proposal id. The name the create set is replaced by the modify, so it is
// no longer a current attribute anywhere: the case UBI-311 lost.
func TestMCPWhy_ChangesCreateModifyDestroy(t *testing.T) {
	root := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	addr := seedShippedWidget(t, root, "payments", "w")
	created := ledgerHead(t, root)
	modified := resolveAcceptShip(t, t.TempDir(), root, env, `{
  "schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
  "intent": {"summary": "rename w"},
  "resources": [{"type": "fake_widget", "name": "w", "op": "modify", "config": {"name": "second-name"}}],
  "destroys": []
}`, "rename")
	h := serveLedger(t, root, "payments")

	create := `create ` + addr + ` applied name:->"w-widget"`
	modify := `modify ` + addr + ` applied name:"w-widget">"second-name"`
	w := h.why(t, map[string]any{"subject": addr})
	if len(w.Records) != 2 {
		t.Fatalf("records: %+v", w.Records)
	}
	wantChanges(t, "the modify", w.Records[0], modify)
	wantChanges(t, "the create", w.Records[1], create)
	for _, a := range w.Attributes {
		if string(a.Value) == `"w-widget"` {
			t.Fatalf("the replaced value is still current, so this test shows nothing: %+v", a)
		}
	}
	for id, want := range map[string]string{created: create, modified: modify} {
		w := h.why(t, map[string]any{"subject": id})
		wantChanges(t, "by proposal id", w.Records[0], want)
		if w.Records[0].OtherResources != nil {
			t.Errorf("other_resources is set for a proposal id, whose record holds every resource: %d", *w.Records[0].OtherResources)
		}
	}

	out, err := runUbx(t, env, "terminate", addr, "--provider", fakeProviderBinary, "--ledger-dir", root)
	if err != nil {
		t.Fatalf("terminate: %v\n%s", err, out)
	}
	if out, err := runUbx(t, env, "ship", mustExtractPlanHash(t, root, out), "--provider", fakeProviderBinary, "--ledger-dir", root, "--confirm-destroys", "--yes"); err != nil {
		t.Fatalf("ship destroy: %v\n%s", err, out)
	}
	w = h.why(t, map[string]any{"subject": addr})
	d := w.Records[0].Changes
	if len(d) != 1 || d[0].Op != changeOpDestroy || d[0].Outcome != "applied" {
		t.Fatalf("the destroy: %s", changesText(w.Records[0]))
	}
	was := map[string]string{}
	for _, a := range d[0].Attributes {
		if a.After != nil {
			t.Errorf("a destroy gives %s a value after: %s", a.Path, a.After)
		}
		was[a.Path] = string(a.Before)
	}
	if was["name"] != `"second-name"` || was["id"] == "" {
		t.Errorf("the destroy does not hold everything the resource had: %v", was)
	}
}

// TestMCPWhy_UnappliedChangesSaySo: a change is applied only if the apply
// record says that resource was. The proposal's own outcome is not enough:
// a partial apply leaves one resource changed and another not.
func TestMCPWhy_UnappliedChangesSaySo(t *testing.T) {
	root := t.TempDir()
	b := paymentsAddr("fake_widget", "b")
	adopt(t, root, b, `{"id":"b","name":"old"}`, `{"id":"b"}`)
	id := appendDelta(t, root, core.KindChange, core.Delta{
		Creates:  []json.RawMessage{widgetNode("a", `{"name":"a"}`), widgetNode("c", `{"name":"c"}`)},
		Modifies: []core.Modification{{Target: b, Before: map[string]json.RawMessage{"name": json.RawMessage(`"old"`)}, After: map[string]json.RawMessage{"name": json.RawMessage(`"b"`)}}},
	})
	h := serveLedger(t, root, "payments")
	check := func(what, applied string, a, b, c string) {
		t.Helper()
		rec := h.why(t, map[string]any{"subject": id}).Records[0]
		wantChanges(t, what, rec, `create payments.fake_widget.a `+a+` name:->"a"`, `create payments.fake_widget.c `+c+` name:->"c"`, `modify payments.fake_widget.b `+b+` name:"old">"b"`)
		got := ""
		if rec.Applied != nil {
			got = rec.Applied.Outcome
		}
		if got != applied {
			t.Errorf("%s: applied is %q, want %q", what, got, applied)
		}
		rec = h.why(t, map[string]any{"subject": "payments.fake_widget.b"}).Records[0]
		wantChanges(t, what+", by address", rec, `modify payments.fake_widget.b `+b+` name:"old">"b"`)

		// A create is listed under its address once it has been applied.
		args := map[string]any{"stack": "payments", "subject": "payments.fake_widget.c"}
		if c == "applied" {
			wantChanges(t, what+", the create by address", h.why(t, args).Records[0], `create payments.fake_widget.c applied name:->"c"`)
		} else if msg := callToolError(t, h.session, "why", args); !strings.Contains(msg, "payments.fake_widget.c is not known to have been created") || !strings.Contains(msg, "Proposal "+id+" creates it, and that create has not taken effect: its outcome is "+c+" (") {
			t.Errorf("%s: why on a create that was not applied: %s", what, msg)
		}
	}

	check("approved only", "", outcomeNotApplied, outcomeNotApplied, outcomeNotApplied)
	recordApply(t, root, id, "partially_applied", map[string]core.ResourceState{"a": core.ResourceApplied, "b": core.ResourceFailed})
	check("a partial apply", "partially_applied", "applied", "failed", outcomeNotApplied)
	recordApply(t, root, id, "", map[string]core.ResourceState{"b": core.ResourceInFlight})
	check("a second attempt that never finished", outcomeUnfinished, "applied", outcomeUnfinished, outcomeNotApplied)
	recordApply(t, root, id, "applied", map[string]core.ResourceState{"b": core.ResourceApplied, "c": core.ResourceApplied})
	check("a third that finished the rest", "applied", "applied", "applied", "applied")
}

// TestMCPWhy_CreateThatNeverHappened: why on an address refuses, and
// names the newest proposal that creates it, with what became of it
// (UBI-336). The wording for an address no proposal names stays.
func TestMCPWhy_CreateThatNeverHappened(t *testing.T) {
	root := t.TempDir()
	creates := func(name string) string {
		return appendDelta(t, root, core.KindChange, core.Delta{Creates: []json.RawMessage{widgetNode(name, `{"name":"`+name+`"}`)}})
	}
	h := serveLedger(t, root, "payments")
	ask := func(name string) string {
		t.Helper()
		return callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": "payments.fake_widget." + name})
	}
	const unknown = "no proposal in stack payments touches payments.fake_widget.%s. The stacks tool lists the addresses it holds"

	first := creates("a")
	want := func(what, msg string, parts ...string) {
		t.Helper()
		for _, p := range append(parts, "no verdict") {
			if !strings.Contains(msg, p) {
				t.Errorf("%s: want %q in: %s", what, p, msg)
			}
		}
		if strings.Contains(msg, "touches") {
			t.Errorf("%s: says nothing touches it: %s", what, msg)
		}
	}
	want("approved only", ask("a"), "Proposal "+first+" creates it", "outcome is not_applied")
	recordApply(t, root, first, "failed", map[string]core.ResourceState{"a": core.ResourceFailed})
	want("failed", ask("a"), "Proposal "+first+" creates it", "outcome is failed")

	second := creates("a")
	msg := ask("a")
	want("a second one", msg, "2 proposals create it", "The newest is "+second, "outcome is not_applied")
	if strings.Contains(msg, first) {
		t.Errorf("names the older one too: %s", msg)
	}
	recordApply(t, root, second, "", map[string]core.ResourceState{"a": core.ResourceInFlight})
	want("a second one, interrupted", ask("a"), "The newest is "+second, "outcome is unfinished")
	if w := h.why(t, map[string]any{"subject": second}); len(w.Records) != 1 {
		t.Errorf("why on the id it gave: %+v", w)
	}

	if msg := ask("nothing"); !strings.Contains(msg, fmt.Sprintf(unknown, "nothing")) {
		t.Errorf("an address no proposal names: %s", msg)
	}

	recordApply(t, root, second, "applied", map[string]core.ResourceState{"a": core.ResourceApplied})
	if w := h.why(t, map[string]any{"subject": "payments.fake_widget.a"}); len(w.Records) != 1 || w.Records[0].Proposal != second {
		t.Errorf("once applied: %+v", w.Records)
	}
}

// TestNeverCreated_OnlyTheNamedStacksProposals: MCP refuses a ledger that
// holds two stacks (ADR 0011), so the filter is tested directly. A
// proposal of another stack that creates the address is not mentioned.
func TestNeverCreated_OnlyTheNamedStacksProposals(t *testing.T) {
	root := t.TempDir()
	p := stackChange("billing", "", "x")
	p.Delta.Creates = []json.RawMessage{widgetNode("a", `{"name":"a"}`)}
	acceptedUnchecked(t, core.Open(root), p)
	for stack, want := range map[string]bool{"payments": false, "billing": true} {
		err := neverCreated(core.Open(root), &servedStack{Name: stack}, paymentsAddr("fake_widget", "a"))
		if (err != nil) != want {
			t.Errorf("as %s: %v", stack, err)
		}
	}
}

// TestMCPWhy_ApprovedOnThePageIsNotApplied is the same through the gate: a
// human approved, and nobody has called apply.
func TestMCPWhy_ApprovedOnThePageIsNotApplied(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	if w := h.why(t, map[string]any{"subject": p.ProposalHash}); w.Verdict != verdictPending || len(w.Records) != 0 {
		t.Fatalf("a pending plan: %+v", w)
	}
	h.approve(t, p.ApprovalURL)
	w := h.why(t, map[string]any{"subject": p.ProposalHash})
	if w.Verdict != verdictApproved || w.Records[0].Applied != nil {
		t.Fatalf("approved, not applied: %+v", w)
	}
	wantChanges(t, "approved, not applied", w.Records[0], `create payments.fake_widget.b not_applied name:->"widget-b"`)
}

// TestMCPWhy_AddressHoldsOnlyItsOwnChanges: for an address, that
// resource's changes and a count of the rest; for a proposal id, all of
// them; for a proposal id with an address, that one.
func TestMCPWhy_AddressHoldsOnlyItsOwnChanges(t *testing.T) {
	root := t.TempDir()
	a, b := paymentsAddr("fake_widget", "a"), paymentsAddr("fake_widget", "b")
	adopt(t, root, a, `{"id":"a","name":"a"}`, `{"id":"a"}`)
	adopt(t, root, b, `{"id":"b","name":"b"}`, `{"id":"b"}`)
	id := appendDelta(t, root, core.KindChange, core.Delta{
		Creates:  []json.RawMessage{widgetNode("c", `{"name":"c"}`)},
		Modifies: []core.Modification{{Target: a, Before: map[string]json.RawMessage{"name": json.RawMessage(`"a"`)}, After: map[string]json.RawMessage{"name": json.RawMessage(`"a2"`)}}},
		Destroys: []core.DestroyEntry{{Address: b, State: json.RawMessage(`{"id":"b","name":"b"}`)}},
	})
	h := serveLedger(t, root, "payments")
	create := `create payments.fake_widget.c not_applied name:->"c"`
	modify := `modify payments.fake_widget.a not_applied name:"a">"a2"`
	destroy := `destroy payments.fake_widget.b not_applied id:"b">- name:"b">-`

	wantChanges(t, "the proposal", h.why(t, map[string]any{"subject": id}).Records[0], create, modify, destroy)
	for addr, want := range map[string]string{"payments.fake_widget.a": modify, "payments.fake_widget.b": destroy, "payments.fake_widget.c": create} {
		calls := map[string]map[string]any{"the proposal and the address": {"subject": id, "address": addr}}
		if want != create { // not applied, so not listed under its address
			calls["the address"] = map[string]any{"subject": addr}
		}
		for what, args := range calls {
			rec := h.why(t, args).Records[0]
			wantChanges(t, what, rec, want)
			if rec.OtherResources == nil || *rec.OtherResources != 2 {
				t.Errorf("%s %s: other_resources is %v, want 2", what, addr, rec.OtherResources)
			}
		}
	}
	// The adoption touched a alone, and says so rather than saying nothing.
	recs := h.why(t, map[string]any{"subject": "payments.fake_widget.a"}).Records
	if n := recs[1].OtherResources; n == nil || *n != 0 {
		t.Errorf("the adoption's other_resources is %v, want 0", n)
	}

	for want, args := range map[string]map[string]any{
		"changes nothing on payments.fake_widget.z": {"stack": "payments", "subject": id, "address": "payments.fake_widget.z"},
		"already a resource address":                {"stack": "payments", "subject": "payments.fake_widget.a", "address": "payments.fake_widget.a"},
		"is not of the form":                        {"stack": "payments", "subject": id, "address": "a"},
	} {
		if msg := callToolError(t, h.session, "why", args); !strings.Contains(msg, want) {
			t.Errorf("why %v: %q, want it to say %q", args, msg, want)
		}
	}
}

// TestMCPWhy_ChangesAreAsRecorded: values come back as the ledger holds
// them. A fingerprint stays one, a value recorded in the clear is not
// hidden, a large integer is not rounded, a recorded null is not a missing
// value, and a reference stays whole. An adoption and adopted drift are
// recorded, not applied.
func TestMCPWhy_ChangesAreAsRecorded(t *testing.T) {
	root := t.TempDir()
	a := paymentsAddr("fake_widget", "a")
	finger := func(s string) string { return `{"$redacted":{"sha256":"` + strings.Repeat(s, 32) + `"}}` }
	appendDelta(t, root, core.KindAdoption, core.Delta{Creates: []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"a","state":` +
		`{"id":"a","serial":9007199254740993,"secret":` + finger("11") + `,"old_secret":"hunter2","tags":{"env":"prod"},"ports":[1,2]}}`)}})
	raw := func(kv ...string) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = json.RawMessage(kv[i+1])
		}
		return m
	}
	appendDelta(t, root, core.KindDriftAdopt, core.Delta{Modifies: []core.Modification{{Target: a,
		Before: raw("secret", finger("11"), "tags.env", `"prod"`, "serial", "9007199254740993"),
		After:  raw("secret", finger("22"), "tags.env", `null`, "note", `"new"`)}}})
	created := appendDelta(t, root, core.KindChange, core.Delta{Creates: []json.RawMessage{
		widgetNode("b", `{"name":"b","peer":{"$computed":{"from":"payments.fake_widget.c.id"}},"labels":{}}`), widgetNode("c", `{"name":"c"}`)}})
	h := serveLedger(t, root, "payments")

	w := h.why(t, map[string]any{"subject": a.String()})
	wantChanges(t, "adopted drift", w.Records[0], `modify payments.fake_widget.a recorded note:->"new" secret:`+finger("11")+`>`+finger("22")+` serial:9007199254740993>- tags.env:"prod">null`)
	wantChanges(t, "an adoption", w.Records[1], `create payments.fake_widget.a recorded id:->"a" old_secret:->"hunter2" ports:->[1,2] secret:->`+finger("11")+` serial:->9007199254740993 tags.env:->"prod"`)

	// state gives the same clear value, so why hides nothing state shows.
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": a.String()}, &st)
	if !strings.Contains(string(st.State), "hunter2") {
		t.Errorf("state does not return the value recorded in the clear: %s", st.State)
	}

	w = h.why(t, map[string]any{"subject": created, "address": "payments.fake_widget.b"})
	wantChanges(t, "a reference", w.Records[0], `create payments.fake_widget.b not_applied labels:->{} name:->"b" peer:->{"$computed":{"from":"payments.fake_widget.c.id"}}`)
}

// TestMCPWhy_OmittedValuesAreCounted: a change whose values do not fit
// keeps its address, op and outcome and says how many attributes are
// missing, and asking for that one resource returns them.
func TestMCPWhy_OmittedValuesAreCounted(t *testing.T) {
	root := t.TempDir()
	big := strings.Repeat("x", whyMaxValueBytes)
	id := appendDelta(t, root, core.KindChange, core.Delta{Creates: []json.RawMessage{
		widgetNode("a", `{"name":"a","policy":"`+big+`"}`), widgetNode("b", `{"name":"b"}`)}})
	h := serveLedger(t, root, "payments")
	recordApply(t, root, id, "applied", map[string]core.ResourceState{"a": core.ResourceApplied, "b": core.ResourceApplied})
	for _, args := range []map[string]any{{"subject": id}, {"subject": "payments.fake_widget.a"}} {
		rec := h.why(t, args).Records[0]
		want := []string{`create payments.fake_widget.a applied omitted:2`}
		if args["subject"] == id {
			want = append(want, `create payments.fake_widget.b applied name:->"b"`)
		}
		wantChanges(t, "too long", rec, want...)
	}
	rec := h.why(t, map[string]any{"subject": id, "address": "payments.fake_widget.a"}).Records[0]
	wantChanges(t, "one resource", rec, `create payments.fake_widget.a applied name:->"a" policy:->"`+big+`"`)
}

// TestMCPWhy_OmittedRecordsAreNamed: a long history returns its newest
// records and the ones set_by points to, with every index still right and
// the verdict unchanged, and names the rest by an id why accepts.
func TestMCPWhy_OmittedRecordsAreNamed(t *testing.T) {
	root := t.TempDir()
	a := paymentsAddr("fake_widget", "a")
	adopt(t, root, a, `{"id":"a","size":0}`, `{"id":"a"}`)
	ids := []string{ledgerHead(t, root)}
	size := func(n int) map[string]json.RawMessage {
		return map[string]json.RawMessage{"size": json.RawMessage(fmt.Sprint(n))}
	}
	const drifts = whyMaxRecords + 5
	for n := 1; n <= drifts; n++ {
		ids = append(ids, appendDelta(t, root, core.KindDriftAdopt, core.Delta{Modifies: []core.Modification{{Target: a, Before: size(n - 1), After: size(n)}}}))
	}
	h := serveLedger(t, root, "payments")

	w := h.why(t, map[string]any{"subject": a.String()})
	if len(w.Records) != whyMaxRecords+1 || w.Records[0].Proposal != ids[drifts] || w.Records[whyMaxRecords].Proposal != ids[0] {
		t.Fatalf("%d records, want the newest %d and the adoption that set id", len(w.Records), whyMaxRecords)
	}
	var want []string
	for n := drifts - whyMaxRecords; n >= 1; n-- {
		want = append(want, ids[n][:omittedIDLen])
	}
	if strings.Join(w.RecordsOmitted, " ") != strings.Join(want, " ") {
		t.Errorf("records_omitted = %v, want %v", w.RecordsOmitted, want)
	}
	for _, at := range w.Attributes {
		if by := map[string]string{"id": ids[0], "size": ids[drifts]}[at.Path]; at.SetBy == nil || w.Records[*at.SetBy].Proposal != by {
			t.Errorf("set_by for %s does not point to the record that set it: %+v", at.Path, at)
		}
	}
	if v, detail := verdictOfRecord(w.Records[0]); w.Verdict != v || w.VerdictWhy != detail {
		t.Errorf("verdict %s (%s), want the newest record's: %s (%s)", w.Verdict, w.VerdictWhy, v, detail)
	}
	rec := h.why(t, map[string]any{"subject": w.RecordsOmitted[0], "address": a.String()}).Records[0]
	wantChanges(t, "a record left out", rec, `modify payments.fake_widget.a recorded size:4>5`)

	// With exactly the limit nothing is left out, and nothing says so.
	short := &whyServedJSON{Records: w.Records[:whyMaxRecords]}
	if limitRecords(short, whyMaxRecords); len(short.Records) != whyMaxRecords || short.RecordsOmitted != nil {
		t.Errorf("at the limit: %d records, omitted %v", len(short.Records), short.RecordsOmitted)
	}
}

// TestMCPWhy_ADataSourceIsNotTheResource: a proposal that read a data
// source with the resource's address is not one of the resource's records,
// so its verdict is not the resource's either (UBI-339).
func TestMCPWhy_ADataSourceIsNotTheResource(t *testing.T) {
	root := t.TempDir()
	a := paymentsAddr("fake_widget", "a")
	adopt(t, root, a, `{"id":"a"}`, `{"id":"a"}`)
	adopted := ledgerHead(t, root)
	p := stackChange("payments", adopted, "b")
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "data_source", Resource: a.String(), ObservedHash: "sha256:01"}}
	if _, err := core.Accept(core.Open(root), p); err != nil {
		t.Fatal(err)
	}
	h := serveLedger(t, root, "payments")
	w := h.why(t, map[string]any{"subject": a.String()})
	if len(w.Records) != 1 || w.Records[0].Proposal != adopted {
		t.Errorf("records %+v, want the adoption %s alone", w.Records, adopted)
	}
}
