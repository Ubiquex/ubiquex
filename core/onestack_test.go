package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// putIn puts p after the newest entry of l. Append checks what it is given, and this
// does not.
func putIn(t *testing.T, l *Ledger, p *Proposal) *Proposal {
	t.Helper()
	next(t, l, p)
	return putAsIs(t, l, p)
}

// putAsIs is putIn, and p names what it names as its parent and the approval of that.
func putAsIs(t *testing.T, l *Ledger, p *Proposal) *Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	if p.ID, err = Hash(p); err != nil {
		t.Fatal(err)
	}
	p.Status = StatusAccepted
	p.Acceptance = &Acceptance{Method: MethodLocal, Approvers: []string{"someone"}, AcceptedAt: "2026-12-20T00:00:00Z"}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.store.WriteProposalIfAbsent(t.Context(), p.ID, b); err != nil {
		t.Fatal(err)
	}
	if err := l.store.AdvanceHead(t.Context(), head, p.ID); err != nil {
		t.Fatal(err)
	}
	return p
}

// recordOf is an entry of stack without a change in it, and settingsOf is one with
// settings.
func recordOf(stack, summary string) *Proposal {
	return &Proposal{
		SchemaVersion: SchemaVersion, Stack: stack, Kind: KindAdoption, Intent: Intent{Summary: summary},
		Resolution: Resolution{ResolvedAt: "2026-12-20T00:00:00Z"},
		CostDelta:  CostDelta{MonthlyUSD: json.RawMessage(`0`)}, Status: StatusDraft,
	}
}

func settingsOf(stack string, before *StackSettings) *Proposal {
	p := recordOf(stack, "what "+stack+" is")
	p.Kind, p.Settings = KindSettings, &SettingsChange{Before: before}
	return p
}

// misplacedEntries are the ledgers that no ubx makes. In each, the entry at index
// at is not where it belongs, and says is what is wrong with it.
var misplacedEntries = map[string]struct {
	entries func() []*Proposal
	at      int
	says    string
	old     bool // a ledger from before v0.1.0 looks like this
}{
	"another stack at the head": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", nil), recordOf("payments", "a"), recordOf("billing", "b")}
	}, 2, "of another stack", false},
	"another stack in between": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", nil), recordOf("billing", "b"), recordOf("payments", "a")}
	}, 1, "of another stack", false},
	"the settings of another stack": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", nil), settingsOf("billing", nil)}
	}, 1, "of another stack", false},
	"no stack": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", nil), recordOf("", "a")}
	}, 1, "of another stack", false},
	"first settings twice": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", nil), recordOf("payments", "a"), settingsOf("payments", nil)}
	}, 2, "it is not the first entry", false},
	"later settings first": {func() []*Proposal {
		return []*Proposal{settingsOf("payments", &StackSettings{}), recordOf("payments", "a")}
	}, 0, "there were settings before it", false},
	"settings that have none": {func() []*Proposal {
		p := settingsOf("payments", nil)
		p.Settings = nil
		return []*Proposal{p, recordOf("payments", "a")}
	}, 0, "without settings", false},
	"no settings at the start": {func() []*Proposal {
		return []*Proposal{recordOf("payments", "a"), settingsOf("payments", nil), recordOf("payments", "b")}
	}, 0, "a ledger begins with the settings", true},
	"no settings at all": {func() []*Proposal {
		return []*Proposal{recordOf("payments", "a"), recordOf("payments", "b")}
	}, 0, "a ledger begins with the settings", true},
}

// TestAppend_MisplacedEntry: Append takes each entry up to the misplaced one, and
// not that one.
func TestAppend_MisplacedEntry(t *testing.T) {
	for name, c := range misplacedEntries {
		t.Run(name, func(t *testing.T) {
			l := Open(t.TempDir())
			for i, p := range c.entries()[:c.at+1] {
				next(t, l, p)
				head := p.Parent
				var err error
				if p.ID, err = Hash(p); err != nil {
					t.Fatal(err)
				}
				p.Acceptance = &Acceptance{Method: MethodLocal, Approvers: []string{"someone"}}
				err = l.Append(p)
				if i < c.at {
					if err != nil {
						t.Fatalf("entry %d: %v", i, err)
					}
					continue
				}
				if c.old && !errors.Is(err, ErrFirstEntry) || !c.old && (err == nil || !strings.Contains(err.Error(), c.says)) {
					t.Errorf("Append: %v", err)
				}
				if now, err := l.Head(); err != nil || now != head {
					t.Errorf("the head was %q and is %q now (%v)", head, now, err)
				}
				if _, err := l.Read(p.ID); !errors.Is(err, ErrProposalNotFound) {
					t.Errorf("the refused entry is there: %v", err)
				}
			}
		})
	}
}

