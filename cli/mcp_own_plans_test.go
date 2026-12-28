package cli

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-346, ADR 0012: the approval page offers a plan only if the plan tool
// of the same running server made it. What is in .ubx/plans/ does not
// matter to it.

const notMadeHere = "The page offers only plans that this running server made"

func (h *changeHarness) pageOf(hash string) string {
	return h.page.URL() + "/approve/payments/" + hash
}

// planBytes is the plan as plan wrote it.
func planBytes(t *testing.T, root, hash string) []byte {
	t.Helper()
	b, err := os.ReadFile(planFilePath(root, hash))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func createWidget(name string) map[string]any {
	return map[string]any{
		"intent":    map[string]any{"summary": "add " + name},
		"resources": []any{map[string]any{"type": "fake_widget", "name": name, "op": "create", "config": map[string]any{"name": name}}},
	}
}

// handWritten is the five ways UBI-345 found to put a dishonest plan file
// past the checks, on twoWidgets, the first with both kinds it works for.
// checked is whether a check on the plan itself refuses it as well.
func handWritten(t *testing.T, g *applyGate) map[string]struct {
	p       *core.Proposal
	checked bool
} {
	t.Helper()
	other := recordedWidget(t, g.root, "other")
	mine := paymentsAddr("fake_widget", "mine")

	record := func(kind core.ProposalKind, delta core.Delta) *core.Proposal {
		p := stackChange("payments", ledgerHead(t, g.root), "x")
		p.Kind, p.Delta, p.BlastRadius = kind, delta, core.BlastRadius{}
		p.Intent.Summary = "record what is there"
		p.Resolution.Inputs = []core.ResolutionInput{{Kind: "live_state", Resource: mine.String(), ObservedHash: other.hash, Lookup: other.lookup}}
		return p
	}
	before := recordedWidget(t, g.root, "mine").attrs["name"]
	adoption, err := json.Marshal(map[string]any{"stack": "payments", "type": "fake_widget", "name": "mine", "state": other.state})
	if err != nil {
		t.Fatal(err)
	}

	withState, live := g.planFor(t, "create"), g.planFor(t, "create")
	editCreate(withState, "state", other.state)
	editCreate(live, "name", "mine")

	order := g.planFor(t, "destroy")
	order.Delta.Destroys = append(order.Delta.Destroys, core.DestroyEntry{Address: paymentsAddr("fake_widget", "other"),
		Provider: order.Delta.Destroys[0].Provider, State: other.state, DependsOn: []string{mine.String()}})
	order.BlastRadius.Destroys = 2
	order.Resolution.Inputs = append(order.Resolution.Inputs, core.ResolutionInput{Kind: "destroy_target",
		Resource: "payments.fake_widget.other", ObservedHash: other.hash, Lookup: other.lookup})

	orphans, edited := g.planFor(t, "destroy"), false
	for i := range orphans.Resolution.Inputs {
		if in := &orphans.Resolution.Inputs[i]; in.Kind == "cross_stack_orphan_check" {
			in.Status, edited = "checked_clear", true
		}
	}
	if !edited {
		t.Fatalf("the destroy has no orphan check to edit: %+v", orphans.Resolution.Inputs)
	}

	return map[string]struct {
		p       *core.Proposal
		checked bool
	}{
		"1, a drift_adopt of another resource": {record(core.KindDriftAdopt, core.Delta{Modifies: []core.Modification{{Target: mine,
			Before: map[string]json.RawMessage{"name": before}, After: map[string]json.RawMessage{"name": other.attrs["name"]}}}}), true},
		"1, an adoption of another resource": {record(core.KindAdoption, core.Delta{Creates: []json.RawMessage{adoption}}), true},
		"2, a create that carries state":     {withState, true},
		"3, a create at a live address":      {live, true},
		"4, edited depends_on on a destroy":  {order, false},
		"5, an edited orphan check":          {orphans, false},
	}
}

// TestMCPApproval_HandWrittenPlanFilesAreNotOffered: each of the five is
// answered exactly as a hash no file exists for, by the page, why and
// apply. The same plans in the server's memory show that it is where they
// come from that refuses them: the checks on the plan do not stop all.
func TestMCPApproval_HandWrittenPlanFilesAreNotOffered(t *testing.T) {
	g := twoWidgets(t)
	head := ledgerHead(t, g.root)
	answers := func(hash string) (int, string) {
		status, body := getPage(t, g.pageOf(hash))
		text := body +
			callToolError(t, g.session, "why", map[string]any{"stack": "payments", "subject": hash}) +
			callToolError(t, g.session, "why", map[string]any{"stack": "payments", "subject": hash[:16]}) +
			callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash})
		return status, strings.NewReplacer(hash, "<hash>", hash[:16], "<prefix>").Replace(text)
	}
	noFileStatus, noFile := answers(nobodysID)
	if noFileStatus != http.StatusNotFound || !strings.Contains(noFile, notMadeHere) {
		t.Fatalf("a hash that is nobody's: status %d\n%s", noFileStatus, noFile)
	}

	for name, c := range handWritten(t, g) {
		hash := savePlan(t, g.root, c.p)
		before := snapshot(t, g.root)
		if status, text := answers(hash); status != noFileStatus || text != noFile {
			t.Errorf("%s: status %d, want the answer for a hash with no file:\n%s\nwant\n%s", name, status, text, noFile)
		}
		if status, _ := postApproval(t, g.pageOf(hash), url.Values{"rendered_hash": {hash}, "token": {hash}, "confirm_destroys": {"yes"}}, nil); status != http.StatusForbidden {
			t.Errorf("%s: approving it without the page: status %d", name, status)
		}
		if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
			t.Errorf("%s: asking about it changed %v", name, got)
		}

		g.pending(t, c.p)
		status, body := getPage(t, g.pageOf(hash))
		if offered := status == http.StatusOK && strings.Contains(body, "rendered_hash"); offered == c.checked {
			t.Errorf("%s: with the same plan in memory: offered %v\n%s", name, offered, body)
		}
		if err := g.served.parts.Plans.Remove(context.Background(), "payments", hash); err != nil {
			t.Fatal(err)
		}
	}
	if got := ledgerHead(t, g.root); got != head {
		t.Errorf("the ledger moved from %s to %s", head, got)
	}
}

