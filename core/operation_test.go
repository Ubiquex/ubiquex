package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// UBI-325: within one operation a ledger entry is hashed against its id
// once, however many times the operation walks the chain, and outside an
// operation nothing is remembered at all.

// opChain accepts n proposals into a fresh ledger at dir and returns the
// ledger and the ids, oldest first.
func opChain(t *testing.T, dir string, n int) (*Ledger, []string) {
	t.Helper()
	l := Open(dir)
	parent := ""
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		p := opProposal(parent, i)
		accepted, err := acceptIn(l, p)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, accepted.ID)
		parent = accepted.ID
	}
	return l, ids
}

func opProposal(parent string, i int) *Proposal {
	return &Proposal{
		SchemaVersion: SchemaVersion,
		Stack:         "payments",
		Parent:        parent,
		Kind:          KindChange,
		Intent:        Intent{Summary: fmt.Sprintf("change %d", i)},
		Delta: Delta{Creates: []json.RawMessage{json.RawMessage(fmt.Sprintf(
			`{"stack":"payments","type":"fake_widget","name":"w%d","config":{"name":"w%d"}}`, i, i))}},
		Resolution:  Resolution{ResolvedAt: "2026-12-20T00:00:00Z"},
		CostDelta:   CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius: BlastRadius{Creates: 1},
		Status:      StatusDraft,
	}
}

// countVerifications records how many times Read hashes each entry while
// the test runs.
func countVerifications(t *testing.T) func() map[string]int {
	t.Helper()
	var mu sync.Mutex
	counts := map[string]int{}
	onContentVerified = func(id string) {
		mu.Lock()
		counts[id]++
		mu.Unlock()
	}
	t.Cleanup(func() { onContentVerified = nil })
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]int, len(counts))
		for k, v := range counts {
			out[k] = v
		}
		counts = map[string]int{}
		return out
	}
}

