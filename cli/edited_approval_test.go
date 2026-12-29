package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocloud.dev/blob"

	"github.com/ubiquex/ubiquex/core"
)

// otherMethod makes an approval from the page one from the terminal, or the other way
// round, and changes nothing else.
func otherMethod(m map[string]any) {
	a := m["acceptance"].(map[string]any)
	if a["method"] == core.MethodLocal {
		a["method"] = core.MethodLoopback
	} else {
		a["method"] = core.MethodLocal
	}
}

// TestMCPApply_RefusesAnEditedApproval: the method of an approval is changed in one
// file, of the proposal that is to be applied and of one before it. apply and ship
// start no provider, and ubx verify names the entry.
func TestMCPApply_RefusesAnEditedApproval(t *testing.T) {
	local := func(t *testing.T, g *applyGate, create map[string]any) string {
		t.Helper()
		p := g.plan(t, create)
		if _, err := runUbx(t, nil, "accept", planFilePath(g.root, p.ProposalHash), "--ledger", g.root); err != nil {
			t.Fatal(err)
		}
		return p.ProposalHash
	}
	page := func(t *testing.T, g *applyGate, create map[string]any) string { return g.planApproved(t, create) }
	widget := func(name string) map[string]any {
		return change("add "+name, obj{"type": "fake_widget", "name": name, "op": "create", "config": obj{"name": name}})
	}
	for name, approve := range map[string]func(*testing.T, *applyGate, map[string]any) string{"loopback to local": page, "local to loopback": local} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			first := approve(t, g, widget("one"))
			whole := core.Open(g.root)
			g.editProposal(t, first, otherMethod)
			// Nothing covers it yet, and it is not an approval that ubx writes.
			g.refused(t, first, "it was edited", core.ErrAcceptanceNotExecutable.Error())
			g.verifyReports(t, first, "FAILED")
			g.shipRefused(t, first)
			g.editProposal(t, first, otherMethod)
			if _, err := whole.Chain(); err != nil {
				t.Fatal(err)
			}

			second := approve(t, g, widget("two"))
			g.editProposal(t, first, otherMethod)
			g.refused(t, second, core.ErrAcceptanceAltered.Error(), first, "git checkout")
			g.verifyReports(t, first+": "+core.FindingAcceptanceMismatch, "chain: BROKEN")
			g.shipRefused(t, second)
		})
	}
}

// TestMCPApply_AnAdoptionWithAnEditedApproval: there is nothing to apply, and the answer
// has the approval in it, so it is refused all the same.
func TestMCPApply_AnAdoptionWithAnEditedApproval(t *testing.T) {
	g := newApplyGate(t)
	chain, err := core.Open(g.root).Chain()
	if err != nil {
		t.Fatal(err)
	}
	adoption := chain[1]
	if adoption.Kind != core.KindAdoption {
		t.Fatalf("a %s", adoption.Kind)
	}
	if out := g.apply(t, adoption.ID); out.Outcome != outcomeRecorded {
		t.Fatalf("%+v", out)
	}
	g.approve(t)
	g.editProposal(t, adoption.ID, func(m map[string]any) { m["acceptance"].(map[string]any)["approvers"] = []any{"somebody else"} })
	if msg := g.applyError(t, adoption.ID); !strings.Contains(msg, core.ErrAcceptanceAltered.Error()) || strings.Contains(msg, "somebody else") {
		t.Errorf("apply: %s", msg)
	}
}

func (g *applyGate) shipRefused(t *testing.T, hash string) {
	t.Helper()
	g.resetLaunches(t)
	out, err := runUbx(t, nil, "ship", hash, "--yes", "--ledger", g.root)
	if err == nil || g.launches(t) != 0 {
		t.Errorf("ubx ship: %v, and it started the provider %d time(s)\n%s", err, g.launches(t), out)
	}
}

