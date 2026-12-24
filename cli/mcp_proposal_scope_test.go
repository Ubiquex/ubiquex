package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-332, ADR 0010's 2026-12-24 amendment: a proposal id is a name, so
// it resolves among the named stack's proposals or is refused, in the
// words used for an id that exists nowhere.
//
// MCP serves no ledger whose chain holds a second stack (ADR 0011), but
// the filter is still reached: billing's plan files can be in payments'
// plans directory, and billing's entries can be in payments' ledger
// directory without being on its chain, as a merge or a restored head
// leaves them. Read finds those by id like any other.

// nobodysID is a well-formed proposal id that is in no ledger.
var nobodysID = strings.Repeat("e", 64)

// stackChange is an unaccepted proposal of stack creating one fake_widget
// called name.
func stackChange(stack, parent, name string) *core.Proposal {
	return &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         stack,
		Parent:        parent,
		Kind:          core.KindChange,
		Intent:        core.Intent{Summary: "add " + stack + " " + name},
		Delta: core.Delta{Creates: []json.RawMessage{json.RawMessage(fmt.Sprintf(
			`{"stack":%q,"type":"fake_widget","name":%q,"config":{"name":%q}}`, stack, name, name))}},
		Resolution:  core.Resolution{ResolvedAt: "2026-12-20T00:00:00Z"},
		CostDelta:   core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius: core.BlastRadius{Creates: 1},
		Status:      core.StatusDraft,
	}
}

