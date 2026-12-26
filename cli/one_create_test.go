package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-348: one resource per address, and nothing accepted unseen.

func createB(name string) map[string]any {
	return map[string]any{
		"intent":    map[string]any{"summary": "add b as " + name},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": name}}},
	}
}

func (g *applyGate) providerPath() string {
	return filepath.Join(filepath.Dir(g.launchLog), "provider")
}

// refusedEverywhere: neither apply nor `ubx ship` runs the accepted
// proposal id. Both say wants, and neither starts a provider.
func (g *applyGate) refusedEverywhere(t *testing.T, id string, code int, wants ...string) {
	t.Helper()
	g.refused(t, id, wants...)
	_, err := runUbx(t, nil, "ship", id, "--yes", "--provider", g.providerPath(), "--ledger-dir", g.root)
	if exitCode(err) != code {
		t.Errorf("ubx ship: exit code %d, want %d: %v", exitCode(err), code, err)
	}
	saysAll(t, "ubx ship", errText(err), wants)
	if n := g.launches(t); n != 0 {
		t.Errorf("ubx ship started the provider %d time(s)", n)
	}
}

// madeAtProvider is the widgets the provider holds.
func madeAtProvider(t *testing.T) string {
	t.Helper()
	var names []string
	for path := range snapshot(t, os.Getenv("FAKEPROVIDER_STATE_DIR")) {
		names = append(names, strings.TrimSuffix(path, ".msgpack"))
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// TestTwoApprovedCreates_OnlyOneIsApplied: both are honest, and approved
// before either is applied. Whichever is applied first stops the other.
func TestTwoApprovedCreates_OnlyOneIsApplied(t *testing.T) {
	for name, first := range map[string]int{"in the order planned": 0, "the newer first": 1} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			made := []string{"b-one", "b-two"}
			ids := []string{g.planApproved(t, createB(made[0])), g.planApproved(t, createB(made[1]))}
			if out := g.apply(t, ids[first]); out.Outcome != "applied" {
				t.Fatalf("outcome %q: %+v", out.Outcome, out.ApplyRecord)
			}
			g.refusedEverywhere(t, ids[1-first], 1, "payments.fake_widget.b: it creates the resource, and", ids[first], "Plan the change again")
			if got := madeAtProvider(t); got != made[first] {
				t.Errorf("the provider holds %q, want %q", got, made[first])
			}
			if out := g.apply(t, ids[first]); out.Outcome != "already_applied" {
				t.Errorf("the one that was applied, again: %q", out.Outcome)
			}
		})
	}
}

// TestApprovedCreate_StoppedByAnAdoption: something else can make the
// address live too.
func TestApprovedCreate_StoppedByAnAdoption(t *testing.T) {
	g := newApplyGate(t)
	id := g.planApproved(t, createB("b"))
	adopt(t, g.root, paymentsAddr("fake_widget", "b"), `{"id":"found","name":"found","tags":{}}`, `{"id":"found","name":"found"}`)
	g.refusedEverywhere(t, id, 1, "payments.fake_widget.b", ledgerHead(t, g.root))
	if got := madeAtProvider(t); got != "" {
		t.Errorf("the provider holds %q", got)
	}
}

// TestApprovedCreate_ResumesWhatItCreatedItself: what the first call made is
// not held against the second, though it is against any other change.
func TestApprovedCreate_ResumesWhatItCreatedItself(t *testing.T) {
	g := newApplyGate(t)
	other := g.planApproved(t, createB("b-other"))
	hash := g.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "b, then last"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "b"}},
			map[string]any{"type": "fake_widget", "name": "last", "op": "create", "config": map[string]any{"name": "last"}, "depends_on": []any{"payments.fake_widget.b"}},
		},
	})
	unblock := blockCreate(t, "last")
	if out := g.apply(t, hash); out.Outcome != "partially_applied" {
		t.Fatalf("fixture: outcome %q, want partially_applied: %+v", out.Outcome, out.ApplyRecord)
	}
	unblock()
	g.refusedEverywhere(t, other, 1, "payments.fake_widget.b", hash)
	ubx(t, "ship", hash, "--confirm-create-again", "payments.fake_widget.last", "--provider", g.providerPath(), "--ledger-dir", g.root)
	if got := madeAtProvider(t); got != "b last" {
		t.Errorf("the provider holds %q", got)
	}
}