// TestEditedApproval_EveryCommandAndTool: with one approval edited, nothing goes by the
// ledger, and nothing starts a provider or writes to the ledger.
func TestEditedApproval_EveryCommandAndTool(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	settings := ledgerHead(t, s.root)
	b := s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	commands := s.everyCommand(t)
	commands["revert-plan"] = []string{"revert-plan", b}
	commands["ship again"] = []string{"ship", b, "--yes"}
	h := s.served(t)
	editFile(t, filepath.Join(s.root, "ledger", "proposals", settings+".prop.json"), func(m map[string]any) {
		m["acceptance"].(map[string]any)["approvers"] = []any{"somebody else"}
	})
	before := snapshot(t, s.root)
	words := core.ErrAcceptanceAltered.Error()

	for name, args := range commands {
		out, err := s.run(t, args...)
		if name == "verify" {
			if exitCode(err) != 1 || !strings.Contains(out, settings+": "+core.FindingAcceptanceMismatch) {
				t.Errorf("verify: exit %d\n%s", exitCode(err), out)
			}
			continue
		}
		if err == nil || !strings.Contains(errText(err), words) || !strings.Contains(errText(err), settings) {
			t.Errorf("ubx %q: exit %d, %v\n%s", args, exitCode(err), err, out)
		}
	}
	if out, err := runUbx(t, nil, "promote", b, "--from", s.root, "--to", t.TempDir()); err == nil || !strings.Contains(errText(err), words) {
		t.Errorf("ubx promote: %v\n%s", err, out)
	}
	for name, args := range map[string]obj{
		"stacks": {}, "state": {"stack": "payments"}, "history": {"stack": "payments"}, "scan": {"stack": "payments"}, "schema": {"stack": "payments"},
		"plan": planArgs("payments", change("add c", vaultAs("c", "create", obj{"note": "one"}))), "apply": {"stack": "payments", "proposal_hash": settings},
	} {
		if text := toolTextContent(t, callTool(t, h.session, name, args)); !strings.Contains(text, words) || !strings.Contains(text, settings) {
			t.Errorf("%s: %s", name, text)
		}
	}
	w := h.why(t, obj{"subject": vaultAddr})
	if w.ChainIntact || w.Verdict != verdictFailed || len(w.Records) != 0 || len(w.Findings) != 1 || w.Findings[0].Kind != core.FindingAcceptanceMismatch || w.Findings[0].ProposalID != settings {
		t.Errorf("why: %+v", w)
	}
	if got := s.started(t); got != "" {
		t.Errorf("started %s", got)
	}
	if got := changed(before, snapshot(t, s.root)); len(got) != 0 {
		t.Errorf("this changed the ledger: %v", got)
	}
}

func editFile(t *testing.T, file string, edit func(m map[string]any)) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, string(withEdit(t, raw, edit)))
}

func withEdit(t *testing.T, raw []byte, edit func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	return []byte(asJSON(t, m))
}

