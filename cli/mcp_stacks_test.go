package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-309: what stacks and state need before `ubx addresses` and
// `ubx status` can go.

func toolDescription(t *testing.T, session *mcp.ClientSession, name string) string {
	t.Helper()
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool.Description
		}
	}
	t.Fatalf("%s is not listed", name)
	return ""
}

// destroyViaCLI destroys addr in root's ledger and returns the proposal
// that did.
func destroyViaCLI(t *testing.T, root, addr string) string {
	t.Helper()
	out, err := runUbx(t, nil, "terminate", addr, "--provider", fakeProviderBinary, "--ledger-dir", root)
	if err != nil {
		t.Fatalf("terminate %s: %v\n%s", addr, err, out)
	}
	hash := mustExtractPlanHash(t, root, out)
	if out, err := runUbx(t, nil, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", root, "--yes", "--confirm-destroys"); err != nil {
		t.Fatalf("ship %s: %v\n%s", hash, err, out)
	}
	return hash
}

func TestMCPStacks_IncludeDestroyed(t *testing.T) {
	root, fixture := servedFixtureStack(t)
	seed := func(name string) string { return seedShippedWidget(t, root, "payments", name) }
	gone, back, twice, approved := seed("gone"), seed("back"), seed("twice"), seed("approved")
	goneBy := destroyViaCLI(t, root, gone)
	destroyViaCLI(t, root, back)
	seed("back")
	destroyViaCLI(t, root, twice)
	seed("twice")
	twiceBy := destroyViaCLI(t, root, twice)

	h := newChangeHarnessForRoots(t, root, billingStack(t))
	pending := h.plan(t, destroyIntent(approved))
	_, body := getPage(t, pending.ApprovalURL)
	rh, token, _ := formOf(t, body)
	if status, page := postApproval(t, pending.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}, nil); status != http.StatusSeeOther {
		t.Fatalf("approving the destroy: status %d\n%s", status, page)
	}
	before := snapshot(t, root)

	list := func(args map[string]any) (stacksJSON, string) {
		t.Helper()
		text := toolTextContent(t, callTool(t, h.session, "stacks", args))
		var out stacksJSON
		if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Stacks) != 2 || out.Stacks[1].Name != "payments" {
			t.Fatalf("stacks %v: %v\n%s", args, err, text)
		}
		return out, text
	}
	live := fmt.Sprint([]string{approved, back, fixture})
	for _, args := range []map[string]any{{}, {"include_destroyed": false}} {
		out, text := list(args)
		if got := fmt.Sprint(out.Stacks[1].Resources); got != live {
			t.Errorf("stacks %v lists %s, want %s", args, got, live)
		}
		if strings.Contains(text, "destroyed") {
			t.Errorf("stacks %v mentions destroyed addresses:\n%s", args, text)
		}
	}

	out, text := list(map[string]any{"include_destroyed": true})
	if got := fmt.Sprint(out.Stacks[1].Resources); got != live {
		t.Errorf("with include_destroyed, live is %s, want %s", got, live)
	}
	if got, want := fmt.Sprint(out.Stacks[1].Destroyed), fmt.Sprint([]destroyedJSON{{gone, goneBy}, {twice, twiceBy}}); got != want {
		t.Errorf("destroyed:\n got %s\nwant %s", got, want)
	}
	if out.Stacks[1].Head != ledgerHead(t, root) {
		t.Errorf("head %s, want %s", out.Stacks[1].Head, ledgerHead(t, root))
	}
	// billing has destroyed nothing, and says so rather than nothing.
	if !strings.Contains(text, `"destroyed":[]`) {
		t.Errorf("billing's empty list is missing:\n%s", text)
	}
	if got := changed(before, snapshot(t, root)); len(got) != 0 {
		t.Errorf("stacks changed the stack root: %v", got)
	}
	if w := h.why(t, map[string]any{"subject": goneBy}); len(w.Records) != 1 {
		t.Errorf("why on the id stacks gave: %+v", w)
	}

	// The approved destroy counts once it has been applied.
	var applied applyJSON
	callToolJSON(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": pending.ProposalHash}, &applied)
	out, text = list(map[string]any{"include_destroyed": true})
	if d := out.Stacks[1].Destroyed; len(d) != 3 || d[0] != (destroyedJSON{approved, pending.ProposalHash}) || strings.Contains(fmt.Sprint(out.Stacks[1].Resources), approved) {
		t.Errorf("after the apply:\n%s", text)
	}
}