func tamperEntry(t *testing.T, dir, id string) {
	t.Helper()
	path := filepath.Join(dir, "ledger", "proposals", id+".prop.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), `"summary": "change`, `"summary": "EDITED change`, 1)
	if edited == string(raw) {
		t.Fatal("tamperEntry changed nothing")
	}
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
}

// applyWalks is what apply does with the ledger before its first provider
// call, plus a fold: the handler's gate, executor.Ship's gate, and a state
// fold, all for the head proposal.
func applyWalks(t *testing.T, l *Ledger, head string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if _, _, err := l.ReadForExecution(head); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := l.FoldState(Address{Stack: "payments", Type: "fake_widget", Name: "w0"}); err != nil {
		t.Fatal(err)
	}
}

func TestOperation_VerifiesEachEntryOncePerApply(t *testing.T) {
	l, ids := opChain(t, t.TempDir(), 5)
	counts := countVerifications(t)

	applyWalks(t, l.Operation(), ids[4])
	got := counts()
	for _, id := range ids {
		if got[id] != 1 {
			t.Errorf("within one operation %s was verified %d times, want once", shortID(id), got[id])
		}
	}

	// The same walks on a Ledger outside an operation verify every time,
	// which is the cost this removes, and the behaviour every other
	// caller keeps.
	applyWalks(t, l, ids[4])
	got = counts()
	for _, id := range ids {
		if got[id] < 3 {
			t.Errorf("outside an operation %s was verified %d times, want every walk (3 or more)", shortID(id), got[id])
		}
	}
}

func TestOperation_ForgetsOnAppend(t *testing.T) {
	l, ids := opChain(t, t.TempDir(), 3)
	counts := countVerifications(t)
	op := l.Operation()
	if _, err := op.Chain(); err != nil {
		t.Fatal(err)
	}
	counts()

	next, err := acceptIn(op, opProposal(ids[2], 3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Chain(); err != nil {
		t.Fatal(err)
	}
	got := counts()
	for _, id := range append(ids, next.ID) {
		if got[id] != 1 {
			t.Errorf("after this operation's own append, %s was verified %d times on the next walk, want once: an append must forget what was checked", shortID(id), got[id])
		}
	}
}

func TestOperation_ForgetsOnHeadChange(t *testing.T) {
	dir := t.TempDir()
	l, ids := opChain(t, dir, 3)
	counts := countVerifications(t)
	op := l.Operation()
	if _, err := op.Chain(); err != nil {
		t.Fatal(err)
	}
	counts()

	// Another writer, not this operation, moves the head.
	if _, err := acceptIn(Open(dir), opProposal(ids[2], 3)); err != nil {
		t.Fatal(err)
	}
	counts() // Append read the entry before its own
	if _, err := op.Chain(); err != nil {
		t.Fatal(err)
	}
	got := counts()
	for _, id := range ids {
		if got[id] != 1 {
			t.Errorf("after the head moved, %s was verified %d times on the next walk, want once: a new head must forget what was checked", shortID(id), got[id])
		}
	}
}

// Within one operation, an entry whose file changes after it was checked
// is checked again, not trusted: what is remembered is the bytes that
// passed, not only the id.
func TestOperation_EntryAlteredWithinTheOperationIsRefused(t *testing.T) {
	dir := t.TempDir()
	l, ids := opChain(t, dir, 3)
	op := l.Operation()
	if _, _, err := op.ReadForExecution(ids[2]); err != nil {
		t.Fatal(err)
	}

	tamperEntry(t, dir, ids[0])
	if _, _, err := op.ReadForExecution(ids[2]); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("second gate in the same operation after tampering: %v, want ErrLedgerEntryAltered", err)
	}
	if _, err := op.Read(ids[0]); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("read of the altered entry in the same operation: %v, want ErrLedgerEntryAltered", err)
	}
}

// Tampering between two operations is caught by the second, however
// cleanly the first read the same entries.
func TestOperation_TamperBetweenOperationsIsRefused(t *testing.T) {
	dir := t.TempDir()
	l, ids := opChain(t, dir, 3)

	first := l.Operation()
	if _, _, err := first.ReadForExecution(ids[2]); err != nil {
		t.Fatalf("the first operation's read must succeed: %v", err)
	}

	tamperEntry(t, dir, ids[1])

	second := l.Operation()
	if _, _, err := second.ReadForExecution(ids[2]); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("the second operation's gate: %v, want ErrLedgerEntryAltered", err)
	}
	// And a ledger outside any operation remembers nothing either.
	if _, err := l.Chain(); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("a plain ledger's walk: %v, want ErrLedgerEntryAltered", err)
	}
}

// The write path keeps DoubleRun; Read's check runs canonicalization
// once (ADR 0009's 2026-12-20 amendment). A canonicalization that is not
// deterministic is refused on both: Hash names the double-run mismatch,
// and Read, which no longer runs it twice, still refuses the entry as
// not hashing to its id. So the single run fails closed.
func TestHash_WritePathDoubleRuns_VerificationPathRunsOnce(t *testing.T) {
	dir := t.TempDir()
	l, ids := opChain(t, dir, 1)

	orig := canonicalize
	t.Cleanup(func() { canonicalize = orig })
	calls := 0
	canonicalize = func(p *Proposal) ([]byte, error) {
		calls++
		return orig(p)
	}

	p, err := l.Read(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("Read's check canonicalized %d times, want once", calls)
	}
	calls = 0
	if _, err := Hash(p); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("Hash canonicalized %d times, want twice (DoubleRun)", calls)
	}

	after := opProposal(ids[0], 1)
	next(t, l, after)

	// Nondeterministic canonicalization: every run differs.
	n := 0
	canonicalize = func(p *Proposal) ([]byte, error) {
		n++
		b, err := orig(p)
		return append(b, byte(n)), err
	}
	if _, err := Hash(p); !errors.Is(err, ErrDoubleRunMismatch) {
		t.Fatalf("Hash under a nondeterministic canonicalization: %v, want ErrDoubleRunMismatch", err)
	}
	if _, err := acceptIn(l, after); !errors.Is(err, ErrDoubleRunMismatch) {
		t.Fatalf("Accept under a nondeterministic canonicalization: %v, want ErrDoubleRunMismatch", err)
	}
	if _, err := l.Read(ids[0]); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("Read under a nondeterministic canonicalization: %v, want a refusal (ErrLedgerEntryAltered)", err)
	}
}
