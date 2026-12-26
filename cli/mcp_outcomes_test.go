package cli

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// UBI-349: history, why and apply say what happened, and why it failed.

// attemptOn is one attempt that took a widget named a through states. A
// message is recorded as an error. unsealed leaves it without an end.
func attemptOn(n int64, unsealed bool, message string, states ...core.ResourceState) *core.ApplyRecord {
	ra := &core.ResourceApply{Address: paymentsAddr("fake_widget", "a")}
	for _, s := range states {
		ra.Transitions = append(ra.Transitions, core.Transition{State: s, At: "2026-12-20T00:01:00Z"})
	}
	if message != "" {
		ra.Errors = []core.ErrorRecord{{Message: message, Classification: core.ErrorTerminal}}
	}
	rec := &core.ApplyRecord{Attempt: n, Resources: []*core.ResourceApply{ra}}
	if !unsealed {
		rec.ID, rec.Summary = "sealed", &core.ApplySummary{Outcome: "failed"}
	}
	return rec
}

func TestChangeOutcome(t *testing.T) {
	const pending, inFlight, applied, failed, noAnswer, still = core.ResourcePending, core.ResourceInFlight, core.ResourceApplied, core.ResourceFailed, core.ResourceUnknownPostTimeout, core.ResourceStillUnknown
	refused := func(n int64) *core.ApplyRecord { return attemptOn(n, false, "not attempted: it changed", pending) }
	for _, tt := range []struct {
		name     string
		attempts []*core.ApplyRecord
		want     string
	}{
		{"no apply", nil, outcomeNotApplied},
		{"refused before anything was sent", []*core.ApplyRecord{refused(1)}, outcomeRefused},
		{"refused twice", []*core.ApplyRecord{refused(1), refused(2)}, outcomeRefused},
		{"refused, and the rest still running", []*core.ApplyRecord{attemptOn(1, true, "not attempted", pending)}, outcomeRefused},
		{"not reached yet", []*core.ApplyRecord{attemptOn(1, true, "", pending)}, outcomeUnfinished},
		{"interrupted while asking", []*core.ApplyRecord{attemptOn(1, true, "", pending, inFlight)}, outcomeUnfinished},
		{"an error with no answer about the change", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer)}, outcomeUnknown},
		{"found not to have landed", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer, failed)}, outcomeFailed},
		{"looked up and still not known", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer, still)}, outcomeUnknown},
		{"could not be sent", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, failed)}, outcomeRefused},
		{"found before it was sent that it could not be", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, failed)}, outcomeFailed},
		{"no answer, then a retry that could not look", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer), attemptOn(2, false, "boom", pending, still)}, outcomeUnknown},
		{"no answer, then a retry that found it had not landed", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer), attemptOn(2, false, "boom", pending, failed)}, outcomeFailed},
		{"applied", []*core.ApplyRecord{attemptOn(1, false, "", pending, inFlight, applied)}, outcomeApplied},
		{"applied after a refusal", []*core.ApplyRecord{refused(1), attemptOn(2, false, "", pending, inFlight, applied)}, outcomeApplied},
		// A refusal says nothing about a call that went out before it.
		{"interrupted, then refused", []*core.ApplyRecord{attemptOn(1, true, "", pending, inFlight), refused(2)}, outcomeUnknown},
		{"no answer, then refused", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer), refused(2)}, outcomeUnknown},
		{"no answer, then a retry cut short before it asked", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, noAnswer), attemptOn(2, true, "", pending), refused(3)}, outcomeUnknown},
		{"known to have failed, then refused", []*core.ApplyRecord{attemptOn(1, false, "boom", pending, inFlight, failed), refused(2)}, outcomeRefused},
	} {
		if got := changeOutcome(core.KindChange, tt.attempts, paymentsAddr("fake_widget", "a")); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
	if got := changeOutcome(core.KindAdoption, nil, paymentsAddr("fake_widget", "a")); got != outcomeRecorded {
		t.Errorf("an adoption: %s", got)
	}
}