// TestVerify_EditedApproval_InARemoteStore: a store has no version control to compare
// with, and the ledger finds it by itself.
func TestVerify_EditedApproval_InARemoteStore(t *testing.T) {
	address, bucket := remoteStoreFixture(t)
	recordSettings(t, openAt(t, address), "payments")
	head, err := openAt(t, address).Head()
	if err != nil {
		t.Fatal(err)
	}
	first := acceptLocalProposal(t, address, "first", head)
	acceptLocalProposal(t, address, "second", first)
	if out, err := runUbx(t, nil, "verify", "--ledger", address); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	var key string
	for it := bucket.List(&blob.ListOptions{}); key == ""; {
		o, err := it.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(o.Key, first+".prop.json") {
			key = o.Key
		}
	}
	raw, err := bucket.ReadAll(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	raw = withEdit(t, raw, func(m map[string]any) { m["acceptance"].(map[string]any)["accepted_at"] = "2020-01-01T00:00:00Z" })
	if err := bucket.WriteAll(t.Context(), key, raw, nil); err != nil {
		t.Fatal(err)
	}
	out, err := runUbx(t, nil, "verify", "--ledger", address)
	if exitCode(err) != 1 || !strings.Contains(out, first+": "+core.FindingAcceptanceMismatch) || !strings.Contains(out, "chain: BROKEN (1 finding(s)") {
		t.Errorf("ubx verify: exit %d\n%s", exitCode(err), out)
	}
	if _, err := runUbx(t, nil, "stats", "--ledger", address); err == nil || !strings.Contains(errText(err), core.ErrAcceptanceAltered.Error()) || strings.Contains(errText(err), "git ") {
		t.Errorf("ubx stats: %v", err)
	}
}

// TestVerify_NothingCoversTheNewest: that is a sentence and a field, and no finding.
func TestVerify_NothingCoversTheNewest(t *testing.T) {
	h := newChangeHarness(t)
	verify := func() (text, uncovered string) {
		t.Helper()
		text, err := runUbx(t, nil, "verify", "--ledger", h.root)
		if err != nil || !strings.Contains(text, "chain: intact") {
			t.Fatalf("%v\n%s", err, text)
		}
		out, err := runUbx(t, nil, "verify", "--json", "--ledger", h.root)
		if err != nil {
			t.Fatal(err)
		}
		var v verifyJSON
		if err := json.Unmarshal([]byte(out), &v); err != nil || !v.ChainIntact || len(v.Findings) != 0 {
			t.Fatalf("%v\n%s", err, out)
		}
		return text, v.Acceptance.Uncovered
	}
	id := h.planApproved(t, createWidgetB)
	sentence := "Nothing covers the approval of the newest entry, " + id
	if text, got := verify(); got != id || !strings.Contains(text, sentence) {
		t.Errorf("approved: %q\n%s", got, text)
	}
	h.apply(t, id)
	if text, got := verify(); got != "" || strings.Contains(text, "Nothing covers") {
		t.Errorf("applied: %q\n%s", got, text)
	}
}

// TestVerify_HelpSaysWhatItCantShow, in one sentence, and calls nothing signed.
func TestVerify_HelpSaysWhatItCantShow(t *testing.T) {
	out, err := runUbx(t, nil, "verify", "--help")
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(said, "can't show that somebody changed it and then computed everything after the change again, but its newest id is another one then, so a copy of that id kept somewhere else covers every approval before it.") || strings.Contains(said, "signed") {
		t.Error(out)
	}
}

// approvalsNamed checks that each entry of the ledger in root but the first names the
// approval of the one before it, worked out here from the files alone, and that each
// apply record names that of its proposal. It returns the kinds there are.
func approvalsNamed(t *testing.T, root string) map[string]int {
	t.Helper()
	l := core.Open(root)
	chain, err := l.Chain()
	if err != nil {
		t.Fatal(err)
	}
	of := func(id string) string {
		raw, err := os.ReadFile(filepath.Join(root, "ledger", "proposals", id+".prop.json"))
		if err != nil {
			t.Fatal(err)
		}
		var e struct{ Acceptance json.RawMessage }
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		canon, err := core.CanonicalJSONBytes(e.Acceptance)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(append([]byte("ubx:acceptance:v1\n"), canon...)))
	}
	kinds := map[string]int{}
	for i, p := range chain {
		want := ""
		if i > 0 {
			want = of(chain[i-1].ID)
		}
		if p.ParentAcceptance != want {
			t.Errorf("entry %d, a %s, names %q, want %q", i, p.Kind, p.ParentAcceptance, want)
		}
		kind := string(p.Kind)
		for _, s := range p.Intent.Sources {
			if s.Kind == "restore" {
				kind = "restore"
			}
		}
		if p.Kind == core.KindSettings && i == 0 {
			kind = "first settings"
		}
		kinds[kind]++
		attempts, err := l.ApplyAttempts(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range attempts {
			if a.AcceptanceHash != of(p.ID) || a.AcceptanceTier == "" {
				t.Errorf("the apply of entry %d, a %s, ran on %q, want %q", i, p.Kind, a.AcceptanceHash, of(p.ID))
			}
		}
	}
	return kinds
}

// TestEveryKind_NamesTheApprovalBeforeIt: each kind of proposal, made as a person or
// an agent makes it. promote and resolve make a change as plan does.
func TestEveryKind_NamesTheApprovalBeforeIt(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	setInAPI(t, "note", "somebody's")
	h.approveAll(t, h.reconcile(t, "keep"))
	setInAPI(t, "note", "somebody else's")
	undo := h.reconcile(t, "undo")
	h.approveAll(t, undo)
	h.apply(t, undo.ProposalHash)
	h.settled(t, obj{"known_dependents": obj{"add": []any{"s3://acme-ledgers/web"}}})
	h.restored(t, created)

	// Two that somebody made in the console, adopted by one proposal.
	there := inAPI(t)
	for _, name := range []string{"c", "d"} {
		there["id"], there["name"] = "vault-vault-"+name, "vault-"+name
		writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+name+".json"), asJSON(t, there))
	}
	tfstate, file := filepath.Join(t.TempDir(), "x.tfstate"), filepath.Join(t.TempDir(), "adopt.json")
	writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[
		{"mode":"managed","type":"fake_vault","name":"c","instances":[{"attributes":{"id":"vault-vault-c","name":"vault-c"}}]},
		{"mode":"managed","type":"fake_vault","name":"d","instances":[{"attributes":{"id":"vault-vault-d","name":"vault-d"}}]}]}`)
	if out, err := runUbx(t, nil, "scan", "--all", "--tfstate", tfstate, "--out", file, "--ledger", h.root); err != nil || !strings.Contains(out, "2 adopted") {
		t.Fatalf("ubx scan --all: %v\n%s", err, out)
	}
	if out, err := runUbx(t, nil, "accept", file, "--ledger", h.root); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}

	kinds := approvalsNamed(t, h.root)
	want := map[string]int{"first settings": 1, "settings": 1, "change": 1, "drift_adopt": 1, "drift_revert": 1, "restore": 1, "adoption": 1}
	if !maps.Equal(kinds, want) {
		t.Errorf("the ledger has %v, want %v", kinds, want)
	}
}