func ledgerHead(t *testing.T, root string) string {
	t.Helper()
	head, err := core.Open(root).Head()
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// approveOnLoopback appends a change of stack to root's ledger, approved
// the way the page does it: rendered, stored and accepted. Not applied.
func approveOnLoopback(t *testing.T, root, stack, name string) string {
	t.Helper()
	l := core.Open(root)
	p := stackChange(stack, ledgerHead(t, root), name)
	rh, _, err := l.StageRender(p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := core.AcceptFromLoopback(l, p, rh)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// savePlan writes p to root's plans directory, as `ubx plan` run there
// with that stack would.
func savePlan(t *testing.T, root string, p *core.Proposal) string {
	t.Helper()
	hash, err := core.Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writePlanFile(root, hash, data); err != nil {
		t.Fatal(err)
	}
	return hash
}

// billingIn puts billing in root's ledger directory and plans directory in
// every form an id can name: an approved change, a record-only adoption,
// and a pending plan on the current head. The two entries are not on the
// chain: root's head is put back to what it was.
func billingIn(t *testing.T, root string) map[string]string {
	t.Helper()
	lock := filepath.Join(root, ".ubx", "ledger.lock")
	head, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	approved := approveOnLoopback(t, root, "billing", "invoice")
	adoption := stackChange("billing", ledgerHead(t, root), "adopted")
	adoption.Kind = core.KindAdoption
	adoption.BlastRadius = core.BlastRadius{}
	adoption.Delta.Creates = []json.RawMessage{json.RawMessage(`{"stack":"billing","type":"fake_widget","name":"adopted","state":{"id":"a-1","name":"adopted"}}`)}
	recorded, err := core.Accept(core.Open(root), adoption)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, lock, string(head))
	return map[string]string{
		"approved change":      approved,
		"record-only adoption": recorded.ID,
		"pending plan":         savePlan(t, root, stackChange("billing", ledgerHead(t, root), "waiting")),
	}
}

func TestMCPApply_AnotherStacksProposalIsRefused(t *testing.T) {
	g := newApplyGate(t)
	ids := billingIn(t, g.root)

	refusal := func(id string) string {
		msg := callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": id})
		return strings.ReplaceAll(msg, id, "<id>")
	}
	before := snapshot(t, g.root)
	want := refusal(nobodysID)
	for what, id := range ids {
		if got := refusal(id); got != want {
			t.Errorf("billing's %s is refused differently from an unknown id:\n%s\n%s", what, got, want)
		}
		attempts, err := core.Open(g.root).ApplyAttempts(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 0 {
			t.Errorf("a refused apply of billing's %s wrote %d apply record(s)", what, len(attempts))
		}
	}
	if strings.Contains(want, "billing") {
		t.Errorf("the refusal names the other stack: %s", want)
	}
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s) for refused applies", n)
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("refused applies changed the stack root: %v", got)
	}

	// The same server, ledger and provider do apply payments' own change,
	// so the refusals are about the stack.
	own := approveOnLoopback(t, g.root, "payments", "own")
	var out applyJSON
	callToolJSON(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": own}, &out)
	if out.Outcome != "applied" || g.launches(t) == 0 {
		t.Fatalf("payments' own change: outcome %q with %d provider launch(es)", out.Outcome, g.launches(t))
	}
}

func TestMCPWhy_AnotherStacksProposalIsNotFound(t *testing.T) {
	root, _ := servedFixtureStack(t)
	ids := billingIn(t, root)
	h := newChangeHarnessFor(t, root, "")

	refusal := func(tool, id string, args map[string]any) string {
		args["stack"] = "payments"
		return strings.ReplaceAll(callToolError(t, h.session, tool, args), id, "<id>")
	}
	// Full ids and prefixes.
	for _, n := range []int{64, 12, 8} {
		want := refusal("why", nobodysID[:n], map[string]any{"subject": nobodysID[:n]})
		if strings.Contains(want, "billing") {
			t.Errorf("the refusal names the other stack: %s", want)
		}
		for what, id := range ids {
			if got := refusal("why", id[:n], map[string]any{"subject": id[:n]}); got != want {
				t.Errorf("why on billing's %s (%d characters) is refused differently from an unknown id:\n%s\n%s", what, n, got, want)
			}
		}
	}

	// ubx_why had the same gap, for the full ids it takes.
	want := refusal("ubx_why", nobodysID, map[string]any{"query": nobodysID})
	for what, id := range ids {
		if got := refusal("ubx_why", id, map[string]any{"query": id}); got != want {
			t.Errorf("ubx_why on billing's %s is refused differently from an unknown id:\n%s\n%s", what, got, want)
		}
	}

	// payments' own ids still resolve in both, in the same ledger.
	own := approveOnLoopback(t, root, "payments", "own")
	for _, subject := range []string{own, own[:12]} {
		if w := h.why(t, map[string]any{"subject": subject}); w.Verdict != verdictApproved || w.Subject.Proposal != own {
			t.Errorf("why %s on payments' own proposal: %+v", subject, w)
		}
	}
	if res := callTool(t, h.session, "ubx_why", map[string]any{"stack": "payments", "query": own}); res.IsError {
		t.Errorf("ubx_why on payments' own proposal: %s", toolTextContent(t, res))
	}
}

// collide finds two proposals, one from each maker, whose ids share their
// first minRefLen characters. Both lists grow together, so with 16^4
// prefixes it takes a few hundred of each.
func collide(t *testing.T, a, b func(name string) *core.Proposal) (pa, pb *core.Proposal, prefix string) {
	t.Helper()
	seenA, seenB := map[string]*core.Proposal{}, map[string]*core.Proposal{}
	for i := 0; i < 20000; i++ {
		x, y := a(fmt.Sprintf("a%d", i)), b(fmt.Sprintf("b%d", i))
		hx, err := core.Hash(x)
		if err != nil {
			t.Fatal(err)
		}
		hy, err := core.Hash(y)
		if err != nil {
			t.Fatal(err)
		}
		hx, hy = hx[:minRefLen], hy[:minRefLen]
		seenA[hx], seenB[hy] = x, y
		if m := seenB[hx]; m != nil {
			return x, m, hx
		}
		if m := seenA[hy]; m != nil {
			return m, y, hy
		}
	}
	t.Fatal("no two ids share a prefix")
	return nil, nil, ""
}

// TestMCPWhy_AnotherStacksPrefixIsNotAmbiguous: a prefix payments' and
// billing's proposals share means payments' one, whichever of the two is
// in the ledger and whichever is a plan file. Two of payments' own are
// still ambiguous. With billing in the ledger MCP refuses the call, so
// every case asks resolveServedRef directly, and why as well where the
// ledger is payments' alone.
func TestMCPWhy_AnotherStacksPrefixIsNotAmbiguous(t *testing.T) {
	for _, c := range []struct {
		name, ledger, plan string
		ambiguous          bool
	}{
		{"billing in the ledger, payments pending", "billing", "payments", false},
		{"payments in the ledger, billing pending", "payments", "billing", false},
		{"both payments'", "payments", "payments", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, _ := servedFixtureStack(t)
			head := ledgerHead(t, root)
			h := newChangeHarnessFor(t, root, "")
			served, err := loadServedStacks([]string{root}, &strings.Builder{})
			if err != nil {
				t.Fatal(err)
			}
			entry, plan, prefix := collide(t,
				func(name string) *core.Proposal { return stackChange(c.ledger, head, name) },
				func(name string) *core.Proposal { return stackChange(c.plan, head, name) })
			accepted, err := core.Accept(core.Open(root), entry)
			if err != nil {
				t.Fatal(err)
			}
			planHash := savePlan(t, root, plan)

			got, _, err := resolveServedRef(core.Open(root), served.byName["payments"], prefix)
			if c.ambiguous {
				if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), accepted.ID) || !strings.Contains(err.Error(), planHash) {
					t.Fatalf("two of payments' own proposals share %s: %v", prefix, err)
				}
				msg := callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": prefix})
				if !strings.Contains(msg, err.Error()) {
					t.Fatalf("why %s: %s, want %s", prefix, msg, err)
				}
				return
			}
			want := accepted.ID
			if c.plan == "payments" {
				want = planHash
			}
			if err != nil || got != want {
				t.Fatalf("%s resolved to %s (%v), want payments' own %s", prefix, got, err, want)
			}
			if c.ledger != "payments" {
				return
			}
			if w := h.why(t, map[string]any{"subject": prefix}); w.Subject.Proposal != want {
				t.Fatalf("why %s resolved to %s, want payments' own %s", prefix, w.Subject.Proposal, want)
			}
		})
	}
}

