package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// largeState is a state with many values, one text of so many characters of two
// bytes, and a number that no float64 holds.
func largeState(name string, text int) string {
	var rules []string
	for i := range 2_000 {
		rules = append(rules, fmt.Sprintf(`{"id":%d,"says":"%s"}`, i, strings.Repeat("r", 150)))
	}
	return fmt.Sprintf(`{"id":"%s","name":"%s","exact":12345678901234567890,"tags":{"a.b":"%s"},"tail":"the end","rules":[%s]}`,
		name, name, strings.Repeat("é", text), strings.Join(rules, ","))
}

// smallAnswer calls a tool and checks that what the agent gets is not too long, as
// text and as structured content.
func smallAnswer(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	res := callTool(t, session, tool, args)
	text := toolTextContent(t, res)
	if res.IsError {
		t.Fatalf("%s %v: %s", tool, args, text)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	// The client has decoded it, and encodes < and > in another way.
	if len(text) > maxAnswer || len(structured) > maxAnswer+maxAnswer/10 {
		t.Errorf("%s %v: %d bytes of text, %d structured", tool, args, len(text), len(structured))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func omittedOf(v any) (omittedJSON, bool) {
	m, _ := v.(map[string]any)
	in, ok := m[omittedKey]
	if !ok {
		return omittedJSON{}, false
	}
	b, _ := json.Marshal(in)
	var o omittedJSON
	return o, json.Unmarshal(b, &o) == nil
}

// askFor is an answer in full, of which a call gives what is at a place.
func askFor(t *testing.T, whole any) func(at placeInput) map[string]any {
	return func(at placeInput) map[string]any {
		t.Helper()
		raw, err := fitAnswer(whole, at, maxAnswer)
		if err != nil || len(raw) > maxAnswer {
			t.Fatalf("%+v: %d bytes, %v", at, len(raw), err)
		}
		var out map[string]any
		if err := decimal.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
}

// restOf puts together what an answer left out, with the calls that it names.
func restOf(t *testing.T, ask func(placeInput) map[string]any, at omittedJSON) any {
	t.Helper()
	calls := 0
	var get func(path, after string) any
	var fill func(v any) any
	fill = func(v any) any {
		if m, ok := omittedOf(v); ok && len(v.(map[string]any)) == 1 {
			return get(m.Path, m.After)
		}
		switch v := v.(type) {
		case []any:
			for i, e := range v {
				if m, ok := omittedOf(e); ok && m.After != "" {
					return append(v[:i], get(m.Path, m.After).([]any)...)
				}
				v[i] = fill(e)
			}
		case map[string]any:
			more, cut := omittedOf(v)
			delete(v, omittedKey)
			for k, e := range v {
				v[k] = fill(e)
			}
			if cut {
				for k, e := range get(more.Path, more.After).(map[string]any) {
					v[k] = e
				}
			}
		}
		return v
	}
	get = func(path, after string) any {
		if calls++; calls > 400 {
			t.Fatal("it does not end")
		}
		out := ask(placeInput{Path: path, After: after})
		if s, ok := out["value"].(string); ok {
			if more, ok := omittedOf(out); ok {
				return s + get(more.Path, more.After).(string)
			}
			return s
		}
		return fill(out["value"])
	}
	return get(at.Path, at.After)
}

// TestAnswer_AllOfItCanBeHad: what is small in a large answer is there, and what
// is left out is named where it was, so that calls with its path give all of it.
func TestAnswer_AllOfItCanBeHad(t *testing.T) {
	whole := stateJSON{Address: "payments.fake_widget.big", State: json.RawMessage(largeState("big", 60_000))}
	whole.Format = 1
	for i := range 3000 {
		whole.Resources = append(whole.Resources, statusResourceJSON{Address: addressToJSON(paymentsAddr("fake_widget", fmt.Sprintf("w%04d", i)))})
	}
	ask := askFor(t, whole)
	out := ask(placeInput{})
	if says, _ := out["shortened"].(string); !strings.Contains(says, omittedKey) {
		t.Errorf("shortened is %v", out["shortened"])
	}
	state := out["state"].(map[string]any)
	if state["id"] != "big" || state["tail"] != "the end" || fmt.Sprint(state["exact"]) != "12345678901234567890" {
		t.Errorf("what is small is left out, or not as it was: %v", state["exact"])
	}
	text, _ := omittedOf(state["tags"].(map[string]any)["a.b"])
	if text.Path != `state.tags["a.b"]` || !strings.HasPrefix(text.Begins, "ééé") {
		t.Errorf("%+v", text)
	}
	var want map[string]any
	if err := decimal.Unmarshal(whole.State, &want); err != nil {
		t.Fatal(err)
	}
	if got := restOf(t, ask, omittedJSON{Path: "state"}); !reflect.DeepEqual(got, any(want)) {
		t.Error("the parts don't make up the state")
	}
	if got := restOf(t, ask, omittedJSON{Path: "resources"}).([]any); len(got) != 3000 {
		t.Errorf("%d of 3000 resources", len(got))
	}
	for path, want := range map[string]string{"state.nope": `there is no "nope" at state. What is there: id, name, exact, tags`, "state.id.x": "nothing in what is at state.id", "state.rules.99999": "has 2000 elements"} {
		if _, err := fitAnswer(whole, placeInput{Path: path}, maxAnswer); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// largeStack serves a stack with 500 resources. many is the proposal that adopted
// them, after a few others.
func largeStack(t *testing.T) (h *changeHarness, many string) {
	t.Helper()
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	root := t.TempDir()
	l := core.Open(root)
	head := begun(t, l, "payments")
	accept := func(p *core.Proposal) string {
		done, err := core.Accept(l, named(t, l, p))
		if err != nil {
			t.Fatal(err)
		}
		return done.ID
	}
	for i := range 10 {
		head = accept(stackChange("payments", head, fmt.Sprintf("later%04d", i)))
	}
	p := stackChange("payments", head, "")
	p.Kind, p.Delta, p.BlastRadius = core.KindAdoption, core.Delta{}, core.BlastRadius{}
	for i := range 500 {
		name := fmt.Sprintf("w%03d", i)
		p.Delta.Creates = append(p.Delta.Creates, json.RawMessage(fmt.Sprintf(`{"stack":"payments","type":"fake_widget","name":"%s","state":{"name":"%s","says":"%s"}}`, name, name, strings.Repeat("e", 100))))
		p.Resolution.Inputs = append(p.Resolution.Inputs, core.ResolutionInput{Kind: "live_state", Resource: "payments.fake_widget." + name, ObservedHash: "sha256:01", Lookup: json.RawMessage(`{"name":"` + name + `"}`)})
	}
	many = accept(p)
	return serveLedger(t, root, "payments"), many
}

// TestAnswer_LargeStack: no tool that reads gives an agent more than it can take
// of a large stack. What is left out is named where it was, and can be had.
func TestAnswer_LargeStack(t *testing.T) {
	h, many := largeStack(t)
	stack := func(more map[string]any) map[string]any {
		args := map[string]any{"stack": "payments"}
		for k, v := range more {
			args[k] = v
		}
		return args
	}

	t.Run("stacks", func(t *testing.T) {
		all := smallAnswer(t, h.session, "stacks", map[string]any{})["stacks"].([]any)[0].(map[string]any)["resources"].([]any)
		if more, _ := omittedOf(all[len(all)-1]); len(all) != 500 && len(all)-1+more.Entries != 500 {
			t.Errorf("%d resources, and %+v", len(all), more)
		}
	})

	t.Run("state", func(t *testing.T) {
		out := smallAnswer(t, h.session, "state", stack(nil))
		all := out["resources"].([]any)
		if more, _ := omittedOf(all[len(all)-1]); len(all)-1+more.Entries != 500 || out["shortened"] == nil || out["summary"] == nil || out["settings"] == nil {
			t.Errorf("%d resources, %+v, %v", len(all), more, out["shortened"])
		}
	})

	t.Run("history", func(t *testing.T) {
		entries := smallAnswer(t, h.session, "history", stack(nil))["entries"].([]any)
		e := entries[0].(map[string]any)
		if omitted, _ := e["resources_omitted"].(float64); len(entries) != 12 || omitted == 0 || int(omitted)+len(e["resources"].([]any)) != 500 {
			t.Errorf("%d entries, %v resources omitted", len(entries), e["resources_omitted"])
		}
	})

	t.Run("why", func(t *testing.T) {
		smallAnswer(t, h.session, "why", stack(map[string]any{"subject": many}))
	})

	t.Run("scan", func(t *testing.T) {
		// The provider is not started: what a scan answers is made from this.
		out := &scanServedJSON{Format: 1, Stack: "payments", whole: true}
		for i := range 500 {
			r := scanServedResource{Address: fmt.Sprintf("payments.fake_widget.w%03d", i), Status: scanClean}
			if i%2 == 0 {
				r.Status = scanDrifted
				r.Diff = []scanServedChange{{Path: "x", Before: json.RawMessage(`"` + strings.Repeat("b", 100) + `"`), After: json.RawMessage(`"a"`)}}
			}
			if i == 10 {
				r.Diff[0].After = json.RawMessage(largeState("w", 50_000))
			}
			out.Resources = append(out.Resources, r)
			out.RecordedInClear = append(out.RecordedInClear, clearJSON{Address: r.Address, Path: "x", Proposal: many})
		}
		raw, err := fitAnswer(out, placeInput{}, maxAnswer)
		if err != nil || len(raw) > maxAnswer {
			t.Fatalf("%d bytes, %v", len(raw), err)
		}
		for _, want := range []string{"250 resources that came back clean", "more that are not simply clean did not fit: ", "as after", omittedKey, "Scan an address alone", "recorded_in_clear has "} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("no %q in %.900s", want, raw)
			}
		}
		one := &scanServedJSON{Format: 1, Stack: "payments", Resources: out.Resources[10:11]}
		if raw, err = fitAnswer(one, placeInput{}, maxAnswer); err != nil || len(raw) > maxAnswer || !strings.Contains(string(raw), `"path":"resources.0.diff.0.after`) {
			t.Errorf("%d bytes, %v: %.900s", len(raw), err, raw)
		}
	})
}

// TestAnswer_LargePlan: render is all there or not at all, because it is what a
// person approves. The page has all of it.
func TestAnswer_LargePlan(t *testing.T) {
	h := newChangeHarness(t)
	var resources []any
	for i := range 60 {
		resources = append(resources, map[string]any{"type": "fake_widget", "name": fmt.Sprintf("p%03d", i), "op": "create", "config": map[string]any{"name": strings.Repeat("n", 700)}})
	}
	out := smallAnswer(t, h.session, "plan", planArgs("payments", map[string]any{"intent": map[string]any{"summary": "many"}, "resources": resources}))
	says, _ := out["render_omitted"].(string)
	if out["render"] != "" || !strings.Contains(says, "The page at approval_url has all of it") || !strings.Contains(out["next"].(string), "apply") {
		t.Errorf("%.900v", out)
	}
	if l := out["resources"].([]any); len(l) != 60 || l[0] != "create payments.fake_widget.p000" || !strings.Contains(says, "resources has 60 of the 60") {
		t.Errorf("%v: %s", l, says)
	}
	if _, page := getPage(t, out["approval_url"].(string)); !strings.Contains(page, "p059") {
		t.Error("the page does not have all of it")
	}

	p := planJSON{Format: 1, Next: "do this " + strings.Repeat("and that ", 10_000) + "at last", Render: strings.Repeat("r", 200_000)}
	for i := range 500 {
		p.sets = append(p.sets, proposalTarget{paymentsAddr("fake_widget", fmt.Sprintf("w%03d", i)), "create"})
		p.UnappliedChanges = append(p.UnappliedChanges, core.UnappliedChange{Address: strings.Repeat("a", 100), ProposalID: strings.Repeat("0", 64)})
	}
	raw, err := fitAnswer(p, placeInput{}, maxAnswer)
	if err != nil || len(raw) > maxAnswer {
		t.Fatalf("%d bytes, %v", len(raw), err)
	}
	var short planJSON
	if err := json.Unmarshal(raw, &short); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(short.Next, "at last") || !strings.Contains(short.Next, "left out here") {
		t.Errorf("next is %.300s", short.Next)
	}
	if n := len(short.Resources); n == 0 || n == 500 || !strings.Contains(short.RenderOmitted, fmt.Sprintf("resources has %d of the 500", n)) || len(short.UnappliedChanges)+short.UnappliedOmitted != 500 {
		t.Errorf("%d resources, %d and %d unapplied: %s", n, len(short.UnappliedChanges), short.UnappliedOmitted, short.RenderOmitted)
	}
}

// TestAnswer_LongHistory: of 1,000 entries, each is in one of the pages, although
// fewer fit in each than were asked for.
func TestAnswer_LongHistory(t *testing.T) {
	var all []historyEntryJSON
	for i := range 1000 {
		e := historyEntryJSON{ID: fmt.Sprintf("%064d", i), Kind: "change", Summary: strings.Repeat("s", 100), Accepted: true}
		for j := range i % 7 {
			e.Resources = append(e.Resources, historyResourceJSON{Address: fmt.Sprintf("payments.fake_widget.w%d", j), Op: "create", Outcome: "failed", Error: strings.Repeat("e", 300)})
		}
		all = append(all, e)
	}
	seen, pages := 0, 0
	for ; seen < len(all); pages++ {
		page := all[seen:min(seen+500, len(all))]
		raw, err := fitAnswer(&historyJSON{Format: 1, Total: 1000, Entries: page, Truncated: seen+500 < len(all)}, placeInput{}, maxAnswer)
		if err != nil || len(raw) > maxAnswer {
			t.Fatalf("%d bytes, %v", len(raw), err)
		}
		var out historyJSON
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		n := len(out.Entries)
		if n == 0 || out.Truncated != (seen+n < len(all)) || n < len(page) && !strings.Contains(out.Shortened, fmt.Sprintf("Only %d of the %d entries", n, len(page))) {
			t.Fatalf("%d entries after %d, truncated %t: %s", n, seen, out.Truncated, out.Shortened)
		}
		for i, e := range out.Entries {
			if want := page[i]; e.ID != want.ID || len(e.Resources)+e.ResourcesOmitted != len(want.Resources) {
				t.Fatalf("entry %d is %+v", seen+i, e)
			}
		}
		seen += n
	}
	if pages > 20 {
		t.Errorf("%d pages", pages)
	}
}

// TestAnswer_LargeState: nor does one resource with a state of 5 MB, in state, in
// why or in scan.
func TestAnswer_LargeState(t *testing.T) {
	state := json.RawMessage(largeState("big", 2_400_000))
	const addr = "payments.fake_widget.big"
	change := whyServedChange{Address: addr, Op: "create", Outcome: "applied", Attributes: []whyServedAttrChange{{Path: "policy", After: state}}}
	attributes := []whyServedAttribute{{Path: "policy", Value: state}}
	for name, c := range map[string]struct {
		answer any
		want   string
	}{
		"state":           {stateJSON{statusJSON: statusJSON{Format: 1}, Address: addr, State: state}, `"path":"state.tags[\"a.b\"]"`},
		"why, address":    {&whyServedJSON{Format: 1, Verdict: "approved", Records: []whyServedRecord{{Changes: []whyServedChange{change}}}, Attributes: attributes}, `"attributes_omitted":1`},
		"why, one change": {&whyServedJSON{Format: 1, Verdict: "approved", oneResource: true, Records: []whyServedRecord{{Changes: []whyServedChange{change}}}}, `"path":"records.0.changes.0.attributes.0.after`},
		"scan":            {&scanServedJSON{Format: 1, Resources: []scanServedResource{{Address: addr, Status: scanUnmanaged, State: state}}}, `"path":"resources.0.state.rules"`},
	} {
		raw, err := fitAnswer(c.answer, placeInput{}, maxAnswer)
		if err != nil || len(raw) > maxAnswer || len(raw) < maxAnswer/20 {
			t.Fatalf("%s: %d bytes, %v", name, len(raw), err)
		}
		for _, want := range []string{c.want, `"shortened":"This answer was too long. `} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s: no %s in %.1500s", name, want, raw)
			}
		}
	}
}

// TestAnswer_Apply: an apply that happened is answered, however much there is to
// say. What failed is there before what was applied.
func TestAnswer_Apply(t *testing.T) {
	rec := &core.ApplyRecord{}
	for i := range 500 {
		state := core.ResourceApplied
		ra := &core.ResourceApply{Address: paymentsAddr("fake_widget", fmt.Sprintf("w%03d", i)), ProviderResult: json.RawMessage(`{"id":"` + strings.Repeat("i", 300) + `"}`)}
		if i == 400 {
			state = core.ResourceFailed
			ra.Errors = []core.ErrorRecord{{Message: "it is " + strings.Repeat("very ", 20_000) + "wrong"}}
		}
		ra.Transitions = []core.Transition{{State: state, At: "2026-12-20T00:01:01Z"}}
		rec.Resources = append(rec.Resources, ra)
	}
	raw, err := fitAnswer(applyJSON{Format: 1, ApplyRecord: rec}, placeInput{}, maxAnswer)
	if err != nil || len(raw) > maxAnswer {
		t.Fatalf("%d bytes, %v", len(raw), err)
	}
	for _, want := range []string{"state has it", "499 entries of resources that were applied", "w400", "it is very", "call why with this proposal_hash as subject"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no %q in %.900s", want, raw)
		}
	}
	if len(rec.Resources) != 500 || rec.Resources[0].ProviderResult == nil {
		t.Error("the record itself was changed")
	}

	if raw, err = fitAnswer(applyJSON{Format: 1, ApplyRecord: rec}, placeInput{}, 100); err != nil || !strings.Contains(string(raw), "The tool did what was asked") {
		t.Errorf("%v: %.600s", err, raw)
	}

	rec.Resources = rec.Resources[:80]
	if raw, err = fitAnswer(applyJSON{Format: 1, ApplyRecord: rec}, placeInput{}, 36_000); err != nil || strings.Contains(string(raw), "provider_result\":") || !strings.Contains(string(raw), "w079") {
		t.Errorf("%v: %.600s", err, raw)
	}
}

// TestAnswer_SmallIsAsItWas: what fits is not touched.
func TestAnswer_SmallIsAsItWas(t *testing.T) {
	in := stacksJSON{Format: 1, Stacks: []stackEntryJSON{{Name: "payments", Resources: []string{"<a>"}}}}
	want, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fitAnswer(in, placeInput{}, len(want)); err != nil || string(got) != string(want) {
		t.Errorf("%s, %v, want %s", got, err, want)
	}
	if _, err := fitAnswer(in, placeInput{After: "1"}, maxAnswer); err == nil {
		t.Error("after without a path is taken")
	}
}

// TestAnswer_Split: JSON comes apart where it should, whatever is in its texts.
func TestAnswer_Split(t *testing.T) {
	for _, in := range []string{`{}`, `[]`, `[1]`, `[""]`, `{"":""}`, `[true,null,-1.5e9,"a"]`, `{"a\"b":"\\","c,}":[{"d":"]}"},[]],"é\\\"":{"x":{"y":[1,2]}},"last":0}`, `["\\\\","\"",{"k":"\u003c,"}]`} {
		o, err := splitJSON(json.RawMessage(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := string(o.join()); got != in {
			t.Errorf("%s, want %s", got, in)
		}
		for _, v := range o.vals {
			if !json.Valid(v) {
				t.Errorf("%s has %s in it", in, v)
			}
		}
		if n := o.size(); n < len(in) || n > len(in)+1 {
			t.Errorf("%s: size %d, want %d", in, n, len(in))
		}
	}
}

// TestAnswer_Errors: an error is not longer than an answer, and keeps its end,
// where most of them say what to do.
func TestAnswer_Errors(t *testing.T) {
	long := shortText("It failed: "+strings.Repeat("reason é ", 20_000)+"Call plan again.", maxAnswer)
	if len(long) > maxAnswer || !strings.HasPrefix(long, "It failed: reason") || !strings.HasSuffix(long, "Call plan again.") || !strings.Contains(long, "characters are left out here") {
		t.Errorf("%d bytes: %.100s", len(long), long)
	}
	if err := errors.New("short"); shortText(err.Error(), maxAnswer) != "short" {
		t.Error("a short one is changed")
	}
}

// TestAnswer_OmittedIsNoValue: a plan with what stands for the rest of a value is
// refused.
func TestAnswer_OmittedIsNoValue(t *testing.T) {
	h := newChangeHarness(t)
	args := planArgs("payments", map[string]any{"intent": map[string]any{"summary": "s"}, "resources": []any{
		map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "b", "tags": map[string]any{omittedKey: map[string]any{"bytes": 5}}}}}})
	if msg := callToolError(t, h.session, "plan", args); !strings.Contains(msg, "change.resources.0.config.tags has $omitted in it. That is no value") {
		t.Error(msg)
	}
}

// TestAnswer_ScanGoesOn: a scan of the whole stack goes on behind an address.
func TestAnswer_ScanGoesOn(t *testing.T) {
	h := newChangeHarness(t)
	var out scanServedJSON
	callToolJSON(t, h.session, "scan", map[string]any{"stack": "payments"}, &out)
	if len(out.Resources) != 1 {
		t.Fatalf("%+v", out.Resources)
	}
	last := out.Resources[0].Address
	callToolJSON(t, h.session, "scan", map[string]any{"stack": "payments", "after": last}, &out)
	if len(out.Resources) != 0 {
		t.Errorf("%+v", out.Resources)
	}
	for _, args := range []map[string]any{{"path": "x"}, {"after": "nope"}} {
		args["stack"] = "payments"
		callToolError(t, h.session, "scan", args)
	}
}
