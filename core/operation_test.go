package core

import (
	"context"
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

// applyModifyForTest records in l that p, a modify of addr, was applied.
func applyModifyForTest(t *testing.T, l *Ledger, p *Proposal, addr Address) {
	t.Helper()
	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-12-20T00:00:00Z"
	rec.Resources = append(rec.Resources, &ResourceApply{Address: addr, Transitions: []Transition{
		{State: ResourcePending, At: at}, {State: ResourceInFlight, At: at}, {State: ResourceApplied, At: at}}})
	if _, err := l.SealApply(rec, ApplySummary{Outcome: "applied", StartedAt: at, FinishedAt: at, ResourcesApplied: 1}); err != nil {
		t.Fatal(err)
	}
}

// whileRead calls then before it returns what it has read.
type whileRead struct {
	fakeProvider
	then func()
}

func (r *whileRead) ReadResource(ctx context.Context, schema any, typeName string, state json.RawMessage) (json.RawMessage, error) {
	r.then()
	return r.fakeProvider.ReadResource(ctx, schema, typeName, state)
}

// TestOperation_ScanDuringAnApply: another process applies a change to the resource
// after the operation has read the ledger, and before it reads the resource. What the
// provider returns is what the ledger has by then, so that is no drift. One that
// nothing explains is.
func TestOperation_ScanDuringAnApply(t *testing.T) {
	addr := Address{Stack: "payments", Type: "aws_s3_bucket", Name: "main"}
	for name, tt := range map[string]struct {
		live string
		want ScanOutcome
	}{
		"as the apply left it": {`{"id":"b","acl":"private"}`, ScanUnchanged},
		"as nobody left it":    {`{"id":"b","acl":"other"}`, ScanDrifted},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			shipChangeCreateWithProviderForTest(t, Open(dir), addr, json.RawMessage(`{"id":"b","acl":"public"}`), &ProviderRef{Source: "hashicorp/aws", Version: "6.60.0"})
			p := shipChangeModifyForTest(t, Open(dir), addr, map[string]json.RawMessage{"acl": json.RawMessage(`"public"`)}, map[string]json.RawMessage{"acl": json.RawMessage(`"private"`)}, false, false)

			op := Open(dir).Operation()
			if state, found, err := op.FoldState(addr); err != nil || !found || !strings.Contains(string(state), "public") {
				t.Fatalf("%s %v %v", state, found, err)
			}
			prov := &whileRead{fakeProvider{state: json.RawMessage(tt.live)}, func() { applyModifyForTest(t, Open(dir), p, addr) }}
			done := prov.then
			prov.then = func() { done(); prov.then = func() {} }
			res, err := RunScan(context.Background(), prov, op, ScanRequest{Address: addr, CurrentState: json.RawMessage(`{"id":"b"}`)})
			if err != nil || res.Outcome != tt.want {
				t.Errorf("%+v, %v, want %v", res, err, tt.want)
			}
			if !strings.Contains(string(res.PreviousState), "private") {
				t.Errorf("it compares with what was there before the apply: %s", res.PreviousState)
			}
		})
	}
}

// TestOperation_SeesWhatAnotherViewWrites: a view that has read an apply record reads
// it again once another view of the same Ledger has written one, as LockApply's does.
func TestOperation_SeesWhatAnotherViewWrites(t *testing.T) {
	l, addr := Open(t.TempDir()), Address{Stack: "payments", Type: "aws_s3_bucket", Name: "main"}
	shipChangeCreateWithProviderForTest(t, l, addr, json.RawMessage(`{"id":"b","acl":"public"}`), &ProviderRef{Source: "hashicorp/aws", Version: "6.60.0"})
	p := shipChangeModifyForTest(t, l, addr, map[string]json.RawMessage{"acl": json.RawMessage(`"public"`)}, map[string]json.RawMessage{"acl": json.RawMessage(`"private"`)}, false, false)
	op := l.Operation()
	if state, _, err := op.FoldState(addr); err != nil || !strings.Contains(string(state), "public") {
		t.Fatalf("%s %v", state, err)
	}
	locked, release, err := op.LockApply()
	if err != nil {
		t.Fatal(err)
	}
	applyModifyForTest(t, locked, p, addr)
	release()
	for what, view := range map[string]*Ledger{"that wrote": locked, "before it": op} {
		if state, _, err := view.FoldState(addr); err != nil || !strings.Contains(string(state), "private") {
			t.Errorf("the view %s has %s, %v", what, state, err)
		}
		if attempts, err := view.ApplyAttempts(p.ID); err != nil || len(attempts) != 1 {
			t.Errorf("the view %s has %d attempts, %v", what, len(attempts), err)
		}
	}
}