// TestMCPApproval_PlanTheCLIMadeIsNotOffered: an honest plan file is no
// different. `ubx ship` takes it, and also takes the file the plan tool
// writes.
func TestMCPApproval_PlanTheCLIMadeIsNotOffered(t *testing.T) {
	h := newChangeHarness(t)
	hash := savePlan(t, h.root, stackChange("payments", ledgerHead(t, h.root), "b"))
	if status, body := getPage(t, h.pageOf(hash)); status != http.StatusNotFound || !strings.Contains(body, notMadeHere) {
		t.Errorf("status %d\n%s", status, body)
	}
	made := h.plan(t, createWidget("c")).ProposalHash
	ubx(t, "ship", made, "--yes", "--provider", fakeProviderBinary, "--ledger-dir", h.root)
	if status, body := getPage(t, h.pageOf(made)); status != http.StatusOK || !strings.Contains(body, "Approved: a change to payments") {
		t.Errorf("a plan that ubx ship accepted: status %d\n%s", status, body)
	}
}

// TestMCPApproval_ChangedPlanFileHasNoEffect: whatever happens to the file
// between plan and the page, or between the page and the click, the person
// is shown and approves what plan made, and that is what is applied.
func TestMCPApproval_ChangedPlanFileHasNoEffect(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, g *applyGate, path string, made []byte){
		"edited": func(t *testing.T, g *applyGate, path string, made []byte) {
			writeFile(t, path, strings.ReplaceAll(string(made), `"new"`, `"swapped"`))
		},
		"replaced by another plan": func(t *testing.T, g *applyGate, path string, _ []byte) {
			b, err := json.Marshal(stackChange("payments", ledgerHead(t, g.root), "swapped"))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, string(b))
		},
		"not a plan": func(t *testing.T, _ *applyGate, path string, _ []byte) { writeFile(t, path, "{") },
		"removed": func(t *testing.T, _ *applyGate, path string, _ []byte) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, when := range []string{"before the page", "before the click"} {
			t.Run(name+" "+when, func(t *testing.T) {
				g := newApplyGate(t)
				p := g.plan(t, createWidget("new"))
				path := planFilePath(g.root, p.ProposalHash)
				made := planBytes(t, g.root, p.ProposalHash)

				if when == "before the page" {
					change(t, g, path, made)
				}
				_, body := getPage(t, p.ApprovalURL)
				rh, token, shown := formOf(t, body)
				if shown != p.Render {
					t.Errorf("the page shows\n%s\nwant what plan returned\n%s", shown, p.Render)
				}
				if when == "before the click" {
					change(t, g, path, made)
				}
				if status, b := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status != http.StatusSeeOther {
					t.Fatalf("approving: status %d\n%s", status, b)
				}

				accepted, err := core.Open(g.root).Read(p.ProposalHash)
				if err != nil {
					t.Fatal(err)
				}
				var want core.Proposal
				if err := json.Unmarshal(made, &want); err != nil {
					t.Fatal(err)
				}
				// What accepting it adds.
				want.ID, want.Status, want.Acceptance = accepted.ID, accepted.Status, accepted.Acceptance
				a, _ := json.Marshal(accepted)
				b, _ := json.Marshal(want)
				if string(a) != string(b) {
					t.Errorf("the ledger holds\n%s\nwant the plan as it was made\n%s", a, b)
				}
				if out := g.apply(t, p.ProposalHash); out.Outcome != "applied" {
					t.Errorf("outcome %q: %+v", out.Outcome, out.ApplyRecord)
				}
				recordedWidget(t, g.root, "new")
				if _, found, err := core.Open(g.root).FoldState(paymentsAddr("fake_widget", "swapped")); found || err != nil {
					t.Errorf("the changed file was applied: %v, %v", found, err)
				}
			})
		}
	}
}