// TestPlan_NamesApprovedChangesNotApplied: plan tells, and does not refuse.
func TestPlan_NamesApprovedChangesNotApplied(t *testing.T) {
	h := newChangeHarness(t)
	quiet := func(what string, p planJSON) {
		t.Helper()
		if len(p.UnappliedChanges) != 0 || strings.Contains(p.Next, "have not been applied yet") {
			t.Errorf("%s: %v, %s", what, p.UnappliedChanges, p.Next)
		}
	}
	quiet("nothing approved", h.plan(t, createB("b-waiting")))
	first := h.planApproved(t, createB("b-one"))
	quiet("another address", h.plan(t, createWidget("c")))

	second := h.plan(t, createB("b-two"))
	want := core.UnappliedChange{Address: "payments.fake_widget.b", Op: core.OpCreate, ProposalID: first}
	if !slices.Equal(second.UnappliedChanges, []core.UnappliedChange{want}) || !strings.Contains(second.Next, "proposal "+first+" is to create payments.fake_widget.b") {
		t.Errorf("got %v\n%s", second.UnappliedChanges, second.Next)
	}
	if status, _ := getPage(t, second.ApprovalURL); status != http.StatusOK {
		t.Errorf("the page does not offer it: status %d", status)
	}

	intent := filepath.Join(t.TempDir(), "intent.json")
	writeFile(t, intent, strings.Replace(intentDoc("create", "b-three", "prod"), `"name":"a"`, `"name":"b"`, 1))
	out := ubx(t, "plan", intent, "--provider", fakeProviderBinary, "--full-hashes", "--ledger-dir", h.root)
	if !strings.Contains(out, "already approved, and not applied yet:\n    payments.fake_widget.b: proposal "+first+" is to create it") {
		t.Errorf("ubx plan:\n%s", out)
	}

	// The same for what is there already.
	adopt(t, h.root, paymentsAddr("fake_widget", "d"), `{"id":"d","name":"d","tags":{}}`, `{"id":"d","name":"d"}`)
	rename := h.planApproved(t, renameWidget("d", "renamed"))
	remove := map[string]any{"intent": map[string]any{"summary": "remove d"}, "destroys": []any{"payments.fake_widget.d"}}
	destroy := h.planApproved(t, remove)
	third := h.plan(t, remove)
	both := []core.UnappliedChange{{Address: "payments.fake_widget.d", Op: core.OpModify, ProposalID: rename}, {Address: "payments.fake_widget.d", Op: core.OpDestroy, ProposalID: destroy}}
	if !slices.Equal(third.UnappliedChanges, both) {
		t.Errorf("got %+v", third.UnappliedChanges)
	}
	saysAll(t, "next", third.Next, []string{"proposal " + rename + " is to modify payments.fake_widget.d", "proposal " + destroy + " is to destroy payments.fake_widget.d"})
}

// twoEntries is every kind of proposal with two entries for one address,
// made from honest plans, by what a refusal says of it.
var twoEntries = map[string]func(t *testing.T, g *applyGate) *core.Proposal{
	"two entries for payments.fake_widget.new, one that creates it and one that creates it": func(t *testing.T, g *applyGate) *core.Proposal {
		p := g.planFor(t, "create")
		p.Delta.Creates = append(p.Delta.Creates, json.RawMessage(strings.Replace(string(p.Delta.Creates[0]), `"new"`, `"new" `, 1)))
		p.BlastRadius.Creates = 2
		return p
	},
	"two entries for payments.fake_widget.mine, one that modifies it and one that destroys it": func(t *testing.T, g *applyGate) *core.Proposal {
		p, destroy := g.planFor(t, "modify"), g.planFor(t, "destroy")
		p.Delta.Destroys, p.BlastRadius.Destroys = destroy.Delta.Destroys, 1
		p.Resolution.Inputs = append(p.Resolution.Inputs, destroy.Resolution.Inputs...)
		return p
	},
	"two entries for payments.fake_widget.mine, one that destroys it and one that destroys it": func(t *testing.T, g *applyGate) *core.Proposal {
		p := g.planFor(t, "destroy")
		p.Delta.Destroys = append(p.Delta.Destroys, p.Delta.Destroys...)
		p.BlastRadius.Destroys = 2
		return p
	},
}