func TestProposalOutcome(t *testing.T) {
	p := &core.Proposal{Kind: core.KindChange, Delta: core.Delta{Creates: []json.RawMessage{widgetNode("a", `{}`), widgetNode("b", `{}`)}}}
	attempt := func(unsealed bool, a, b core.ResourceState) []*core.ApplyRecord {
		rec := attemptOn(1, unsealed, "", a)
		if b != "" {
			rec.Resources = append(rec.Resources, &core.ResourceApply{Address: paymentsAddr("fake_widget", "b"), Transitions: []core.Transition{{State: b}}})
		}
		return []*core.ApplyRecord{rec}
	}
	for _, tt := range []struct {
		name     string
		attempts []*core.ApplyRecord
		want     string
	}{
		{"no apply", nil, outcomeNotApplied},
		{"both applied", attempt(false, core.ResourceApplied, core.ResourceApplied), outcomeApplied},
		{"one applied", attempt(false, core.ResourceApplied, core.ResourceFailed), outcomePartly},
		{"one applied, one refused", attempt(false, core.ResourceApplied, core.ResourcePending), outcomePartly},
		{"one failed, one refused", attempt(false, core.ResourceUnknownPostTimeout, core.ResourcePending), outcomeFailed},
		{"both refused", attempt(false, core.ResourcePending, core.ResourcePending), outcomeRefused},
		{"interrupted", attempt(true, core.ResourceApplied, ""), outcomeUnfinished},
	} {
		if got := proposalOutcome(p, tt.attempts); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestWordMeanings_CoverWhatIsRecorded: every state, read-back outcome,
// error class and attribution reason that core and core/executor can record
// is explained, or is on this list of words that need no explaining.
func TestWordMeanings_CoverWhatIsRecorded(t *testing.T) {
	plain := map[string]bool{"applied": true}
	recorded := map[string]string{}
	name := regexp.MustCompile(`^(Resource(Pending|InFlight|Applied|Failed|UnknownPostTimeout|StillUnknown)|Error(Retryable|Terminal)|Reason[A-Z]\w*|Outcome[A-Z]\w*)$`)
	readBack := regexp.MustCompile(`(?:reconcile|Outcome:)\w*\(?[^\n]*?"([a-z]+(?:_[a-z]+)*)"`)
	files, _ := filepath.Glob("../core/executor/*.go")
	more, _ := filepath.Glob("../core/*.go")
	for _, file := range append(files, more...) {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Values) != len(spec.Names) {
				return true
			}
			for i, id := range spec.Names {
				if lit, ok := spec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING && name.MatchString(id.Name) {
					v, _ := strconv.Unquote(lit.Value)
					recorded[v] = id.Name
				}
			}
			return true
		})
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(file, "executor") && !strings.HasSuffix(file, "progress.go") {
			for _, m := range readBack.FindAllStringSubmatch(string(src), -1) {
				recorded[m[1]] = file
			}
		}
	}
	for _, want := range []string{"unknown_post_timeout", "terminal", "not_logged", executor.OutcomePresentDrifted, "inconclusive", "destroyed"} {
		if recorded[want] == "" {
			t.Errorf("the search did not find %s: %v", want, recorded)
		}
	}
	for word, where := range recorded {
		if wordMeanings[word] == "" && !plain[word] {
			t.Errorf("%s (%s) has no meaning in wordMeanings", word, where)
		}
	}
}

// refusedDestroy is a stack where widget b was created, its destroy was
// approved, and ubx refused the destroy because b had changed by then.
func refusedDestroy(t *testing.T) (h *changeHarness, created, destroyed string) {
	t.Helper()
	h = newChangeHarness(t)
	created = h.planApproved(t, createWidgetB)
	if out := h.apply(t, created); out.Outcome != outcomeApplied {
		t.Fatalf("fixture: %+v", out)
	}
	destroyed = h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{widgetBAddr}})
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "owner=someone")
	if out := h.apply(t, destroyed); out.Outcome != outcomeRefused || out.Words[outcomeRefused] == "" || out.Words["present_drifted"] == "" || out.Words["pending"] == "" {
		t.Fatalf("a refused destroy: %+v", out)
	}
	return h, created, destroyed
}

