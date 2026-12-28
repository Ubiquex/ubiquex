package cli

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// What apply and why say after an apply that was interrupted, or a change
// that never reached the provider (UBI-350), through the real tools and the
// fake provider. core/executor's interrupted_test.go has the cases one by one.

// TestMCPApply_ValueThatCannotBeSent: the config has a value of the wrong
// type, which nothing finds before apply encodes it. The provider is not
// asked, so nothing suggests that the resource may exist.
func TestMCPApply_ValueThatCannotBeSent(t *testing.T) {
	h := newChangeHarness(t)
	hash := h.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "add widget b"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": map[string]any{"first": "b"}}},
		},
	})
	out := h.apply(t, hash)
	ra := out.ApplyRecord.Resources[0]
	st, _ := ra.LastState()
	if st != core.ResourceFailed || len(ra.Transitions) != 2 || len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, `attribute "name": string required`) {
		t.Errorf("%+v", ra)
	}
	if out.Outcome != outcomeRefused || strings.Contains(out.Note, "may exist") {
		t.Errorf("outcome %s, note %q", out.Outcome, out.Note)
	}
	if printed, err := runUbx(t, nil, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", h.root); err == nil || strings.Contains(printed, "may exist") {
		t.Errorf("ubx ship: %v\n%s", err, printed)
	}
}

// TestMCPApply_UnknownCreateIsNotToBeRepeated: apply never repeats a create
// that may have gone through, because it cannot tell whether a person has
// looked (UBI-353). It says what the person has to find out and what
// happens to the rest of the change. Once the create is planned again, the
// person reads on the page that the resource may be there.
func TestMCPApply_UnknownCreateIsNotToBeRepeated(t *testing.T) {
	g := newApplyGate(t)
	hash := g.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "a, then b, then c"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "a", "op": "create", "config": map[string]any{"name": "a"}},
			map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "b"}, "depends_on": []any{"payments.fake_widget.a"}},
			map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "c"}, "depends_on": []any{widgetBAddr}},
		},
	})
	unblock := blockCreate(t, "b")
	out := g.apply(t, hash)
	unblock()
	advice := []string{widgetBAddr + " may exist", "look at the provider and find out whether it is there", "If it is not there, call plan with the create again, and have the human approve that plan",
		"ubx scan --stack payments --type fake_widget --name b --lookup", "ubx accept", "put payments.fake_widget.c into the new plan too", "What was applied stays applied"}
	saysAll(t, "the note", out.Note, append(advice, "Do not call apply again, it is refused"))
	if strings.Contains(out.Note, "Calling apply again retries") || strings.Contains(out.Note, "put payments.fake_widget.a") {
		t.Errorf("the note: %s", out.Note)
	}
	g.resetLaunches(t)
	msg := callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash})
	saysAll(t, "the refusal", msg, append(advice, "not applied", hash))
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s)", n)
	}
	if attempts, err := core.Open(g.root).ApplyAttempts(hash); err != nil || len(attempts) != 1 {
		t.Errorf("%d attempts, %v", len(attempts), err)
	}
	if got := madeAtProvider(t); got != "a" {
		t.Errorf("the provider holds %q", got)
	}

	// The human looked, and it is not there.
	again := g.plan(t, map[string]any{
		"intent": map[string]any{"summary": "b, then c"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "b"}},
			map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "c"}, "depends_on": []any{widgetBAddr}},
		},
	})
	if want := (core.UnappliedChange{Address: widgetBAddr, Op: core.OpCreate, ProposalID: hash, ResultUnknown: true}); !slices.Contains(again.UnappliedChanges, want) {
		t.Errorf("unapplied_changes: %+v", again.UnappliedChanges)
	}
	saysAll(t, "next", again.Next, []string{widgetBAddr + " (proposal " + hash + ")", "look for it at the provider before they approve"})
	_, page := getPage(t, again.ApprovalURL)
	for what, text := range map[string]string{"render": again.Render, "the page": html.UnescapeString(page)} {
		_, under, _ := strings.Cut(text, "+ create "+widgetBAddr+"\n")
		line, _, _ := strings.Cut(under, "\n")
		saysAll(t, "under the create, "+what, line, []string{"may be there already", hash})
		if strings.Count(text, "may be there already") != 1 {
			t.Errorf("%s says it of something else too", what)
		}
	}
	g.changeHarness.approve(t, again.ApprovalURL)
	if out := g.apply(t, again.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
	if got := madeAtProvider(t); got != "a b c" {
		t.Errorf("the provider holds %q", got)
	}
	g.refusedNow(t, hash, again.ProposalHash, "Plan the change again")
}

