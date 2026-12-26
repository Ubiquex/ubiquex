package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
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

// TestMCPApply_UnknownCreateIsNotToBeRepeated: apply does not repeat a
// create that was interrupted, and says that calling it again would.
func TestMCPApply_UnknownCreateIsNotToBeRepeated(t *testing.T) {
	h, hash, out := afterInterruptedCreate(t)
	if st, _ := out.ApplyRecord.Resources[0].LastState(); st != core.ResourceUnknownPostTimeout {
		t.Errorf("the create was recorded as %s", st)
	}
	for _, want := range []string{"Do not call apply again yet: " + widgetBAddr + " may exist", "calling apply again creates another", "ubx scan --lookup"} {
		if !strings.Contains(out.Note, want) {
			t.Errorf("the note does not say %q: %s", want, out.Note)
		}
	}
	if strings.Contains(out.Note, "Calling apply again retries") {
		t.Errorf("the note says to call apply again: %s", out.Note)
	}
	// The human looked, and it is not there.
	if out = h.apply(t, hash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}

// TestMCPApply_AdoptedAfterUnknownCreate: the human found it and adopted
// it, as the note says. The change can't create it again after that.
func TestMCPApply_AdoptedAfterUnknownCreate(t *testing.T) {
	h, hash, _ := afterInterruptedCreate(t)
	found := filepath.Join(t.TempDir(), "found.json")
	if printed, err := runUbx(t, nil, "scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "b",
		"--lookup", `{"id":"fake-id","name":"widget-b"}`, "--ledger-dir", h.root, "--out", found); !strings.Contains(printed, "New resource found") {
		t.Fatalf("ubx scan: %v\n%s", err, printed)
	}
	if printed, err := runUbx(t, nil, "accept", found, "--ledger-dir", h.root); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, printed)
	}
	if msg := callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash}); !strings.Contains(msg, widgetBAddr) {
		t.Errorf("refused with: %s", msg)
	}
}

// afterInterruptedCreate is what apply returns for a create that an earlier
// attempt was making when it died.
func afterInterruptedCreate(t *testing.T) (h *changeHarness, hash string, out applyJSON) {
	t.Helper()
	h = newChangeHarness(t)
	hash = h.planApproved(t, createWidgetB)
	l := core.Open(h.root)
	rec, err := l.BeginApply(hash)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_widget", "b"), Transitions: []core.Transition{{State: core.ResourcePending}, {State: core.ResourceInFlight}}}}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	return h, hash, h.apply(t, hash)
}

// TestWhy_DestroyGoneByAnUnknownCause: both forms of why say what is known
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
	printed, err := runUbx(t, nil, "why", widgetCAddr, "--ledger-dir", h.root)
	if err != nil || !strings.Contains(printed, "("+executor.OutcomeGoneCauseUnknown+")") {
		t.Errorf("ubx why: %v\n%s", err, printed)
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
	app := newApplier(quotingProvider{}, []byte("salt"), "")
	err := app.CheckApply(context.Background(), res, "fake_widget", json.RawMessage("null"), planned)
	var notSent *executor.NotSentError
	if !errors.As(err, &notSent) || strings.Contains(err.Error(), "string") {
		t.Errorf("%T: %v", err, err)
	}
	if err := app.CheckApply(context.Background(), res, "fake_widget", json.RawMessage("null"), json.RawMessage(`{"name":"b"}`)); err != nil {
		t.Error(err)
	}
}