// TestTwoEntriesForOneAddress_IsRefused: the page, `ubx accept` and `ubx
// ship` do not accept one, and one already in the ledger is not applied.
func TestTwoEntriesForOneAddress_IsRefused(t *testing.T) {
	for says, plan := range twoEntries {
		t.Run(says, func(t *testing.T) {
			g := twoWidgets(t)
			p := plan(t, g)
			hash, head := g.pending(t, p), ledgerHead(t, g.root)
			g.resetLaunches(t)
			if status, body := getPage(t, g.pageOf(hash)); status == http.StatusOK || !strings.Contains(body, says) {
				t.Errorf("the page: status %d\n%s", status, body)
			}
			for _, args := range [][]string{
				{"accept", planFilePath(g.root, hash), "--confirm-destroys"},
				{"accept", hash, "--confirm-destroys"},
				{"ship", hash, "--yes", "--confirm-destroys", "--provider", g.providerPath()},
			} {
				out, err := runUbx(t, nil, append(args, "--ledger-dir", g.root)...)
				if exitCode(err) != 2 || !strings.Contains(errText(err), says) || strings.Contains(out, "accepted") {
					t.Errorf("ubx %s: exit code %d, want 2: %v\n%s", args[0], exitCode(err), err, out)
				}
			}
			if got := ledgerHead(t, g.root); got != head {
				t.Fatal("the ledger moved")
			}
			if n := g.launches(t); n != 0 {
				t.Error("a refused proposal started the provider")
			}
			g.refusedEverywhere(t, acceptedUnchecked(t, core.Open(g.root), p).ID, 2, says)
			if got := madeAtProvider(t); got != "mine other" {
				t.Errorf("the provider holds %q", got)
			}
		})
	}
}

// TestTwoKeysForOneField_IsRefused: a file says config twice, and which one
// counts is not up to the reader.
func TestTwoKeysForOneField_IsRefused(t *testing.T) {
	g := twoWidgets(t)
	head := ledgerHead(t, g.root)
	for _, c := range []struct{ verb, from, to, says string }{
		{"create", `"config":`, `"Config":{"name":"hidden"},"config":`, `both "Config" and "config"`},
		{"create", `"delta":`, `"Delta":{},"delta":`, `both "Delta" and "delta"`},
		{"modify", `"before":`, `"BEFORE":{},"before":`, `both "BEFORE" and "before"`},
		{"destroy", `"state":`, `"State":{},"state":`, `both "State" and "state"`},
	} {
		p := g.planFor(t, c.verb)
		hash := savePlan(t, g.root, p)
		honest := string(planBytes(t, g.root, hash))
		edited := strings.Replace(honest, c.from, c.to, 1)
		if edited == honest {
			t.Fatalf("%s: the edit did nothing:\n%s", c.verb, honest)
		}
		file := filepath.Join(t.TempDir(), "edited.json")
		writeFile(t, file, edited)
		writeFile(t, planFilePath(g.root, hash), edited)
		for _, args := range [][]string{
			{"accept", file, "--confirm-destroys"},
			{"accept", hash, "--confirm-destroys"},
			{"ship", hash, "--yes", "--confirm-destroys", "--provider", g.providerPath()},
		} {
			_, err := runUbx(t, nil, append(args, "--ledger-dir", g.root)...)
			// A create's own keys are part of the hash, so an edited plan
			// file may be refused for that first.
			if exitCode(err) != 2 || !strings.Contains(errText(err), c.says) && !strings.Contains(errText(err), "stale or corrupted plan file") {
				t.Errorf("%s, ubx %v: exit code %d, want 2 and %q: %v", c.verb, args[0], exitCode(err), c.says, err)
			}
			if args[1] == file && !strings.Contains(errText(err), c.says) {
				t.Errorf("%s, ubx accept on the file: want %q: %v", c.verb, c.says, err)
			}
		}
	}
	if got := ledgerHead(t, g.root); got != head {
		t.Errorf("the ledger moved from %s to %s", head, got)
	}
}

// receipt is what is between the header of a printed proposal and the lines
// a command ends with.
func receipt(out string) string {
	_, body, _ := strings.Cut(out, "\n")
	for _, end := range []string{"\nubx-proposal:", "\naccepted "} {
		body, _, _ = strings.Cut(body, end)
	}
	return strings.TrimSpace(body)
}

