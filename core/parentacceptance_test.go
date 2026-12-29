package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// approvedChain is a ledger with settings, two approvals from the page and one from the
// terminal, and an apply of the last. So there is something that covers each approval.
func approvedChain(t *testing.T) (*Ledger, []string) {
	t.Helper()
	l := Open(t.TempDir())
	ids := []string{begun(t, l, "payments")}
	add := func(p *Proposal, onPage bool) string {
		t.Helper()
		next(t, l, p)
		accept := func() (*Proposal, error) { return Accept(l, p) }
		if onPage {
			h, _, err := l.StageRender(p)
			if err != nil {
				t.Fatal(err)
			}
			accept = func() (*Proposal, error) { return AcceptFromLoopback(l, p, h) }
		}
		accepted, err := accept()
		if err != nil {
			t.Fatal(err)
		}
		return accepted.ID
	}
	ids = append(ids, add(recordOf("payments", "one"), true), add(recordOf("payments", "two"), false))
	p := recordOf("payments", "three")
	p.Kind = KindChange
	ids = append(ids, add(p, true))
	applyOn(t, l, ids[3])
	return l, ids
}

// applyOn records an apply of the entry id, as executor.Ship does.
func applyOn(t *testing.T, l *Ledger, id string) {
	t.Helper()
	_, approval, err := l.ReadForExecution(id)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	rec.AcceptanceTier, rec.AcceptanceHash = approval.Tier, approval.Hash
	if _, err := l.SealApply(rec, ApplySummary{Outcome: "applied"}); err != nil {
		t.Fatal(err)
	}
}

