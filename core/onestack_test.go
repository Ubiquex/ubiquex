package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// UBI-334, ADR 0011: OnlyStack's view refuses a chain holding another
// stack's proposal, on every walk, and CheckOnlyStack finds one without a
// fold.

var errShared = errors.New("shared, for this test")

// stackChain appends one empty record per name in stacks and returns the
// ledger, its directory and the ids, oldest first.
func stackChain(t *testing.T, stacks ...string) (*Ledger, string, []string) {
	t.Helper()
	dir := t.TempDir()
	l := Open(dir)
	var ids []string
	parent := ""
	for i, stack := range stacks {
		p, err := Accept(l, &Proposal{
			SchemaVersion: SchemaVersion,
			Stack:         stack,
			Parent:        parent,
			Kind:          KindAdoption,
			Intent:        Intent{Summary: stack + " " + string(rune('a'+i))},
			Resolution:    Resolution{ResolvedAt: "2026-12-20T00:00:00Z"},
			CostDelta:     CostDelta{MonthlyUSD: json.RawMessage(`0`)},
			Status:        StatusDraft,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, parent = append(ids, p.ID), p.ID
	}
	return l, dir, ids
}

func entryPath(dir, id string) string {
	return filepath.Join(dir, "ledger", "proposals", id+".prop.json")
}

func rewriteEntry(t *testing.T, dir, id string, edit func(string) string) {
	t.Helper()
	b, err := os.ReadFile(entryPath(dir, id))
	if err != nil {
		t.Fatal(err)
	}
	edited := edit(string(b))
	if edited == string(b) {
		t.Fatal("fixture: the edit changed nothing")
	}
	if err := os.WriteFile(entryPath(dir, id), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
}

// countingStore counts proposal reads, and fails those of failID.
type countingStore struct {
	LedgerStore
	reads  int
	failID string
}

func (s *countingStore) ReadProposal(ctx context.Context, id string) ([]byte, error) {
	s.reads++
	if id == s.failID {
		return nil, errors.New("the store did not answer")
	}
	return s.LedgerStore.ReadProposal(ctx, id)
}

func TestOnlyStack_RefusesAnotherStackWhereverItIs(t *testing.T) {
	addr := Address{Stack: "payments", Type: "x", Name: "y"}
	for name, stacks := range map[string][]string{
		"at the head":     {"payments", "payments", "billing"},
		"in between":      {"payments", "billing", "payments"},
		"at the genesis":  {"billing", "payments", "payments"},
		"and nothing but": {"billing"},
		"with no name":    {"payments", ""},
	} {
		t.Run(name, func(t *testing.T) {
			l, _, ids := stackChain(t, stacks...)
			view := l.OnlyStack("payments", errShared)
			for what, walk := range map[string]func(*Ledger) error{
				"CheckOnlyStack":      func(l *Ledger) error { return l.CheckOnlyStack() },
				"Chain":               func(l *Ledger) error { _, err := l.Chain(); return err },
				"Fleet":               func(l *Ledger) error { _, err := l.Fleet("payments"); return err },
				"FoldState":           func(l *Ledger) error { _, _, err := l.FoldState(addr); return err },
				"ProposalsForAddress": func(l *Ledger) error { _, err := l.ProposalsForAddress(addr); return err },
				"VerifyChain":         func(l *Ledger) error { _, err := VerifyChain(l); return err },
			} {
				if err := walk(view); !errors.Is(err, errShared) {
					t.Errorf("%s: %v, want the refusal", what, err)
				}
				if err := walk(view.Operation()); !errors.Is(err, errShared) {
					t.Errorf("%s in an Operation: %v, want the refusal", what, err)
				}
				if err := walk(l); err != nil {
					t.Errorf("%s on the ledger itself: %v", what, err)
				}
			}
			// One entry by id is not a walk: the caller holds it to its
			// stack itself.
			if _, err := view.Read(ids[0]); err != nil {
				t.Errorf("Read: %v", err)
			}
		})
	}
}

func TestOnlyStack_AllowsItsOwnStack(t *testing.T) {
	for _, stacks := range [][]string{nil, {"payments"}, {"payments", "payments", "payments"}} {
		l, _, _ := stackChain(t, stacks...)
		view := l.OnlyStack("payments", errShared)
		if err := view.CheckOnlyStack(); err != nil {
			t.Errorf("%v: CheckOnlyStack: %v", stacks, err)
		}
		if chain, err := view.Chain(); err != nil || len(chain) != len(stacks) {
			t.Errorf("%v: Chain: %d, %v", stacks, len(chain), err)
		}
		if res, err := VerifyChain(view); err != nil || !res.ChainIntact {
			t.Errorf("%v: VerifyChain: %+v, %v", stacks, res, err)
		}
	}
}

// TestOnlyStack_AlteredOrUnreadableEntryKeepsItsError: an entry that no
// longer hashes to its id, does not parse or is gone is not called another
// stack's, even when what is left of it names one.
func TestOnlyStack_AlteredOrUnreadableEntryKeepsItsError(t *testing.T) {
	toBilling := func(s string) string { return strings.Replace(s, `"stack": "payments"`, `"stack": "billing"`, 1) }
	for name, c := range map[string]struct {
		edit func(string) string
		want error
	}{
		"stack rewritten":  {toBilling, ErrLedgerEntryAltered},
		"summary changed":  {func(s string) string { return strings.Replace(s, "payments b", "payments z", 1) }, ErrLedgerEntryAltered},
		"truncated":        {func(s string) string { return toBilling(s)[:len(s)/2] }, ErrCorruptLedgerEntry},
		"newer format":     {func(s string) string { return strings.Replace(toBilling(s), "{", `{"from_the_future": 1,`, 1) }, ErrLedgerEntryNewerFormat},
		"its own ancestor": {nil, ErrLedgerEntryAltered}, // parent rewritten to itself
	} {
		t.Run(name, func(t *testing.T) {
			l, dir, ids := stackChain(t, "payments", "payments", "payments")
			edit := c.edit
			if edit == nil {
				edit = func(s string) string { return strings.Replace(s, ids[0], ids[1], 1) }
			}
			rewriteEntry(t, dir, ids[1], edit)
			view := l.OnlyStack("payments", errShared)
			if err := view.CheckOnlyStack(); err != nil {
				t.Errorf("CheckOnlyStack: %v, want it left to the read that needs the entry", err)
			}
			_, plain := l.Chain()
			_, err := view.Chain()
			if !errors.Is(err, c.want) || err.Error() != plain.Error() {
				t.Errorf("Chain: %v\nwithout the view: %v", err, plain)
			}
			was, wasErr := VerifyChain(l)
			res, err := VerifyChain(view)
			if c.want == ErrLedgerEntryNewerFormat {
				if !errors.Is(err, c.want) || err.Error() != wasErr.Error() {
					t.Errorf("VerifyChain: %v; without the view %v", err, wasErr)
				}
				return
			}
			if err != nil || res.ChainIntact || len(res.Findings) != len(was.Findings) {
				t.Errorf("VerifyChain: %+v, %v; without the view %+v", res, err, was)
			}
		})
	}

	t.Run("missing", func(t *testing.T) {
		l, dir, ids := stackChain(t, "payments", "payments", "payments")
		if err := os.Remove(entryPath(dir, ids[1])); err != nil {
			t.Fatal(err)
		}
		view := l.OnlyStack("payments", errShared)
		if err := view.CheckOnlyStack(); err != nil {
			t.Errorf("CheckOnlyStack: %v", err)
		}
		if _, err := view.Chain(); !errors.Is(err, ErrProposalNotFound) {
			t.Errorf("Chain: %v", err)
		}
	})
}

// TestCheckOnlyStack_LooksPastAnAlteredEntry: an altered entry says
// nothing, but one below it that still hashes to its id does.
func TestCheckOnlyStack_LooksPastAnAlteredEntry(t *testing.T) {
	l, dir, ids := stackChain(t, "billing", "payments", "payments")
	rewriteEntry(t, dir, ids[1], func(s string) string { return strings.Replace(s, `"stack": "payments"`, `"stack": "audit"`, 1) })
	if err := l.OnlyStack("payments", errShared).CheckOnlyStack(); !errors.Is(err, errShared) {
		t.Errorf("CheckOnlyStack: %v, want the refusal", err)
	}
}

// TestCheckOnlyStack_StoreFailureIsNotAPass: a store that does not answer
// has shown nothing about the chain.
func TestCheckOnlyStack_StoreFailureIsNotAPass(t *testing.T) {
	l, _, ids := stackChain(t, "payments", "payments")
	broken := OpenStore(&countingStore{LedgerStore: l.store, failID: ids[0]}).OnlyStack("payments", errShared)
	err := broken.CheckOnlyStack()
	_, chainErr := broken.Chain()
	if err == nil || chainErr == nil || errors.Is(err, errShared) || !strings.HasSuffix(chainErr.Error(), err.Error()) {
		t.Errorf("CheckOnlyStack: %v, Chain: %v; want the same store error", err, chainErr)
	}
}

// TestOnlyStack_FoldChecksInItsOwnWalk: a fold through the view reads each
// entry as often as one without it, so a caller that folds pays nothing
// for the check, and hashes nothing twice.
func TestOnlyStack_FoldChecksInItsOwnWalk(t *testing.T) {
	l, _, ids := stackChain(t, "payments", "payments", "payments")
	store := &countingStore{LedgerStore: l.store}
	hashed := 0
	onContentVerified = func(string) { hashed++ }
	t.Cleanup(func() { onContentVerified = nil })

	view := OpenStore(store).OnlyStack("payments", errShared)
	if _, err := view.Chain(); err != nil {
		t.Fatal(err)
	}
	if store.reads != len(ids) || hashed != len(ids) {
		t.Errorf("Chain read %d and hashed %d of %d entries", store.reads, hashed, len(ids))
	}
	store.reads, hashed = 0, 0
	if err := view.CheckOnlyStack(); err != nil {
		t.Fatal(err)
	}
	if store.reads != len(ids) || hashed != 0 {
		t.Errorf("CheckOnlyStack read %d and hashed %d of %d entries, want each read once and none hashed", store.reads, hashed, len(ids))
	}
}