// TestChain_MisplacedEntry: every walk of a chain refuses the whole ledger, and
// VerifyChain says which entry it is.
func TestChain_MisplacedEntry(t *testing.T) {
	addr := Address{Stack: "payments", Type: "x", Name: "y"}
	for name, c := range misplacedEntries {
		t.Run(name, func(t *testing.T) {
			l := Open(t.TempDir())
			entries := c.entries()
			for _, p := range entries {
				putIn(t, l, p)
			}
			want := ErrMisplacedEntry
			if c.old {
				want = ErrLedgerFromBefore
			}
			for what, walk := range map[string]func(*Ledger) error{
				"Chain":               func(l *Ledger) error { _, err := l.Chain(); return err },
				"Fleet":               func(l *Ledger) error { _, err := l.Fleet(); return err },
				"FoldState":           func(l *Ledger) error { _, _, err := l.FoldState(addr); return err },
				"ProposalsForAddress": func(l *Ledger) error { _, err := l.ProposalsForAddress(addr); return err },
				"Settings":            func(l *Ledger) error { _, err := l.Settings(); return err },
				"VerifyPlan": func(l *Ledger) error {
					next := recordOf("payments", "next")
					next.Parent = entries[len(entries)-1].ID
					return verifyIn(l, next, nil)
				},
			} {
				for _, l := range []*Ledger{l, l.Operation()} {
					if err := walk(l); !errors.Is(err, want) || !strings.Contains(err.Error(), entries[c.at].ID) {
						t.Errorf("%s: %v, want %v about %s", what, err, want, entries[c.at].ID)
					}
				}
			}
			if err := l.CheckVersion(); c.old != errors.Is(err, ErrLedgerFromBefore) || !c.old && err != nil {
				t.Errorf("CheckVersion: %v", err)
			}

			res, err := VerifyChain(l)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, f := range res.Findings {
				if f.Kind != FindingMisplacedEntry || f.ProposalID != entries[c.at].ID {
					continue
				}
				found = true
				if !strings.Contains(f.Detail, c.says) || c.old != strings.Contains(f.Detail, ErrLedgerFromBefore.Error()) {
					t.Errorf("VerifyChain: %s", f.Detail)
				}
			}
			if !found || res.ChainIntact {
				t.Errorf("VerifyChain: %+v", res)
			}
		})
	}
}

// TestVerifyChain_SettingsWithoutSettings: VerifyChain says which entry it is, and
// compares no later one with it.
func TestVerifyChain_SettingsWithoutSettings(t *testing.T) {
	one, two := StackSettings{Secrets: []string{"one"}}, StackSettings{Secrets: []string{"two"}}
	first := func() *Proposal {
		p := settingsOf("payments", nil)
		p.Settings.After = one
		return p
	}
	empty := func() *Proposal {
		p := settingsOf("payments", nil)
		p.Settings = nil
		return p
	}
	next := func(before *StackSettings) *Proposal {
		p := settingsOf("payments", before)
		p.Settings.After = two
		return p
	}
	type finding struct {
		at   int
		kind string
	}
	for name, c := range map[string]struct {
		entries []*Proposal
		want    []finding
	}{
		"first":                             {[]*Proposal{empty(), next(&one)}, []finding{{0, FindingMisplacedEntry}}},
		"first, and the next has no before": {[]*Proposal{empty(), next(nil)}, []finding{{0, FindingMisplacedEntry}, {1, FindingMisplacedEntry}}},
		"in between":                        {[]*Proposal{first(), empty(), next(&one)}, []finding{{1, FindingMisplacedEntry}}},
		"in between, and the next is wrong": {[]*Proposal{first(), empty(), next(&two)}, []finding{{1, FindingMisplacedEntry}, {2, FindingSettingsMismatch}}},
		"last":                              {[]*Proposal{first(), empty()}, []finding{{1, FindingMisplacedEntry}}},
		"the settings of another stack": {func() []*Proposal {
			other := next(&one)
			other.Stack = "billing"
			return []*Proposal{first(), other, next(&one)}
		}(), []finding{{1, FindingMisplacedEntry}}},
	} {
		t.Run(name, func(t *testing.T) {
			l := Open(t.TempDir())
			for _, p := range c.entries {
				putIn(t, l, p)
			}
			res, err := VerifyChain(l)
			if err != nil {
				t.Fatal(err)
			}
			var got []finding
			for _, f := range res.Findings {
				got = append(got, finding{slices.IndexFunc(c.entries, func(p *Proposal) bool { return p.ID == f.ProposalID }), f.Kind})
			}
			if !slices.Equal(got, c.want) || res.ChainIntact || res.ProposalsChecked != len(c.entries) {
				t.Errorf("got %v, want %v: %+v", got, c.want, res)
			}
		})
	}
}

// TestChain_AlteredEntryKeepsItsError: an entry that no longer hashes to its id,
// does not parse or is gone is not called misplaced, even when what is left of it
// names another stack.
func TestChain_AlteredEntryKeepsItsError(t *testing.T) {
	toBilling := func(s string) string { return strings.Replace(s, `"stack": "payments"`, `"stack": "billing"`, 1) }
	for name, c := range map[string]struct {
		edit func(string) string
		want error
	}{
		"stack rewritten": {toBilling, ErrLedgerEntryAltered},
		"truncated":       {func(s string) string { return toBilling(s)[:len(s)/2] }, ErrCorruptLedgerEntry},
		"newer format":    {func(s string) string { return strings.Replace(toBilling(s), "{", `{"from_the_future": 1,`, 1) }, ErrLedgerEntryNewerFormat},
		"missing":         {nil, ErrProposalNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			l := Open(dir)
			var ids []string
			for _, p := range []*Proposal{settingsOf("payments", nil), recordOf("payments", "a"), recordOf("payments", "b")} {
				ids = append(ids, putIn(t, l, p).ID)
			}
			path := filepath.Join(dir, "ledger", "proposals", ids[1]+".prop.json")
			if c.edit == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(c.edit(string(b))), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := l.Chain(); !errors.Is(err, c.want) || errors.Is(err, ErrMisplacedEntry) {
				t.Errorf("Chain: %v, want %v", err, c.want)
			}
			res, err := VerifyChain(l)
			if errors.Is(c.want, ErrLedgerEntryNewerFormat) {
				if !errors.Is(err, c.want) {
					t.Errorf("VerifyChain: %v", err)
				}
				return
			}
			if err != nil || res.ChainIntact || len(res.Findings) == 0 {
				t.Fatalf("VerifyChain: %+v, %v", res, err)
			}
			for _, f := range res.Findings {
				if f.Kind == FindingMisplacedEntry {
					t.Errorf("VerifyChain: %+v", f)
				}
			}
		})
	}
}