// TestMCPApproval_AnotherStacksProposalIsNotShown: the page under
// payments' name shows nothing of billing's, approved or pending, and
// answers as it does for a hash that is nobody's. Opening it stores no
// render either.
func TestMCPApproval_AnotherStacksProposalIsNotShown(t *testing.T) {
	root, _ := servedFixtureStack(t)
	ids := billingIn(t, root)
	h := newChangeHarnessFor(t, root, "")
	open := func(id string) (int, string) {
		status, body := getPage(t, h.page.URL()+"/approve/payments/"+id)
		return status, strings.ReplaceAll(body, id, "<id>")
	}

	before := snapshot(t, root)
	wantStatus, want := open(nobodysID)
	if wantStatus != http.StatusNotFound || strings.Contains(want, "billing") {
		t.Fatalf("an unknown hash: status %d\n%s", wantStatus, want)
	}
	for what, id := range ids {
		if status, body := open(id); status != wantStatus || body != want {
			t.Errorf("billing's %s under payments' name: status %d\n%s", what, status, body)
		}
	}
	if got := changed(before, snapshot(t, root)); len(got) != 0 {
		t.Errorf("opening the page changed the stack root: %v", got)
	}

	// payments' own approved proposal still shows what was approved.
	own := approveOnLoopback(t, root, "payments", "own")
	if status, body := open(own); status != http.StatusOK || !strings.Contains(body, "Approved: a change to payments") || !strings.Contains(body, "add payments own") {
		t.Errorf("payments' own approved proposal: status %d\n%s", status, body)
	}
}

// TestMCP_ProposalScope_BothStacksServed: with both stacks served, each
// from its own ledger, the stack named in the call decides. Each
// stack's provider logs its own launches, so a change run with the other
// stack's provider would show.
func TestMCP_ProposalScope_BothStacksServed(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := t.TempDir()
	logs := t.TempDir()
	launches := func(stack string) int {
		b, err := os.ReadFile(filepath.Join(logs, stack))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(b), "launch\n")
	}
	roots := map[string]string{"payments": payments, "billing": billing}
	for stack, root := range roots {
		wrapper := filepath.Join(logs, stack+"-provider")
		script := "#!/bin/sh\necho launch >> '" + filepath.Join(logs, stack) + "'\nexec '" + fakeProviderBinary + "' \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, root, "stack = \""+stack+"\"\n\n[provider]\npath = \""+wrapper+"\"\n")
	}
	ids := map[string]string{}
	for _, stack := range []string{"payments", "billing"} {
		ids[stack] = approveOnLoopback(t, roots[stack], stack, "shared")
	}
	h := newChangeHarnessForRoots(t, payments, billing)

	other := map[string]string{"payments": "billing", "billing": "payments"}
	for stack := range roots {
		foreign := ids[other[stack]]
		for tool, field := range map[string]string{"apply": "proposal_hash", "why": "subject", "ubx_why": "query"} {
			got := strings.ReplaceAll(callToolError(t, h.session, tool, map[string]any{"stack": stack, field: foreign}), foreign, "<id>")
			want := strings.ReplaceAll(callToolError(t, h.session, tool, map[string]any{"stack": stack, field: nobodysID}), nobodysID, "<id>")
			if got != want {
				t.Errorf("%s {stack: %s} on %s's id is refused differently from an unknown id:\n%s\n%s", tool, stack, other[stack], got, want)
			}
		}
		if status, _ := getPage(t, h.page.URL()+"/approve/"+stack+"/"+foreign); status != http.StatusNotFound {
			t.Errorf("the page under %s shows %s's proposal: status %d", stack, other[stack], status)
		}
	}
	if launches("payments")+launches("billing") != 0 {
		t.Fatal("a refused apply started a provider")
	}

	for _, stack := range []string{"payments", "billing"} {
		if w := h.why(t, map[string]any{"stack": stack, "subject": ids[stack]}); w.Verdict != verdictApproved {
			t.Errorf("why {stack: %s} on its own id: %+v", stack, w)
		}
		was := launches(other[stack])
		var out applyJSON
		callToolJSON(t, h.session, "apply", map[string]any{"stack": stack, "proposal_hash": ids[stack]}, &out)
		if out.Outcome != "applied" || launches(stack) == 0 || launches(other[stack]) != was {
			t.Errorf("apply {stack: %s} on its own id: outcome %q, launches %s=%d %s=%d", stack, out.Outcome,
				stack, launches(stack), other[stack], launches(other[stack]))
		}
	}
}