// TestMCPApproval_RestartLosesWaitingPlans: a second server on the same
// root has the ledger and the files and not the plans. The page, why and
// apply say so, an approved plan is still shown and applied, and planning
// again works.
func TestMCPApproval_RestartLosesWaitingPlans(t *testing.T) {
	first := newChangeHarness(t)
	approved := first.plan(t, createWidget("b"))
	first.approve(t, approved.ApprovalURL)
	waiting := first.plan(t, createWidget("c"))
	if w := first.why(t, map[string]any{"subject": waiting.ProposalHash}); w.Verdict != verdictPending {
		t.Fatalf("fixture: %+v", w)
	}
	planBytes(t, first.root, waiting.ProposalHash) // the file is there

	h := newChangeHarnessFor(t, first.root, first.addr)
	status, body := getPage(t, h.pageOf(waiting.ProposalHash))
	if body = html.UnescapeString(body); status != http.StatusNotFound || !strings.Contains(body, "A waiting plan is lost when the server stops, so a restart causes this too") ||
		!strings.Contains(body, "Ask the agent to plan the change again") {
		t.Errorf("the page: status %d\n%s", status, body)
	}
	for what, msg := range map[string]string{
		"why":   callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": waiting.ProposalHash}),
		"apply": callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": waiting.ProposalHash}),
	} {
		if !strings.Contains(msg, "a waiting plan is lost when the server stops") {
			t.Errorf("%s: %s", what, msg)
		}
	}

	if status, body := getPage(t, h.pageOf(approved.ProposalHash)); status != http.StatusOK || !strings.Contains(body, "Approved: a change to payments") || !strings.Contains(body, "add b") {
		t.Errorf("the approved plan: status %d\n%s", status, body)
	}
	if w := h.why(t, map[string]any{"subject": approved.ProposalHash}); w.Verdict != verdictApproved {
		t.Errorf("why on the approved plan: %s: %s", w.Verdict, w.VerdictWhy)
	}
	if out := h.apply(t, approved.ProposalHash); out.Outcome != "applied" {
		t.Errorf("the approved plan: outcome %q", out.Outcome)
	}
	if out := h.apply(t, h.planApproved(t, createWidget("c"))); out.Outcome != "applied" {
		t.Errorf("planned again: outcome %q", out.Outcome)
	}
}

// TestMCPPlan_SaysAWaitingPlanCanBeLost: while it waits, plan, the page and
// apply's refusal say what happens to it if the server stops.
func TestMCPPlan_SaysAWaitingPlanCanBeLost(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	if !strings.Contains(p.Next, "is lost if the server stops") {
		t.Errorf("next: %s", p.Next)
	}
	if _, body := getPage(t, p.ApprovalURL); !strings.Contains(body, "This plan waits here only while the server that made it is running") {
		t.Errorf("the page:\n%s", body)
	}
	if msg := callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": p.ProposalHash}); !strings.Contains(msg, "The plan is lost if this server stops before it is approved") {
		t.Errorf("apply: %s", msg)
	}
}

// TestMCPPlan_DropsPlansTheLedgerHasMovedPast: from memory, as from the
// directory. One dropped while its page is open cannot be approved, with
// its file put back or not.
func TestMCPPlan_DropsPlansTheLedgerHasMovedPast(t *testing.T) {
	h := newChangeHarness(t)
	held := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := slices.Sorted(slices.Values(h.served.byName["payments"].waitingPlans(t))); !slices.Equal(got, want) {
			t.Fatalf("the server holds %v, want %v", got, want)
		}
	}
	a, b := h.plan(t, createWidget("a")), h.plan(t, createWidget("b"))
	held(a.ProposalHash, b.ProposalHash)
	file := planBytes(t, h.root, a.ProposalHash)
	_, body := getPage(t, a.ApprovalURL)
	rh, token, _ := formOf(t, body)

	h.approve(t, b.ApprovalURL)
	held(a.ProposalHash)
	c := h.plan(t, createWidget("c"))
	held(c.ProposalHash)

	writeFile(t, planFilePath(h.root, a.ProposalHash), string(file))
	head := ledgerHead(t, h.root)
	status, body := postApproval(t, a.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil)
	if status != http.StatusNotFound || !strings.Contains(body, notMadeHere) || ledgerHead(t, h.root) != head {
		t.Errorf("approving a dropped plan: status %d\n%s", status, body)
	}

	// The CLI moves the ledger as well.
	ubx(t, "ship", c.ProposalHash, "--yes", "--provider", fakeProviderBinary, "--ledger-dir", h.root)
	d := h.plan(t, createWidget("d"))
	held(d.ProposalHash)
}