// TestMCPHistory_SaysWhatHappened: what became of each entry, and why, in
// the one answer. The refused destroy cannot be taken for one that worked.
func TestMCPHistory_SaysWhatHappened(t *testing.T) {
	h, _, destroyed := refusedDestroy(t)
	waiting := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "add c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "c"}}}})

	out := h.history(t, map[string]any{"stack": "payments"})
	var got []string
	for _, e := range out.Entries {
		line := e.Outcome
		for _, r := range e.Resources {
			line += fmt.Sprintf(" / %s %s %s", r.Op, r.Address, r.Outcome)
			if worked := r.Outcome == outcomeApplied || r.Outcome == outcomeRecorded || r.Outcome == outcomeNotApplied; worked == (r.Error != "") {
				t.Errorf("%s %s with error %q", r.Outcome, r.Address, r.Error)
			}
		}
		got = append(got, line)
		if (e.ApplyFinishedAt != "") != (e.Outcome == outcomeApplied || e.Outcome == outcomeRefused) {
			t.Errorf("%s finished at %q", e.Outcome, e.ApplyFinishedAt)
		}
	}
	want := []string{
		"not_applied / create payments.fake_widget.c not_applied",
		"refused / destroy payments.fake_widget.b refused",
		"applied / create payments.fake_widget.b applied",
	}
	if len(got) < 4 || strings.Join(got[:3], "\n") != strings.Join(want, "\n") || !strings.HasPrefix(got[len(got)-1], outcomeRecorded+" / ") {
		t.Fatalf("history:\n%s\nwant it to start:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if out.Entries[0].ID != waiting || out.Entries[1].ID != destroyed || !strings.Contains(out.Entries[1].Resources[0].Error, "tags.owner") {
		t.Errorf("the refused destroy: %+v", out.Entries[1])
	}
	for _, word := range []string{outcomeRefused, outcomeNotApplied, outcomeRecorded} {
		if out.Words[word] == "" {
			t.Errorf("%s is not explained: %v", word, out.Words)
		}
	}
}

// TestMCPHistory_ResourcesAreLimited: an answer holds what fits, and says
// how many resources of an entry it left out.
func TestMCPHistory_ResourcesAreLimited(t *testing.T) {
	root := t.TempDir()
	const n = 1500
	var d core.Delta
	for i := 0; i < n; i++ {
		d.Creates = append(d.Creates, widgetNode(fmt.Sprintf("w%04d", i), `{"name":"w"}`))
	}
	appendDelta(t, root, core.KindChange, d)
	out, err := historyOf(t, root, "payments")(nil)
	if err != nil {
		t.Fatal(err)
	}
	e := out.Entries[0]
	b, _ := json.Marshal(e.Resources)
	if e.ResourcesOmitted == 0 || e.ResourcesOmitted+len(e.Resources) != n || len(b) > historyMaxResourceBytes+n || e.Outcome != outcomeNotApplied {
		t.Errorf("%d resources in %d bytes, %d omitted, outcome %s", len(e.Resources), len(b), e.ResourcesOmitted, e.Outcome)
	}
}

// TestMCP_LastChangeIsOneThatTookEffect: state and `ubx status` name the
// create, not the destroy that was refused after it, and stacks does not
// list the resource as destroyed.
func TestMCP_LastChangeIsOneThatTookEffect(t *testing.T) {
	h, created, _ := refusedDestroy(t)
	var state stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &state)
	printed, err := runUbx(t, nil, "status", "--ledger-dir", h.root, "--json")
	if err != nil {
		t.Fatalf("ubx status: %v\n%s", err, printed)
	}
	var status statusJSON
	if err := json.Unmarshal([]byte(printed), &status); err != nil {
		t.Fatal(err)
	}
	for what, resources := range map[string][]statusResourceJSON{"state": state.Resources, "ubx status": status.Resources} {
		found := false
		for _, r := range resources {
			if r.Address.Name == "b" {
				found = true
				if r.ProposalID != created {
					t.Errorf("%s names %s as the last change of b, want %s", what, r.ProposalID, created)
				}
			}
		}
		if !found {
			t.Errorf("%s does not list b", what)
		}
	}
	stacks := toolTextContent(t, callTool(t, h.session, "stacks", map[string]any{"include_destroyed": true}))
	if !strings.Contains(stacks, `"resources":["`+widgetBAddr) || !strings.Contains(stacks, `"destroyed":[]`) {
		t.Errorf("stacks takes the refused destroy for one that worked: %s", stacks)
	}
}

