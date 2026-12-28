package cli

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-353: one apply at a time per stack, and never out of order, through
// the real tools and the fake provider. core/executor's apply_order_test.go
// has every pair of changes in every order.

func renameWidget(name, to string) map[string]any {
	return map[string]any{
		"intent":    map[string]any{"summary": "rename " + name + " to " + to},
		"resources": []any{map[string]any{"type": "fake_widget", "name": name, "op": "modify", "config": map[string]any{"name": to}}},
	}
}

// TestApprovedChanges_OutOfOrderIsRefused: a modify and a destroy that were
// approved before a newer change was applied are refused after it, with its
// id.
func TestApprovedChanges_OutOfOrderIsRefused(t *testing.T) {
	g := twoWidgets(t)
	const mine = "payments.fake_widget.mine"
	older := g.planApproved(t, renameWidget("mine", "older"))
	destroy := g.planApproved(t, map[string]any{"intent": map[string]any{"summary": "remove mine"}, "destroys": []any{mine}})
	newer := g.planApproved(t, renameWidget("mine", "newer"))
	if out := g.apply(t, newer); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	for _, id := range []string{older, destroy} {
		g.refusedEverywhere(t, id, 1, mine, "proposal "+newer+" has modified it since this change was planned", "Plan the change again")
	}
	if got := string(recordedWidget(t, g.root, "mine").attrs["name"]); got != `"newer"` {
		t.Errorf("the ledger holds %s", got)
	}
}

// TestApprovedChange_StoppedByADriftRecord: a drift that was recorded since
// stops an approved modify.
func TestApprovedChange_StoppedByADriftRecord(t *testing.T) {
	g := twoWidgets(t)
	id := g.planApproved(t, renameWidget("mine", "renamed"))
	drifted := filepath.Join(t.TempDir(), "drift.json")
	printed, err := runUbx(t, []string{"FAKEPROVIDER_EXTRA_TAG=by=hand"}, "scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "mine",
		"--ledger-dir", g.root, "--out", drifted)
	if exitCode(err) > 1 {
		t.Fatalf("ubx scan: %v\n%s", err, printed)
	}
	ubx(t, "accept", drifted, "--ledger-dir", g.root)
	g.refusedEverywhere(t, id, 1, "payments.fake_widget.mine", "proposal "+ledgerHead(t, g.root)+" has recorded a drift of it since")
}

// TestApply_OneAtATime: while an apply of the stack runs, apply and
// `ubx ship` refuse at once, and nobody is asked to sign a plan. Reading
// and planning go on.
func TestApply_OneAtATime(t *testing.T) {
	g := twoWidgets(t)
	accepted := g.planApproved(t, renameWidget("mine", "renamed"))
	waiting := g.plan(t, renameWidget("other", "renamed"))
	head := ledgerHead(t, g.root)
	_, release, err := core.Open(g.root).LockApply()
	if err != nil {
		t.Fatal(err)
	}
	g.resetLaunches(t)

	const running = "another apply of this stack is running (process "
	saysAll(t, "apply", callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": accepted}),
		[]string{"not applied", running, "It may be an earlier call of yours: one that was cancelled, or that your client gave up on, still finishes the resource it was changing. Call apply again shortly, with the same proposal_hash"})
	ship := func(id string) (string, error) {
		return runUbxTTY(t, "yes\n", nil, "ship", id, "--provider", g.providerPath(), "--ledger-dir", g.root)
	}
	if _, err := ship(accepted); exitCode(err) != 1 || !strings.Contains(errText(err), running) || !strings.Contains(errText(err), "ubx ship "+accepted) {
		t.Errorf("ubx ship of an accepted change: %v", err)
	}
	if printed, err := ship(waiting.ProposalHash); exitCode(err) != 1 || !strings.Contains(errText(err), "nothing was accepted or applied: "+running) || strings.Contains(printed, "Ship this") {
		t.Errorf("ubx ship of a plan: %v\n%s", err, printed)
	}
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s)", n)
	}
	if now := ledgerHead(t, g.root); now != head {
		t.Errorf("the ledger moved to %s", now)
	}

	g.history(t, map[string]any{})
	g.why(t, map[string]any{"subject": "payments.fake_widget.mine"})
	callTool(t, g.session, "state", map[string]any{"stack": "payments"})
	g.plan(t, createWidget("new"))
	for _, args := range [][]string{{"why", accepted}, {"history"}, {"status"}, {"verify"}} {
		ubx(t, append(args, "--ledger-dir", g.root)...)
	}

	release()
	if out := g.apply(t, accepted); out.Outcome != outcomeApplied {
		t.Errorf("once it has ended: %+v", out)
	}
	if _, release, err := core.Open(g.root).LockApply(); err != nil {
		t.Errorf("apply kept the lock: %v", err)
	} else {
		release()
	}
}

// TestCreate_MisspelledConfigIsNotAccepted: a hand-written create whose
// config is under "Config" would be applied, and the ledger would never hold
// the resource. No way to accept a proposal takes it, and one that an older
// ubx accepted is not applied.
func TestCreate_MisspelledConfigIsNotAccepted(t *testing.T) {
	g := newApplyGate(t)
	draft := g.planFor(t, "create")
	node := string(draft.Delta.Creates[0])
	draft.Delta.Creates[0] = []byte(strings.Replace(node, `"config"`, `"Config"`, 1))
	if string(draft.Delta.Creates[0]) == node {
		t.Fatalf("fixture: %s", node)
	}
	const want = `has "Config", which has to be "config"`
	head := ledgerHead(t, g.root)
	hash := g.pending(t, draft)
	if status, body := getPage(t, g.pageOf(hash)); status == 200 && strings.Contains(body, "<form") {
		t.Errorf("the page offers it: status %d", status)
	}
	if _, err := core.Accept(core.Open(g.root), draft); !errors.Is(err, core.ErrMisspelledKey) {
		t.Errorf("Accept: %v", err)
	}
	for _, args := range [][]string{{"accept", hash}, {"accept", planFilePath(g.root, hash)}, {"ship", hash, "--yes", "--provider", g.providerPath()}} {
		if printed, err := runUbx(t, nil, append(args, "--ledger-dir", g.root)...); err == nil || !strings.Contains(errText(err), want) {
			t.Errorf("ubx %s: %v\n%s", args[0], err, printed)
		}
	}
	if now := ledgerHead(t, g.root); now != head {
		t.Errorf("accepted as %s", now)
	}
}
