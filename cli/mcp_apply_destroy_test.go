package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// What apply says it checks before a destroy (UBI-341), through the real
// tools and the fake provider. core/executor's destroy_check_test.go has
// the cases one by one.

const (
	widgetBAddr = "payments.fake_widget.b"
	widgetCAddr = "payments.fake_widget.c"
)

func (h *changeHarness) apply(t *testing.T, hash string) applyJSON {
	t.Helper()
	var out applyJSON
	callToolJSON(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash}, &out)
	return out
}

func (h *changeHarness) planApproved(t *testing.T, intent map[string]any) string {
	t.Helper()
	p := h.plan(t, intent)
	_, body := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, body)
	form := url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}
	if status, b := postApproval(t, p.ApprovalURL, form, nil); status != http.StatusSeeOther {
		t.Fatalf("approval POST status %d:\n%s", status, b)
	}
	return p.ProposalHash
}

// withDependent applies widgets b and c, where c depends on b.
func withDependent(t *testing.T) *changeHarness {
	t.Helper()
	h := newChangeHarness(t)
	out := h.apply(t, h.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "add b and c"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "widget-b"}},
			map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}, "depends_on": []any{widgetBAddr}},
		},
	}))
	if out.Outcome != "applied" {
		t.Fatalf("%+v", out)
	}
	return h
}

var destroyBAndC = map[string]any{"intent": map[string]any{"summary": "remove both"}, "destroys": []any{widgetBAddr, widgetCAddr}}

func applied(out applyJSON, address string) *core.ResourceApply {
	for _, ra := range out.ApplyRecord.Resources {
		if ra.Address.String() == address {
			return ra
		}
	}
	return &core.ResourceApply{}
}

func wantNothingDestroyed(t *testing.T, h *changeHarness, out applyJSON, named ...string) {
	t.Helper()
	// The ledger's own word for it stays failed (UBI-349).
	if out.Outcome != outcomeRefused || out.ApplyRecord.Summary.Outcome != "failed" || out.ApplyRecord.Summary.ResourcesApplied != 0 {
		t.Errorf("outcome %s, %+v", out.Outcome, out.ApplyRecord.Summary)
	}
	for _, address := range []string{widgetBAddr, widgetCAddr} {
		ra := applied(out, address)
		if len(ra.Errors) != 1 {
			t.Errorf("%s: %+v", address, ra)
			continue
		}
		for _, want := range append(named, "nothing was applied in this attempt") {
			if !strings.Contains(ra.Errors[0].Message, want) {
				t.Errorf("%s does not say %q: %s", address, want, ra.Errors[0].Message)
			}
		}
		var st stateJSON
		callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": address}, &st)
	}
}