// TestMCPWhy_SaysWhyItFailed: a provider's error, in full, with the steps
// of the attempt, by proposal id. Everything `ubx why` prints under its
// attempts is in the tool's answer.
func TestMCPWhy_SaysWhyItFailed(t *testing.T) {
	h := newChangeHarness(t)
	id := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "b, then last"}, "resources": []any{
		map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "b"}},
		map[string]any{"type": "fake_widget", "name": "last", "op": "create", "config": map[string]any{"name": "last"}, "depends_on": []any{widgetBAddr}},
	}})
	// The provider cannot create b while something is in its way.
	if err := os.MkdirAll(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "b.msgpack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := h.apply(t, id); out.Outcome != outcomeFailed {
		t.Fatalf("fixture: %s", out.Outcome)
	}

	w := h.why(t, map[string]any{"subject": id})
	rec := w.Records[0]
	outcomes := map[string]whyServedChange{}
	for _, c := range rec.Changes {
		outcomes[c.Address] = c
	}
	b, last := outcomes[widgetBAddr], outcomes["payments.fake_widget.last"]
	if (b.Outcome != outcomeUnknown && b.Outcome != outcomeFailed) || !strings.Contains(b.Error, "b.msgpack") {
		t.Errorf("b: %s, %q", b.Outcome, b.Error)
	}
	if last.Outcome != outcomeRefused || !strings.Contains(last.Error, widgetBAddr) {
		t.Errorf("last: %s, %q", last.Outcome, last.Error)
	}
	if a := rec.Applied; a.Outcome != outcomeFailed || a.Attempts != 1 || len(a.Runs) != 1 || a.Runs[0].Outcome != outcomeFailed || len(a.Steps) != 2 || a.StepsOmitted != 0 {
		t.Fatalf("applied: %+v", a)
	}
	attempts, err := core.Open(h.root).ApplyAttempts(id)
	if err != nil {
		t.Fatal(err)
	}
	for i, ra := range attempts[0].Resources {
		s := rec.Applied.Steps[i]
		want, _ := json.Marshal([]any{ra.Address.String(), ra.Transitions, ra.Reconciliation, ra.Errors})
		got, _ := json.Marshal([]any{s.Address, s.Steps, s.ReadBacks, s.Errors})
		if string(got) != string(want) {
			t.Errorf("steps %s\nwant  %s", got, want)
		}
		for _, tr := range ra.Transitions {
			if w.Words[string(tr.State)] == "" && tr.State != core.ResourceApplied {
				t.Errorf("%s is not explained", tr.State)
			}
		}
	}
	// The entry's own outcome is failed. Its resources' words are explained too.
	if out := h.history(t, map[string]any{"stack": "payments"}); out.Words[b.Outcome] == "" || out.Words[outcomeRefused] == "" || out.Entries[0].Outcome != outcomeFailed {
		t.Errorf("history: %s, %v", out.Entries[0].Outcome, out.Words)
	}
	if one := h.why(t, map[string]any{"subject": id, "address": widgetBAddr}).Records[0].Applied; len(one.Steps) != 1 || one.Steps[0].Address != widgetBAddr {
		t.Errorf("for one address: %+v", one.Steps)
	}
}