// TestAccept_PrintsWhatPlanPrints: the whole proposal, before it is
// recorded.
func TestAccept_PrintsWhatPlanPrints(t *testing.T) {
	g := twoWidgets(t)
	intent := filepath.Join(t.TempDir(), "intent.json")
	writeFile(t, intent, `{"schema_version":1,"kind":"ubx:intent/v1","stack":"payments","intent":{"summary":"two things"},
		"resources":[{"type":"fake_widget","name":"new","op":"create","config":{"name":"brand-new","tags":{"env":"prod"}}},
			{"type":"fake_widget","name":"mine","op":"modify","config":{"name":"renamed"}}],
		"destroys":["payments.fake_widget.other"]}`)
	planned := ubx(t, "plan", intent, "--provider", fakeProviderBinary, "--ledger-dir", g.root)
	file := planFilePath(g.root, mustExtractPlanHash(t, g.root, planned))
	out := ubx(t, "accept", file, "--confirm-destroys", "--ledger-dir", g.root)
	for _, want := range []string{"Accept  payments · change", "+ fake_widget.new create", "brand-new", "~ payments.fake_widget.mine change", "renamed", "- payments.fake_widget.other destroy", "no dependent stacks were checked"} {
		if !strings.Contains(out, want) {
			t.Errorf("ubx accept does not print %q:\n%s", want, out)
		}
	}
	if got, want := receipt(out), receipt(planned); got != want {
		t.Errorf("ubx accept prints\n%s\nand ubx plan\n%s", got, want)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "(stack payments)") {
		t.Errorf("the render comes after the acceptance:\n%s", out)
	}
}