func TestMCPApply_ChangedDestroyTargetStopsTheChange(t *testing.T) {
	h := withDependent(t)
	hash := h.planApproved(t, destroyBAndC)
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "owner=someone")
	out := h.apply(t, hash)
	wantNothingDestroyed(t, h, out, widgetBAddr+" (tags.owner)", widgetCAddr+" (tags.owner)")
	for _, want := range []string{widgetBAddr, widgetCAddr, "Calling apply again does not help", "reconcile and action keep"} {
		if !strings.Contains(out.Note, want) {
			t.Errorf("note does not say %q: %s", want, out.Note)
		}
	}

	// `ubx ship` stops too, and says which.
	printed, err := runUbx(t, nil, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", h.root)
	if exitCode(err) != 1 || !strings.Contains(printed, widgetBAddr+" (tags.owner)") || !strings.Contains(printed, "`ubx scan --propose adopt`") {
		t.Errorf("ubx ship: %v\n%s", err, printed)
	}
	_, summary, _ := strings.Cut(printed, "resource(s), ")
	if !strings.Contains(summary, "outcome: refused") || !strings.Contains(summary, "ubx did not destroy it") || !strings.Contains(summary, "give `ubx plan` an intent file with it in destroys again") {
		t.Errorf("does not say what became of it, and what to do: %s", printed)
	}
	for _, not := range []string{"failed", "reconcile", "apply again"} {
		if strings.Contains(summary, not) {
			t.Errorf("the end of ship says %q: %s", not, summary)
		}
	}
	// The error is in the ledger, so it is for both kinds of reader.
	if !strings.Contains(printed, "in the CLI: `ubx scan --propose adopt`") || !strings.Contains(printed, "Over MCP: `plan` with `reconcile`") {
		t.Errorf("the recorded error does not say what to do on both sides: %s", printed)
	}
	why, err := runUbx(t, nil, "why", hash, "--ledger-dir", h.root)
	if err != nil || !strings.Contains(why, "refused") {
		t.Errorf("ubx why: %v\n%s", err, why)
	}
	// The record itself still has the ledger's own word.
	doc, _ := runUbx(t, nil, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--json")
	if !strings.Contains(doc, `"outcome": "failed"`) {
		t.Errorf("--json changed: %s", doc)
	}
}

// TestShip_ChangedDestroyTarget_WhatItSaysWorks: scan, ship and plan again, as
// the end of ship says, and it is destroyed.
func TestShip_ChangedDestroyTarget_WhatItSaysWorks(t *testing.T) {
	dir := t.TempDir()
	addr := seedShippedWidget(t, dir, "payments", "old")
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	ship := func(hash string) (string, error) {
		t.Helper()
		return runUbx(t, env, "ship", hash, "--yes", "--confirm-destroys", "--provider", fakeProviderBinary, "--ledger-dir", dir)
	}
	plan := func() string {
		t.Helper()
		out, err := planDestroy(t, env, dir, addr, "--provider", fakeProviderBinary)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return mustExtractPlanHash(t, dir, out)
	}
	hash := plan()
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "owner=someone")
	refused, err := ship(hash)
	if exitCode(err) != 1 || !strings.Contains(refused, "run `ubx scan --propose adopt` to have the ledger record what is there now, ship what it proposes, and then give `ubx plan` an intent file with it in destroys again") {
		t.Fatalf("%v\n%s", err, refused)
	}
	scanned, err := runUbx(t, env, "scan", "--propose", "adopt", "--no-attribution", "--stack", "payments", "--type", "fake_widget", "--name", "old", "--provider", fakeProviderBinary, "--ledger-dir", dir)
	requireExitCode(t, err, 1, scanned)
	if out, err := ship(mustExtractShipHash(t, scanned)); err != nil {
		t.Fatalf("ship what scan proposes: %v\n%s", err, out)
	}
	if out, err := ship(plan()); err != nil || !strings.Contains(out, "1 shipped") {
		t.Fatalf("the destroy: %v\n%s", err, out)
	}
}

func TestMCPApply_UnreadableDestroyTargetStopsTheChange(t *testing.T) {
	h := withDependent(t)
	hash := h.planApproved(t, destroyBAndC)
	file := os.Getenv("FAKEPROVIDER_STATE_DIR") + "/widget-b.msgpack"
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("not msgpack"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := h.apply(t, hash)
	wantNothingDestroyed(t, h, out, "Could not be read: "+widgetBAddr)
	if !strings.Contains(out.Note, "Calling apply again retries") {
		t.Errorf("note: %s", out.Note)
	}
	if err := os.WriteFile(file, good, 0o644); err != nil {
		t.Fatal(err)
	}
	if out := h.apply(t, hash); out.Outcome != "applied" {
		t.Errorf("retried: %+v", out.ApplyRecord)
	}
}

// TestMCPApply_ExcusedDifferenceIsRecorded: modifying c changes b, which
// the change then destroys. The record, and why, say what was excused.
func TestMCPApply_ExcusedDifferenceIsRecorded(t *testing.T) {
	h := withDependent(t)
	hash := h.planApproved(t, map[string]any{
		"intent":   map[string]any{"summary": "remove b"},
		"destroys": []any{widgetBAddr},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "modify",
			"config": map[string]any{"name": "widget-c", "tags": map[string]any{"env": "prod"}}}},
	})
	t.Setenv("FAKEPROVIDER_APPLY_TOUCHES", "widget-c=widget-b")
	out := h.apply(t, hash)
	if out.Outcome != "applied" {
		t.Fatalf("%+v", out)
	}
	b := applied(out, widgetBAddr)
	if len(b.Reconciliation) != 2 || b.Reconciliation[0].Outcome != executor.OutcomePresentDiffersExcused || b.Reconciliation[1].Outcome != "destroyed" {
		raw, _ := json.Marshal(b)
		t.Fatalf("%s", raw)
	}
	for _, want := range []string{"tags.touched_by", widgetCAddr, "A change made by someone else since then would look the same"} {
		if !strings.Contains(b.Reconciliation[0].Detail, want) {
			t.Errorf("detail does not say %q: %s", want, b.Reconciliation[0].Detail)
		}
	}
	printed, err := runUbx(t, nil, "why", hash, "--ledger-dir", h.root)
	if err != nil || !strings.Contains(printed, "present_differs_excused") || !strings.Contains(printed, "tags.touched_by") {
		t.Errorf("ubx why: %v\n%s", err, printed)
	}
}