// TestMCPWhy_StepsAreLimited: steps that do not fit are counted, those with
// an error go first, and one resource's are always returned whole.
func TestMCPWhy_StepsAreLimited(t *testing.T) {
	root := t.TempDir()
	id := appendDelta(t, root, core.KindChange, core.Delta{Creates: []json.RawMessage{widgetNode("a", `{"name":"a"}`), widgetNode("b", `{"name":"b"}`)}})
	long := strings.Repeat("x", whyMaxStepBytes) + " the end"
	l := core.Open(root)
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		rec.Resources = append(rec.Resources, &core.ResourceApply{Address: paymentsAddr("fake_widget", name), Transitions: []core.Transition{{State: core.ResourceUnknownPostTimeout, At: "2026-12-20T00:01:00Z"}},
			Errors: []core.ErrorRecord{{Message: map[string]string{"a": long, "b": "short"}[name], Classification: core.ErrorTerminal, At: "2026-12-20T00:01:00Z"}}})
	}
	if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "failed", StartedAt: "2026-12-20T00:01:00Z", FinishedAt: "2026-12-20T00:01:01Z"}); err != nil {
		t.Fatal(err)
	}
	h := serveLedger(t, root, "payments")
	r := h.why(t, map[string]any{"subject": id}).Records[0]
	if r.Applied.StepsOmitted != 1 || len(r.Applied.Steps) != 1 || r.Applied.Steps[0].Address != widgetBAddr {
		t.Errorf("omitted %d, kept %d", r.Applied.StepsOmitted, len(r.Applied.Steps))
	}
	if e := r.Changes[0].Error; !strings.HasSuffix(e, "[cut here]") || len(e) > whyMaxErrorBytes+20 {
		t.Errorf("the change repeats %d bytes of the error", len(e))
	}
	r = h.why(t, map[string]any{"subject": id, "address": "payments.fake_widget.a"}).Records[0]
	if r.Applied.StepsOmitted != 0 || r.Applied.Steps[0].Errors[0].Message != long {
		t.Errorf("for the one resource: omitted %d", r.Applied.StepsOmitted)
	}
}

// TestLimitSteps_ErrorsFirst: a newer apply that worked does not push out
// the error of an older one.
func TestLimitSteps_ErrorsFirst(t *testing.T) {
	step := func(address, message string) whyServedSteps {
		s := whyServedSteps{Address: address, Steps: []core.Transition{{State: core.ResourceApplied}}}
		if message != "" {
			s.Errors = []core.ErrorRecord{{Message: message}}
		}
		return s
	}
	records := []whyServedRecord{
		{Applied: &whyServedApplied{Steps: []whyServedSteps{step("new", "")}}},
		{},
		{Applied: &whyServedApplied{Steps: []whyServedSteps{step("old", "boom")}}},
	}
	b, _ := json.Marshal(records[2].Applied.Steps[0])
	if err := limitSteps(records, len(b)); err != nil {
		t.Fatal(err)
	}
	if n, o := records[0].Applied, records[2].Applied; n.StepsOmitted != 1 || o.StepsOmitted != 0 || len(o.Steps) != 1 {
		t.Errorf("new: %+v\nold: %+v", n, o)
	}
}

// TestMCPWhy_CrossStackPins: the ledgers a change read through a $cross,
// under the served set's own rule.
func TestMCPWhy_CrossStackPins(t *testing.T) {
	security, networking, payments := t.TempDir(), t.TempDir(), t.TempDir()
	pinned := func(root, stack, pinDir, pinStack string) string {
		head := ""
		if pinDir != "" {
			head = ledgerHead(t, pinDir)
		}
		addr := core.Address{Stack: stack, Type: "fake_widget", Name: "w"}
		return seedLedgerWithPinForTest(t, core.Open(root), addr, `{"id":"w"}`, pinStack+".fake_widget.w", pinDir, head).ID
	}
	pinned(security, "security", "", "")
	pinned(networking, "networking", security, "security")
	id := pinned(payments, "payments", networking, "networking")
	pinned(security, "security", "", "") // moves on
	for root, stack := range map[string]string{security: "security", networking: "networking", payments: "payments"} {
		writeConfig(t, root, "stack = \""+stack+"\"\n")
	}
	ask := func(roots ...string) whyServedRecord {
		t.Helper()
		served, err := loadServedSet(roots, &strings.Builder{})
		if err != nil {
			t.Fatal(err)
		}
		var out whyServedJSON
		callToolJSON(t, connectServed(t, served), "why", map[string]any{"stack": "payments", "subject": id}, &out)
		return out.Records[0]
	}
	all := ask(payments, networking, security)
	if p := all.Pins; len(p) != 2 || all.PinsUnread != "" || p[0].Ledger != networking || p[0].Moved || p[1].Ledger != security || !p[1].Moved || p[1].CurrentHead == p[1].PinnedHead {
		t.Errorf("pins: %+v, unread %q", all.Pins, all.PinsUnread)
	}
	// security is not served, and it is not opened to answer this.
	if some := ask(payments, networking); len(some.Pins) != 0 || !strings.Contains(some.PinsUnread, "security") {
		t.Errorf("pins: %+v, unread %q", some.Pins, some.PinsUnread)
	}
}