// TestShip_UnknownCreateAsksAPerson: `ubx ship` is run by a person, so it
// asks about the create, naming it. Without a terminal it refuses and names
// the flag that answers. --yes, which is about approving a plan, is no answer.
func TestShip_UnknownCreateAsksAPerson(t *testing.T) {
	for name, tt := range map[string]struct {
		terminal bool
		typed    string
		args     []string
		code     int
		says     string
		creates  bool
	}{
		"no terminal":             {says: "pass --confirm-create-again " + widgetBAddr, code: 1},
		"no terminal, --yes":      {args: []string{"--yes"}, says: "pass --confirm-create-again " + widgetBAddr, code: 1},
		"no terminal, another":    {args: []string{"--confirm-create-again", widgetCAddr}, says: "pass --confirm-create-again " + widgetBAddr, code: 1},
		"no terminal, confirmed":  {args: []string{"--confirm-create-again", widgetBAddr}, creates: true},
		"a terminal, yes":         {terminal: true, typed: "yes\n", says: "asked for " + widgetBAddr + " to be created", creates: true},
		"a terminal, y":           {terminal: true, typed: "y\n", says: "nothing applied"},
		"a terminal, --yes":       {terminal: true, args: []string{"--yes"}, says: "Is it not there"},
		"a terminal, told before": {terminal: true, args: []string{"--confirm-create-again", widgetBAddr}, creates: true},
	} {
		t.Run(name, func(t *testing.T) {
			g, hash := afterInterruptedCreate(t)
			withTerminal(t, tt.terminal)
			args := append([]string{"ship", hash, "--provider", g.providerPath(), "--ledger-dir", g.root}, tt.args...)
			var printed string
			var err error
			if tt.terminal {
				printed, err = runUbxTTY(t, tt.typed, nil, args...)
			} else {
				printed, err = runUbx(t, nil, args...)
			}
			if exitCode(err) != tt.code || !strings.Contains(printed+errText(err), tt.says) {
				t.Errorf("exit code %d, want %d, and %q\n%s\n%v", exitCode(err), tt.code, tt.says, printed, err)
			}
			if asked := strings.Contains(printed, "Is it not there"); asked != (tt.terminal && len(tt.args) == 0 || name == "a terminal, --yes") {
				t.Errorf("asked: %v\n%s", asked, printed)
			}
			if got, launched := madeAtProvider(t), g.launches(t) > 0; (got == "widget-b") != tt.creates || launched != tt.creates {
				t.Errorf("the provider was started: %v, and holds %q", launched, got)
			}
		})
	}
}

// TestMCPApply_AdoptedAfterUnknownCreate: the human found it and adopted
// it, as the refusal says. The change can't create it again after that.
func TestMCPApply_AdoptedAfterUnknownCreate(t *testing.T) {
	g, hash := afterInterruptedCreate(t)
	found := filepath.Join(t.TempDir(), "found.json")
	if printed, err := runUbx(t, nil, "scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "b",
		"--lookup", `{"id":"fake-id","name":"widget-b"}`, "--ledger-dir", g.root, "--out", found); !strings.Contains(printed, "New resource found") {
		t.Fatalf("ubx scan: %v\n%s", err, printed)
	}
	if printed, err := runUbx(t, nil, "accept", found, "--ledger-dir", g.root); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, printed)
	}
	g.refusedNow(t, hash, widgetBAddr, ledgerHead(t, g.root))
}

// refusedNow is refusedEverywhere for a change that was tried before.
func (g *applyGate) refusedNow(t *testing.T, id string, wants ...string) {
	t.Helper()
	g.resetLaunches(t)
	saysAll(t, "apply", callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": id}), wants)
	_, err := runUbx(t, nil, "ship", id, "--confirm-create-again", widgetBAddr, "--provider", g.providerPath(), "--ledger-dir", g.root)
	if exitCode(err) != 1 {
		t.Errorf("ubx ship: %v", err)
	}
	saysAll(t, "ubx ship", errText(err), wants)
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s)", n)
	}
}

// blockCreate makes the provider answer the create of name with an error,
// until it is undone. Any error leaves the result of a create unknown.
func blockCreate(t *testing.T, name string) (undo func()) {
	t.Helper()
	blocker := filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), name+".msgpack")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
	}
}