// adoptionOf is a proposal that records state at name, found by lookup.
func adoptionOf(t *testing.T, root, name, state, lookup string) *core.Proposal {
	t.Helper()
	addr := paymentsAddr("fake_widget", name)
	hash, err := core.ObservedHash(json.RawMessage(state))
	if err != nil {
		t.Fatal(err)
	}
	p := stackChange("payments", ledgerHead(t, root), name)
	p.Kind, p.BlastRadius = core.KindAdoption, core.BlastRadius{}
	p.Delta = core.Delta{Creates: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"stack":"payments","type":"fake_widget","name":%q,"state":%s}`, name, state))}}
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: json.RawMessage(lookup)}}
	return p
}

// TestAccept_PrintsHowAnAdoptedResourceIsFound: the lookup, and not the
// state, says which resource a later change reaches.
func TestAccept_PrintsHowAnAdoptedResourceIsFound(t *testing.T) {
	g := twoWidgets(t)
	adoption := adoptionOf(t, g.root, "found", `{"id":"i-1","name":"n-1"}`, `{"id": "i-9", "name": "n-1"}`)
	out := ubx(t, "accept", planFilePath(g.root, savePlan(t, g.root, adoption)), "--ledger-dir", g.root)
	saysAll(t, "an adoption", out, []string{"Accept  payments · adoption", `payments.fake_widget.found  lookup: {"id":"i-9","name":"n-1"}`, `id: "i-1"`, `name: "n-1"`})

	p := stackChange("payments", ledgerHead(t, g.root), "x")
	p.Kind, p.BlastRadius = core.KindDriftAdopt, core.BlastRadius{}
	p.Delta = core.Delta{Modifies: []core.Modification{{Target: paymentsAddr("fake_widget", "found"),
		Before: map[string]json.RawMessage{"name": json.RawMessage(`"n-1"`)}, After: map[string]json.RawMessage{"name": json.RawMessage(`"n-2"`)}}}}
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "live_state", Resource: "payments.fake_widget.found", ObservedHash: "sha256:1", Lookup: json.RawMessage(`{"id":"i-9","name":"n-2"}`)}}
	out = ubx(t, "accept", planFilePath(g.root, savePlan(t, g.root, p)), "--ledger-dir", g.root)
	saysAll(t, "a drift_adopt", out, []string{"~ payments.fake_widget.found change", `payments.fake_widget.found  lookup: {"id":"i-9","name":"n-2"}`})
}

// TestAccept_RefusesWhatItMayNotRecord: another address's lookup, and
// another stack's address, by both commands that accept.
func TestAccept_RefusesWhatItMayNotRecord(t *testing.T) {
	g := twoWidgets(t)
	other := recordedWidget(t, g.root, "other")
	outside := adoptionOf(t, g.root, "found", `{"id":"i-1"}`, `{"id":"i-1"}`)
	outside.Delta.Creates[0] = json.RawMessage(strings.Replace(string(outside.Delta.Creates[0]), `"stack":"payments"`, `"stack":"billing"`, 1))
	outside.Resolution.Inputs[0].Resource = "billing.fake_widget.found"
	written := handWritten(t, g)
	for _, c := range []struct {
		name string
		p    *core.Proposal
		code int
		says string
	}{
		{"an adoption of what is managed", adoptionOf(t, g.root, "found", string(other.state), string(other.lookup)), 1,
			"payments.fake_widget.found has the lookup of payments.fake_widget.other, which is live"},
		{"over a live address", written["1, an adoption of another resource"].p, 1, "payments.fake_widget.mine has the lookup of payments.fake_widget.other"},
		{"a drift_adopt", written["1, a drift_adopt of another resource"].p, 1, "payments.fake_widget.mine has the lookup of payments.fake_widget.other"},
		{"an adoption outside the stack", outside, 2, `it creates billing.fake_widget.found, which is not in stack "payments"`},
	} {
		hash, head := savePlan(t, g.root, c.p), ledgerHead(t, g.root)
		for _, args := range [][]string{{"accept", planFilePath(g.root, hash)}, {"accept", hash}, {"ship", hash, "--yes", "--provider", g.providerPath()}} {
			if _, err := runUbx(t, nil, append(args, "--ledger-dir", g.root)...); exitCode(err) != c.code || !strings.Contains(errText(err), c.says) {
				t.Errorf("%s, ubx %s: exit code %d, want %d and %q: %v", c.name, args[0], exitCode(err), c.code, c.says, err)
			}
		}
		if got := ledgerHead(t, g.root); got != head {
			t.Fatalf("%s: the ledger moved", c.name)
		}
	}
	for what, changes := range outsidePayments(t, g.root, g.addr, "billing.fake_widget.invoice") {
		hash := savePlan(t, g.root, changes)
		for _, args := range [][]string{{"accept", hash, "--confirm-destroys"}, {"ship", hash, "--yes", "--confirm-destroys", "--provider", g.providerPath()}} {
			if _, err := runUbx(t, nil, append(args, "--ledger-dir", g.root)...); exitCode(err) != 2 || !strings.Contains(errText(err), `is not in stack "payments"`) {
				t.Errorf("one that %s, ubx %s: exit code %d: %v", what, args[0], exitCode(err), err)
			}
		}
	}
}

// TestMCPPlan_DropsTheOldestWaitingPlan: a stack has room for
// maxWaitingPlans, the plan just made is always one of them, and the one that
// goes is named.
func TestMCPPlan_DropsTheOldestWaitingPlan(t *testing.T) {
	h := newChangeHarness(t)
	var made []planJSON
	for i := range maxWaitingPlans {
		p := h.plan(t, createWidget(fmt.Sprintf("w%d", i)))
		if len(p.DroppedPlans) != 0 || strings.Contains(p.Next, "was dropped") {
			t.Fatalf("plan %d dropped %v: %s", i, p.DroppedPlans, p.Next)
		}
		made = append(made, p)
	}
	dropsOnly := func(p, oldest planJSON) {
		t.Helper()
		if !slices.Equal(p.DroppedPlans, []string{oldest.ProposalHash}) || !strings.Contains(p.Next, "the oldest was dropped and can no longer be approved: "+oldest.ProposalHash) {
			t.Errorf("dropped %v, want %s\n%s", p.DroppedPlans, oldest.ProposalHash, p.Next)
		}
		if status, body := getPage(t, oldest.ApprovalURL); status != http.StatusNotFound || !strings.Contains(body, "enough newer plans") {
			t.Errorf("the page still answers for the dropped plan: status %d\n%s", status, body)
		}
		refusal := callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": oldest.ProposalHash})
		if !strings.Contains(refusal, "enough newer plans") {
			t.Errorf("apply on the dropped plan: %s", refusal)
		}
		if got := len(h.served.byName["payments"].plans.hashes()); got != maxWaitingPlans {
			t.Errorf("%d plans wait, want %d", got, maxWaitingPlans)
		}
	}
	dropsOnly(h.plan(t, createWidget("one-more")), made[0])

	// Planning the second again makes it the newest, so the third goes next.
	h.served.byName["payments"].plans.keep(made[1].ProposalHash, readPlan(t, h.root, made[1].ProposalHash), planBytes(t, h.root, made[1].ProposalHash))
	dropsOnly(h.plan(t, createWidget("and-another")), made[2])
	if status, _ := getPage(t, made[1].ApprovalURL); status != http.StatusOK {
		t.Errorf("a plan made again: status %d", status)
	}
	// The file is `ubx ship`'s, and stays.
	if _, err := os.Stat(planFilePath(h.root, made[0].ProposalHash)); err != nil {
		t.Error(err)
	}
}

func readPlan(t *testing.T, root, hash string) *core.Proposal {
	t.Helper()
	p, err := readPlanFile(root, hash)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
