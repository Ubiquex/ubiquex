package cli

import (
	"context"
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
// return for the neighbour, and nothing else.
func crossFromTools(t *testing.T, session *mcp.ClientSession, neighbour string) (intent map[string]any, address string, value string) {
	t.Helper()
	description := toolDescription(t, session, "stacks")
	examples := regexp.MustCompile(`\{"\$cross": \{[^{}]*\}\}`).FindAllString(description, -1)
	if len(examples) != 1 || examples[0] != crossExample {
		t.Fatalf("stacks' description should give the $cross syntax exactly once, got %q", examples)
	}

	var listed stacksJSON
	callToolJSON(t, session, "stacks", map[string]any{}, &listed)
	var ledger string
	for _, s := range listed.Stacks {
		if s.Name == neighbour {
			ledger, address = s.Ledger, s.Resources[0]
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

	filled := strings.NewReplacer("<stack>.<type>.<name>", address, "<attribute>", attribute, "<ledger>", ledger).Replace(examples[0])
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

// TestMCPStacks_CrossExamplePlans: the $cross example in stacks'
// description, filled in from what the tools return, plans a change that
// reads the neighbour's resource, whether each of the two stacks keeps its
// ledger in its root or in a remote store. The plan can then be approved,
// which opens the pin.
func TestMCPStacks_CrossExamplePlans(t *testing.T) {
	local, _ := servedFixtureStack(t)
	remote, _ := remoteStacks(t, "payments", "billing")
	payments := map[string]string{"git-local": local, "remote": remote["payments"]}
	billing := map[string]string{"git-local": billingStack(t), "remote": remote["billing"]}
	for planner, root := range payments {
		for target, neighbour := range billing {
			t.Run(planner+" reads "+target, func(t *testing.T) {
				h := newChangeHarnessForRoots(t, root, neighbour)
				intent, address, value := crossFromTools(t, h.session, "billing")
				p := h.plan(t, intent)
				requireCrossPlanned(t, root, p, address, value)
				h.approve(t, p.ApprovalURL)
			})
		}
	}
}

// TestMCPStacks_LedgerHasNoCredentials: the store address in billing's
// config has a user and password, an endpoint with one, and a parameter
// nothing knows. None of it comes back, and the address that does is the
// one a $cross needs, from the plan to its approval.
func TestMCPStacks_LedgerHasNoCredentials(t *testing.T) {
	roots, _ := remoteStacks(t, "payments", "billing")
	store := "mem://AKIAEXAMPLE:hunter2@acme-ledger/prod?region=eu-west-1&endpoint=" + url.QueryEscape("https://minio:hunter2@store.internal:9000") + "&session_token=hunter2"
	writeConfig(t, roots["billing"], "stack = \"billing\"\n\n[ledger]\nstore = \""+store+"\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
	h := newChangeHarnessForRoots(t, roots["payments"], roots["billing"])

	text := toolTextContent(t, callTool(t, h.session, "stacks", map[string]any{}))
	var listed stacksJSON
	if err := json.Unmarshal([]byte(text), &listed); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if got, want := listed.Stacks[0].Ledger, "mem://acme-ledger/prod/billing/?endpoint="+url.QueryEscape("https://store.internal:9000")+"&region=eu-west-1"; got != want {
		t.Errorf("billing's ledger is\n %s, want\n %s", got, want)
	}
	if strings.Contains(text, "hunter2") || strings.Contains(text, "AKIAEXAMPLE") {
		t.Errorf("stacks returns credentials: %s", text)
	}

	intent, address, value := crossFromTools(t, h.session, "billing")
	p := h.plan(t, intent)
	requireCrossPlanned(t, roots["payments"], p, address, value)
	draft, err := readPlanFile(roots["payments"], p.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(draft); strings.Contains(string(b), "hunter2") {
		t.Errorf("the plan holds credentials: %s", b)
	}
	h.approve(t, p.ApprovalURL)

	// A ledger that is not billing's is refused with the address that is.
	msg := callToolError(t, h.session, "plan", map[string]any{"stack": "payments", "intent": crossIntent(roots["billing"])})
	if !strings.Contains(msg, "ledger_dir "+listed.Stacks[0].Ledger) || strings.Contains(msg, "hunter2") {
		t.Errorf("the refusal: %s", msg)
	}
}

// TestMCP_ListsWhatStateFinds: whatever happened to a resource, stacks,
// state, scan, `ubx addresses` and `ubx status` list the same addresses,
// and state on each returns its state (UBI-336).
func TestMCP_ListsWhatStateFinds(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}}, live: func(_ context.Context, lookup string) (string, error) { return `{"id":"x"}`, nil }}
	root, session := serveLive(t, l)
	widget := func(name string) core.Address { return paymentsAddr("fake_widget", name) }
	adopted := func(name string) { adopt(t, root, widget(name), `{"id":"`+name+`"}`, `{"id":"`+name+`"}`) }
	destroy := func(name string) {
		shipDestroyWith(t, core.Open(root), widget(name), json.RawMessage(`{"id":"`+name+`"}`), &core.ProviderRef{Source: "one"}, json.RawMessage(`{"id":"`+name+`"}`))
	}
	change := map[string]json.RawMessage{"note": json.RawMessage(`"new"`)}
	readsDataSource := func(name string) string {
		p := stackChange("payments", ledgerHead(t, root), "reader-of-"+name)
		p.Resolution.Inputs = []core.ResolutionInput{{Kind: "data_source", Resource: "payments.fake_ami." + name, ObservedHash: "sha256:01", Lookup: json.RawMessage(`{"id":"ami"}`)}}
		if _, err := core.Accept(core.Open(root), p); err != nil {
			t.Fatal(err)
		}
		return ledgerHead(t, root)
	}

	createdBy(t, root, "created", "one", "")
	adopted("adopted")
	adopted("b")
	recordApply(t, root, appendDelta(t, root, core.KindChange, core.Delta{Modifies: []core.Modification{{Target: widget("b"), After: change}}}),
		"applied", map[string]core.ResourceState{"b": core.ResourceApplied})
	adopted("drifted")
	appendDelta(t, root, core.KindDriftAdopt, core.Delta{Modifies: []core.Modification{{Target: widget("drifted"), After: change}}})
	adopted("destroyed")
	destroy("destroyed")
	createdBy(t, root, "recreated", "one", "")
	destroy("recreated")
	createdBy(t, root, "recreated", "one", "")
	readsDataSource("unapplied")
	appendDelta(t, root, core.KindChange, core.Delta{Creates: []json.RawMessage{widgetNode("never", `{"name":"never"}`)}})
	// Named again by an input after it was destroyed.
	p := stackChange("payments", ledgerHead(t, root), "unrelated")
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "cross_stack_orphan_check", Resource: "payments.fake_widget.destroyed"}}
	if _, err := core.Accept(core.Open(root), p); err != nil {
		t.Fatal(err)
	}

	want := "adopted b created drifted recreated"
	names := func(addresses []string) string {
		for i, a := range addresses {
			addresses[i] = strings.TrimPrefix(a, "payments.fake_widget.")
		}
		return strings.Join(addresses, " ")
	}
	var listed stacksJSON
	callToolJSON(t, session, "stacks", map[string]any{"include_destroyed": true}, &listed)
	if d := listed.Stacks[0].Destroyed; len(d) != 1 || d[0].Address != "payments.fake_widget.destroyed" {
		t.Errorf("destroyed: %+v", d)
	}
	for _, address := range listed.Stacks[0].Resources {
		var held stateJSON
		callToolJSON(t, session, "state", map[string]any{"stack": "payments", "address": address}, &held)
		if len(held.State) == 0 || string(held.State) == "null" {
			t.Errorf("state on %s returns no state", address)
		}
	}

	fromStatus := func(s statusJSON) (out []string) {
		for _, r := range s.Resources {
			out = append(out, r.Address.Stack+"."+r.Address.Type+"."+r.Address.Name)
		}
		return out
	}
	var whole stateJSON
	callToolJSON(t, session, "state", map[string]any{"stack": "payments"}, &whole)
	scanned, _ := scanCall(t, session, nil)
	var fromScan []string
	for _, r := range scanned.Resources {
		fromScan = append(fromScan, r.Address)
	}
	cli := func(into any, args ...string) {
		t.Helper()
		out, err := runUbx(t, nil, append(args, "--ledger-dir", root, "--json")...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if err := json.Unmarshal([]byte(out), into); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	var status statusJSON
	cli(&status, "status")
	var inventory addressesJSON
	cli(&inventory, "addresses")
	var fromAddresses []string
	for _, e := range inventory.Entries {
		fromAddresses = append(fromAddresses, e.Address.Stack+"."+e.Address.Type+"."+e.Address.Name)
	}
	for what, got := range map[string][]string{
		"stacks": listed.Stacks[0].Resources, "state": fromStatus(whole.statusJSON), "scan": fromScan,
		"ubx status": fromStatus(status), "ubx addresses": fromAddresses,
	} {
		if g := names(got); g != want {
			t.Errorf("%s lists %q, want %q", what, g, want)
		}
	}
}

// TestMCPState_LeavesDriftToScan: the resource has drifted. state reports
// what the ledger holds and claims no comparison; scan, which its
// description names, is the one that finds it.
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
}