// crossFromTools does what an agent does with the $cross example in stacks'
// description: it fills the placeholders in from what stacks and state
// return for the neighbour, and nothing else. edit is applied to the
// example first.
func crossFromTools(t *testing.T, session *mcp.ClientSession, neighbour string, edit func(string) string) (intent map[string]any, address string, value string) {
	t.Helper()
	description := toolDescription(t, session, "stacks")
	examples := regexp.MustCompile(`\{"\$cross": \{[^{}]*\}\}`).FindAllString(description, -1)
	if len(examples) != 1 || examples[0] != crossExample {
		t.Fatalf("stacks' description should give the $cross syntax exactly once, got %q", examples)
	}

	var listed stacksJSON
	callToolJSON(t, session, "stacks", map[string]any{}, &listed)
	var root string
	for _, s := range listed.Stacks {
		if s.Name == neighbour {
			root, address = s.Root, s.Resources[0]
		}
	}
	var held stateJSON
	callToolJSON(t, session, "state", map[string]any{"stack": neighbour, "address": address}, &held)
	var attributes map[string]any
	if err := json.Unmarshal(held.State, &attributes); err != nil {
		t.Fatal(err)
	}
	const attribute = "name"
	value, ok := attributes[attribute].(string)
	if !ok || value == "" {
		t.Fatalf("%s has no name: %s", address, held.State)
	}

	filled := strings.NewReplacer("<stack>.<type>.<name>", address, "<attribute>", attribute, "<root>", root, "<stack>", neighbour).Replace(edit(examples[0]))
	var marker map[string]any
	if err := json.Unmarshal([]byte(filled), &marker); err != nil || strings.Contains(filled, "<") {
		t.Fatalf("the example filled in is %s: %v", filled, err)
	}
	return map[string]any{
		"intent": map[string]any{"summary": "a widget named after another stack's"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "reader", "op": "create",
			"config": map[string]any{"name": marker}}},
	}, address, value
}

func unedited(s string) string { return s }

// requireCrossPlanned reads the plan back: it carries the neighbour's value
// and a pin on the neighbour's resource.
func requireCrossPlanned(t *testing.T, root string, out planJSON, address, value string) {
	t.Helper()
	draft, err := readPlanFile(root, out.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	var pin *core.ResolutionInput
	for i, in := range draft.Resolution.Inputs {
		if in.Kind == "cross_stack_pin" {
			pin = &draft.Resolution.Inputs[i]
		}
	}
	if pin == nil || pin.Resource != address || len(draft.Delta.Creates) != 1 || !strings.Contains(string(draft.Delta.Creates[0]), value) {
		t.Errorf("want %s's name %q in the create and a pin on it, got pin %+v and creates %s", address, value, pin, draft.Delta.Creates)
	}
}

// TestMCPStacks_CrossExamplePlans: payments and billing have their own
// roots and ledgers. The $cross example in stacks' description, filled in
// from what the tools return, plans a change in payments that reads
// billing's resource.
func TestMCPStacks_CrossExamplePlans(t *testing.T) {
	root, _ := servedFixtureStack(t)
	h := newChangeHarnessForRoots(t, root, billingStack(t))
	intent, address, value := crossFromTools(t, h.session, "billing", unedited)
	requireCrossPlanned(t, root, h.plan(t, intent), address, value)
}

// TestMCPStacks_CrossExamplePlansWithARemoteStore: a stack in a remote
// store has no ledger at its root. The refusal is the one the description
// describes, and what the description says to write instead is planned.
func TestMCPStacks_CrossExamplePlansWithARemoteStore(t *testing.T) {
	roots, _ := remoteStacks(t, "payments", "billing")
	h := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])
	intent, _, _ := crossFromTools(t, h.session, "billing", unedited)
	if msg := callToolError(t, h.session, "plan", map[string]any{"stack": "payments", "intent": intent}); !strings.Contains(msg, "not stack billing's ledger") {
		t.Errorf("the root of a remote stack: %s", msg)
	}

	const instead = `"stack": "<stack>"`
	if d := toolDescription(t, h.session, "stacks"); !strings.Contains(d, "write "+instead+" in place of ledger_dir") {
		t.Fatalf("stacks' description does not give the other form:\n%s", d)
	}
	intent, address, value := crossFromTools(t, h.session, "billing", func(s string) string {
		return strings.Replace(s, `"ledger_dir": "<root>"`, instead, 1)
	})
	requireCrossPlanned(t, roots["payments"], h.plan(t, intent), address, value)
}

// TestMCPState_LeavesDriftToScan: the resource has drifted. state reports
// what the ledger holds and claims no comparison; scan, which its
// description names, is the one that finds it. Neither description leans on
// a tool that is going away (UBI-311).
func TestMCPState_LeavesDriftToScan(t *testing.T) {
	g := scanFixture(t)
	const address = "payments.fake_widget.retagged"
	launched := g.launches(t)
	var held stateJSON
	callToolJSON(t, g.session, "state", map[string]any{"stack": "payments", "address": address}, &held)
	if held.DriftChecked || held.Summary.Drifted != 0 || !strings.Contains(string(held.State), `"prod"`) {
		t.Errorf("state: %+v\n%s", held.statusJSON, held.State)
	}
	for _, r := range held.Resources {
		if r.Status != "" {
			t.Errorf("state gives %v a status: %q", r.Address, r.Status)
		}
	}
	if n := g.launches(t) - launched; n != 0 {
		t.Errorf("state started the provider %d time(s)", n)
	}
	if out, text := scanCall(t, g.session, map[string]any{"address": address}); out.Summary.Drifted != 1 {
		t.Errorf("scan: %s", text)
	}
	for _, tool := range []string{"stacks", "state"} {
		if d := toolDescription(t, g.session, tool); strings.Contains(d, "ubx_") {
			t.Errorf("%s's description refers to an older tool:\n%s", tool, d)
		}
	}
}
