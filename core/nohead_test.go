package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// threeEntries is a ledger with three entries, in the order that they came in.
func threeEntries(t *testing.T) (l *Ledger, ids []string) {
	t.Helper()
	l = Open(t.TempDir())
	ids = append(ids, begun(t, l, "payments"))
	for _, summary := range []string{"one", "two"} {
		p := sampleProposal()
		p.Intent.Summary, p.Delta, p.BlastRadius = summary, Delta{}, BlastRadius{}
		next(t, l, p)
		p, err := Accept(l, p)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	return l, ids
}

func entryFile(l *Ledger, id string) string {
	return filepath.Join(l.Dir(), "ledger", "proposals", id+".prop.json")
}

// strayAfter writes an entry after parent that the head never came to.
func strayAfter(t *testing.T, l *Ledger, parent string) string {
	t.Helper()
	p := sampleProposal()
	p.Intent.Summary, p.Delta, p.BlastRadius = "a stray", Delta{}, BlastRadius{}
	if err := l.SetParent(p, parent); err != nil {
		t.Fatal(err)
	}
	id, err := validateAndHash(p)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Status = id, StatusAccepted
	p.Acceptance = &Acceptance{Method: "local", Approvers: []string{"tester"}, AcceptedAt: "2026-07-19T00:00:00Z"}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.store.WriteProposalIfAbsent(t.Context(), id, b); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestNoHead_WhichHash: the error names one only if nothing speaks against it.
func TestNoHead_WhichHash(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(t *testing.T, l *Ledger, ids []string) (stray string)
		names  func(ids []string, stray string) []string
	}{
		"nothing else": {
			damage: func(*testing.T, *Ledger, []string) string { return "" },
			names:  func(ids []string, _ string) []string { return ids[2:] },
		},
		"an entry that the head never came to": {
			damage: func(t *testing.T, l *Ledger, ids []string) string { return strayAfter(t, l, ids[0]) },
			names:  func(ids []string, stray string) []string { return []string{ids[2], stray} },
		},
		"the newest can't be read": {
			damage: func(t *testing.T, l *Ledger, ids []string) string {
				if err := os.WriteFile(entryFile(l, ids[2]), []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		"the newest was altered": {
			damage: func(t *testing.T, l *Ledger, ids []string) string {
				b, err := os.ReadFile(entryFile(l, ids[2]))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(entryFile(l, ids[2]), []byte(strings.Replace(string(b), `"two"`, `"2"`, 1)), 0o644); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		"one in the middle is gone": {
			damage: func(t *testing.T, l *Ledger, ids []string) string {
				if err := os.Remove(entryFile(l, ids[1])); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		"the newest is gone, and was applied": {
			damage: func(t *testing.T, l *Ledger, ids []string) string {
				if err := l.store.WriteApply(t.Context(), ids[2], 1, []byte("{}")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(entryFile(l, ids[2])); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, ids := threeEntries(t)
			stray := c.damage(t, l, ids)
			if err := os.Remove(filepath.Join(l.Dir(), ".ubx", "ledger.lock")); err != nil {
				t.Fatal(err)
			}
			_, err := l.Head()
			if !errors.Is(err, ErrNoLedgerHead) {
				t.Fatalf("%v", err)
			}
			if _, verr := VerifyChain(l); !errors.Is(verr, ErrNoLedgerHead) {
				t.Errorf("VerifyChain: %v", verr)
			}
			if c.names == nil {
				if !strings.Contains(err.Error(), "nothing here says which hash") || strings.Contains(err.Error(), "its newest is") {
					t.Errorf("%v", err)
				}
				return
			}
			for _, id := range c.names(ids, stray) {
				if !strings.Contains(err.Error(), id) {
					t.Errorf("it does not name %s: %v", id, err)
				}
			}
			if strings.Contains(err.Error(), ids[0]) || strings.Contains(err.Error(), ids[1]) {
				t.Errorf("it names an entry that another follows: %v", err)
			}
		})
	}
}

// TestNoHead_StrayIsNoReason: an entry that the head never came to says nothing
// about a ledger that has its head.
func TestNoHead_StrayIsNoReason(t *testing.T) {
	l, ids := threeEntries(t)
	strayAfter(t, l, ids[0])
	if head, err := l.Head(); err != nil || head != ids[2] {
		t.Errorf("%q, %v", head, err)
	}
	if r, err := VerifyChain(l); err != nil || !r.ChainIntact || r.ProposalsChecked != 3 {
		t.Errorf("%+v, %v", r, err)
	}
}

// TestNoHead_NothingIsAppended beside what is there, and a new directory still
// takes a first entry.
func TestNoHead_NothingIsAppended(t *testing.T) {
	l, _ := threeEntries(t)
	if err := os.Remove(filepath.Join(l.Dir(), ".ubx", "ledger.lock")); err != nil {
		t.Fatal(err)
	}
	fresh := Open(t.TempDir())
	p, err := fresh.ProposeSettings("payments", StackSettings{}, "another beginning")
	if err != nil {
		t.Fatal(err)
	}
	again := *p
	if _, err := Accept(l, p); !errors.Is(err, ErrNoLedgerHead) {
		t.Errorf("%v", err)
	}
	if ids, err := l.store.ListProposals(t.Context()); err != nil || len(ids) != 3 {
		t.Errorf("there are %d entries now (%v)", len(ids), err)
	}
	if _, err := Accept(fresh, &again); err != nil {
		t.Errorf("a new directory: %v", err)
	}
}

// TestNoHead_FirstAppendInterrupted: nobody takes the entry for nothing, and the
// same append again completes it.
func TestNoHead_FirstAppendInterrupted(t *testing.T) {
	from := Open(t.TempDir())
	first := begun(t, from, "payments")
	p, err := from.Read(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := from.store.ReadProposal(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	l := Open(t.TempDir())
	if err := l.store.WriteProposalIfAbsent(t.Context(), first, b); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Head(); !errors.Is(err, ErrNoLedgerHead) || !strings.Contains(err.Error(), first) {
		t.Errorf("%v", err)
	}
	if err := l.Append(p); err != nil {
		t.Errorf("the append again: %v", err)
	}
	if head, err := l.Head(); err != nil || head != first {
		t.Errorf("%q, %v", head, err)
	}
}

// TestNoHead_WhileTheFirstAppendRuns: the entry is there a moment before the head.
func TestNoHead_WhileTheFirstAppendRuns(t *testing.T) {
	from := Open(t.TempDir())
	first := begun(t, from, "payments")
	b, err := from.store.ReadProposal(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	was := headWait
	headWait = []time.Duration{0, 300 * time.Millisecond}
	t.Cleanup(func() { headWait = was })
	l := Open(t.TempDir())
	if err := l.store.WriteProposalIfAbsent(t.Context(), first, b); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = l.store.AdvanceHead(t.Context(), "", first)
	}()
	if head, err := l.Head(); err != nil || head != first {
		t.Errorf("%q, %v", head, err)
	}
}