// afterInterruptedCreate is a ledger with an approved create of widget b
// that an earlier attempt was making when it died.
func afterInterruptedCreate(t *testing.T) (g *applyGate, hash string) {
	t.Helper()
	g = newApplyGate(t)
	hash = g.planApproved(t, createWidgetB)
	l := core.Open(g.root)
	rec, err := l.BeginApply(hash)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_widget", "b"), Transitions: []core.Transition{{State: core.ResourcePending}, {State: core.ResourceInFlight}}}}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	g.resetLaunches(t)
	return g, hash
}

// TestMCPApply_NeitherOldNorNewIsForAPerson: an interrupted modify whose
// value is now a third one ends as failed, and the agent is told that
// calling apply again does not help.
func TestMCPApply_NeitherOldNorNewIsForAPerson(t *testing.T) {
	g := twoWidgets(t)
	hash := g.planApproved(t, map[string]any{
		"intent":    map[string]any{"summary": "tag mine"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "mine", "op": "modify", "config": map[string]any{"name": "mine", "tags": map[string]any{"env": "asked-for"}}}},
	})
	l := core.Open(g.root)
	rec, err := l.BeginApply(hash)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_widget", "mine"), Transitions: []core.Transition{{State: core.ResourcePending}, {State: core.ResourceInFlight}}}}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "env=somebody-elses")
	out := g.apply(t, hash)
	if out.Outcome != outcomeFailed || out.Words[executor.OutcomeNeither] == "" {
		t.Errorf("%s, words %v", out.Outcome, out.Words)
	}
	saysAll(t, "the note", out.Note, []string{"Calling apply again does not help payments.fake_widget.mine", "A human has to look at it", "reconcile and action keep"})
	if msg := lastError([]*core.ApplyRecord{out.ApplyRecord}, paymentsAddr("fake_widget", "mine"), out.Outcome, 2000); !strings.Contains(msg, "asked for: tags.env") || strings.Contains(msg, "somebody-elses") {
		t.Errorf("the error: %s", msg)
	}
}

// TestWhy_DestroyGoneByAnUnknownCause: why and apply say what is known
// about a destroy that a later attempt found done.
func TestWhy_DestroyGoneByAnUnknownCause(t *testing.T) {
	h := withDependent(t)
	hash := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "remove c"}, "destroys": []any{widgetCAddr}})
	l := core.Open(h.root)
	rec, err := l.BeginApply(hash)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_widget", "c"),
		Transitions:    []core.Transition{{State: core.ResourcePending}, {State: core.ResourceApplied}},
		Reconciliation: []core.ReconciliationAttempt{{Outcome: executor.OutcomeGoneCauseUnknown}}}}
	if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "applied", ResourcesApplied: 1}); err != nil {
		t.Fatal(err)
	}
	why := h.why(t, map[string]any{"subject": widgetCAddr})
	if steps := why.Records[0].Applied.Steps; len(steps) != 1 || len(steps[0].ReadBacks) != 1 || steps[0].ReadBacks[0].Outcome != executor.OutcomeGoneCauseUnknown || why.Words[executor.OutcomeGoneCauseUnknown] == "" {
		t.Errorf("why: %+v, words %v", steps, why.Words)
	}
	if out := h.apply(t, hash); out.Outcome != "already_applied" || out.Words[executor.OutcomeGoneCauseUnknown] == "" {
		t.Errorf("%s, words %v", out.Outcome, out.Words)
	}
}

// TestApplier_SaysWhatWasNotSent: the error still says so after secrets were
// taken out of it.
func TestApplier_SaysWhatWasNotSent(t *testing.T) {
	schemas, _ := quotingProvider{}.Schema(context.Background())
	res := schemas.Resources["fake_widget"]
	planned := json.RawMessage(`{"name":{"first":"b"},"secret":"string"}`) // "string" is in the message
	app := newApplier(quotingProvider{}, []byte("salt"), "", noSecrets())
	_, err := app.CheckApply(context.Background(), res, "fake_widget", json.RawMessage("null"), planned)
	var notSent *executor.NotSentError
	if !errors.As(err, &notSent) || strings.Contains(err.Error(), "string") {
		t.Errorf("%T: %v", err, err)
	}
	if _, err := app.CheckApply(context.Background(), res, "fake_widget", json.RawMessage("null"), json.RawMessage(`{"name":"b"}`)); err != nil {
		t.Error(err)
	}
}