// editEntry changes the file of the entry id.
func editEntry(t *testing.T, l *Ledger, id string, edit func(m map[string]any)) {
	t.Helper()
	file := filepath.Join(l.dir, "ledger", "proposals", id+".prop.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	if raw, err = json.MarshalIndent(m, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func acceptanceOf(m map[string]any) map[string]any { return m["acceptance"].(map[string]any) }

// approvalEdits is each way in which an approval can be another one, by what it does
// to an entry. Those that change nothing on an entry are left out for it.
func approvalEdits(other map[string]any) map[string]func(m map[string]any) {
	return map[string]func(m map[string]any){
		"the method": func(m map[string]any) {
			a := acceptanceOf(m)
			if a["method"] == MethodLocal {
				a["method"] = MethodLoopback
			} else {
				a["method"] = MethodLocal
			}
		},
		"the approver":           func(m map[string]any) { acceptanceOf(m)["approvers"] = []any{"somebody else"} },
		"another approver":       func(m map[string]any) { a := acceptanceOf(m); a["approvers"] = append(a["approvers"].([]any), "b") },
		"the time":               func(m map[string]any) { acceptanceOf(m)["accepted_at"] = "2020-01-01T00:00:00Z" },
		"the render":             func(m map[string]any) { acceptanceOf(m)["rendered_hash"] = strings.Repeat("0", 64) },
		"no time":                func(m map[string]any) { delete(acceptanceOf(m), "accepted_at") },
		"a field of a later ubx": func(m map[string]any) { acceptanceOf(m)["device"] = "a phone" },
		"no approval":            func(m map[string]any) { delete(m, "acceptance") },
		"null":                   func(m map[string]any) { m["acceptance"] = nil },
		"an empty approval":      func(m map[string]any) { m["acceptance"] = map[string]any{} },
		"that of another entry":  func(m map[string]any) { m["acceptance"] = other },
	}
}

// TestApproval_AnEditIsFound: whatever is changed in the approval of one entry, verify
// says so of that entry and of no other, and nothing works with the ledger.
func TestApproval_AnEditIsFound(t *testing.T) {
	_, ids := approvedChain(t)
	for at := range ids {
		for name := range approvalEdits(nil) {
			t.Run([]string{"settings", "page", "local", "newest"}[at]+"/"+name, func(t *testing.T) {
				l, ids := approvedChain(t)
				// Two approvals in the terminal within a second are the same one.
				var other map[string]any
				editEntry(t, l, ids[[]int{1, 3, 1, 2}[at]], func(m map[string]any) { other = acceptanceOf(m) })
				editEntry(t, l, ids[at], approvalEdits(other)[name])

				result, err := VerifyChain(l)
				if err != nil {
					t.Fatal(err)
				}
				if result.ChainIntact || len(result.Findings) != 1 || result.Findings[0].Kind != FindingAcceptanceMismatch || result.Findings[0].ProposalID != ids[at] {
					t.Errorf("VerifyChain: intact %v, %+v, want one %s of %s", result.ChainIntact, result.Findings, FindingAcceptanceMismatch, ids[at])
				}

				l = Open(l.dir)
				_, chain := l.Chain()
				_, settings := l.Settings()
				_, fleet := l.Fleet()
				_, _, execute := l.ReadForExecution(ids[3])
				p := recordOf("payments", "four")
				next(t, l, p)
				for what, err := range map[string]error{"Chain": chain, "Settings": settings, "Fleet": fleet, "ReadForExecution": execute, "VerifyPlan": l.VerifyPlan(p, nil)} {
					if !errors.Is(err, ErrAcceptanceAltered) || !strings.Contains(err.Error(), ids[at]) {
						t.Errorf("%s: %v, want %v, of %s", what, err, ErrAcceptanceAltered, ids[at])
					}
				}
			})
		}
	}
}

// TestApproval_ComputedAgain: somebody who computes everything after the edit again
// leaves nothing to find, and another newest id. It is why a copy of that id covers
// every approval before it.
func TestApproval_ComputedAgain(t *testing.T) {
	l, ids := approvedChain(t)
	editEntry(t, l, ids[1], func(m map[string]any) { acceptanceOf(m)["accepted_at"] = "2020-01-01T00:00:00Z" })

	dir := t.TempDir()
	again := Open(dir)
	var newest string
	for i, id := range ids {
		e, err := l.readUnverified(id)
		if err != nil {
			t.Fatal(err)
		}
		p := e.Proposal
		if i > 0 {
			if err := again.SetParent(p, newest); err != nil {
				t.Fatal(err)
			}
		}
		if p.ID, err = Hash(p); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := again.store.WriteProposalIfAbsent(t.Context(), p.ID, b); err != nil {
			t.Fatal(err)
		}
		if err := again.store.AdvanceHead(t.Context(), newest, p.ID); err != nil {
			t.Fatal(err)
		}
		if newest = p.ID; i < 2 && newest != id {
			t.Errorf("entry %d is before what covers the edit, and has another id", i)
		}
	}
	result, err := VerifyChain(again)
	if err != nil || !result.ChainIntact || result.ProposalsChecked != 4 {
		t.Fatalf("VerifyChain: %+v, %v", result, err)
	}
	if newest == ids[3] {
		t.Error("the newest id is the one from before the edit, so a copy of it covers nothing")
	}
}

// TestApproval_NothingCoversTheNewest: verify says so while it is so.
func TestApproval_NothingCoversTheNewest(t *testing.T) {
	l := Open(t.TempDir())
	uncovered := func(want string) {
		t.Helper()
		result, err := VerifyChain(l)
		if err != nil || !result.ChainIntact || result.UncoveredApproval != want {
			t.Errorf("intact %v, uncovered %q, %v, want %q", result.ChainIntact, result.UncoveredApproval, err, want)
		}
	}
	uncovered("")
	settings := begun(t, l, "payments")
	uncovered(settings)
	p := recordOf("payments", "one")
	p.Kind = KindChange
	next(t, l, p)
	accepted, err := Accept(l, p)
	if err != nil {
		t.Fatal(err)
	}
	uncovered(accepted.ID)

	// An apply that has only begun covers it too.
	_, approval, err := l.ReadForExecution(accepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := l.BeginApply(accepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	uncovered(accepted.ID)
	rec.AcceptanceHash = approval.Hash
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	uncovered("")

	// Found, it isn't also called uncovered.
	editEntry(t, l, accepted.ID, func(m map[string]any) { delete(m, "acceptance") })
	if result, err := VerifyChain(l); err != nil || result.ChainIntact || result.UncoveredApproval != "" {
		t.Errorf("%+v, %v", result, err)
	}
}

// TestApproval_AnotherOneIsRefused: a proposal has to name the approval that its
// parent has, and Append and VerifyPlan both look.
func TestApproval_AnotherOneIsRefused(t *testing.T) {
	for name, is := range map[string]string{"none": "", "another": strings.Repeat("a", 64)} {
		l := Open(t.TempDir())
		begun(t, l, "payments")
		p := recordOf("payments", "one")
		next(t, l, p)
		p.ParentAcceptance = is
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "does not name the approval") {
			t.Errorf("%s, VerifyPlan: %v", name, err)
		}
		head := p.Parent
		if _, err := Accept(l, p); err == nil || !strings.Contains(err.Error(), "does not name the approval") {
			t.Errorf("%s, Accept: %v", name, err)
		}
		if now, err := l.Head(); err != nil || now != head {
			t.Errorf("%s: the head is %s, %v", name, now, err)
		}
	}
	l := Open(t.TempDir())
	p := settingsOf("payments", nil)
	p.ParentAcceptance = strings.Repeat("a", 64)
	if _, err := Accept(l, p); err == nil || !strings.Contains(err.Error(), "names the approval of one before it") {
		t.Errorf("a first entry that names one: %v", err)
	}
}

// TestApproval_WhatIsHashed holds the hash to what it is said to be: over the whole
// acceptance as the entry has it, in the canonical form, and not over the same bytes
// as a proposal or an apply record could have.
func TestApproval_WhatIsHashed(t *testing.T) {
	raw := `{"id":"x","acceptance":{ "approvers":["b","a"], "later":{"z":1,"a":[true,null]}, "method":"local" }}`
	e, err := decodeEntry([]byte(raw))
	if err != nil || e.ID != "x" || e.Acceptance.Method != MethodLocal || !slices.Equal(e.Acceptance.Approvers, []string{"b", "a"}) {
		t.Fatalf("%+v, %v", e, err)
	}
	sum := sha256.Sum256([]byte("ubx:acceptance:v1\n" + `{"approvers":["b","a"],"later":{"a":[true,null],"z":1},"method":"local"}`))
	if want := hex.EncodeToString(sum[:]); e.acceptanceHash != want {
		t.Errorf("the hash is %s, want %s", e.acceptanceHash, want)
	}

	// JSON lets a key be there twice, and Go merges the two. What is used is what is
	// hashed.
	twice := `{"acceptance":{"method":"loopback","rendered_hash":"aa"},"Acceptance":{"method":"local"}}`
	if e, err = decodeEntry([]byte(twice)); err != nil || e.Acceptance.RenderedHash != "" {
		t.Fatalf("%+v, %v", e, err)
	}
	once, err := decodeEntry([]byte(`{"acceptance":{"method":"local"}}`))
	if err != nil || e.acceptanceHash != once.acceptanceHash {
		t.Errorf("a key that is there twice: %s, want %s, %v", e.acceptanceHash, once.acceptanceHash, err)
	}
}

// TestApproval_NoneOnTheNewest: nothing covers it, and still it is found, because ubx
// puts nothing in a ledger that nobody approved.
func TestApproval_NoneOnTheNewest(t *testing.T) {
	l := Open(t.TempDir())
	id := begun(t, l, "payments")
	editEntry(t, l, id, func(m map[string]any) { delete(m, "acceptance") })
	result, err := VerifyChain(l)
	if err != nil || result.ChainIntact || len(result.Findings) != 1 || result.Findings[0].Kind != FindingAcceptanceMismatch || result.Findings[0].ProposalID != id || result.UncoveredApproval != "" {
		t.Errorf("VerifyChain: %+v, %v", result, err)
	}
	if _, err := l.Settings(); !errors.Is(err, ErrAcceptanceAltered) || !strings.Contains(err.Error(), id) {
		t.Errorf("Settings: %v", err)
	}
	p := recordOf("payments", "one")
	if err := l.Append(p); err == nil {
		t.Error("Append takes a proposal without an id")
	}
	l = Open(t.TempDir())
	begun(t, l, "payments")
	next(t, l, p)
	if p.ID, err = Hash(p); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(p); err == nil || !strings.Contains(err.Error(), "nobody has approved it") {
		t.Errorf("Append: %v", err)
	}
}

// TestApproval_NoneNamed: an entry that names no approval. As the second one it is what
// a ledger from before v0.1.0 has, and that is said once. After one that names one,
// ubx did not put it there.
func TestApproval_NoneNamed(t *testing.T) {
	put := func(t *testing.T, l *Ledger, summary string) string {
		t.Helper()
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		p := recordOf("payments", summary)
		p.Parent = head
		return putAsIs(t, l, p).ID
	}
	found := func(t *testing.T, l *Ledger, id string, want error, says string) {
		t.Helper()
		if _, err := l.Chain(); !errors.Is(err, want) || !strings.Contains(err.Error(), id) {
			t.Errorf("Chain: %v, want %v, of %s", err, want, id)
		}
		result, err := VerifyChain(l)
		if err != nil || result.ChainIntact || len(result.Findings) != 1 {
			t.Fatalf("VerifyChain: %+v, %v", result, err)
		}
		if f := result.Findings[0]; f.Kind != FindingMisplacedEntry || f.ProposalID != id || !strings.HasSuffix(f.Detail, says) {
			t.Errorf("%+v", f)
		}
	}

	l := Open(t.TempDir())
	begun(t, l, "payments")
	second := put(t, l, "two")
	put(t, l, "three")
	put(t, l, "four")
	found(t, l, second, ErrLedgerFromBefore, ErrLedgerFromBefore.Error())

	l = Open(t.TempDir())
	begun(t, l, "payments")
	putIn(t, l, recordOf("payments", "two"))
	third := put(t, l, "three")
	found(t, l, third, ErrMisplacedEntry, namesNoApproval)
}

// TestReadForExecution_OnlyWhatTheHeadLeadsTo: a proposal that is stored and not in the
// chain is one that nothing covers, whatever its approval says.
func TestReadForExecution_OnlyWhatTheHeadLeadsTo(t *testing.T) {
	l := Open(t.TempDir())
	head := begun(t, l, "payments")
	p := recordOf("payments", "one")
	p.Kind = KindChange
	stored := putIn(t, l, p).ID
	if _, _, err := l.ReadForExecution(stored); err != nil {
		t.Fatal(err)
	}
	writeHead(t, l, head)
	if _, _, err := l.ReadForExecution(stored); !errors.Is(err, ErrAcceptanceNotExecutable) || !strings.Contains(err.Error(), "the ledger's head does not lead to it") {
		t.Errorf("%v", err)
	}
}

func writeHead(t *testing.T, l *Ledger, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, ".ubx", "ledger.lock"), []byte(id+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
