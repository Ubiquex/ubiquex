package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLedger_AcceptAppendAndRead(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	p := sampleProposal()
	accepted, err := acceptIn(l, p)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if accepted.ID == "" {
		t.Fatal("accepted proposal has no ID")
	}
	if accepted.Status != StatusAccepted {
		t.Fatalf("status = %q, want %q", accepted.Status, StatusAccepted)
	}

	head, err := l.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != accepted.ID {
		t.Fatalf("head = %q, want %q", head, accepted.ID)
	}

	got, err := l.Read(accepted.ID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Intent.Summary != p.Intent.Summary {
		t.Fatalf("read back summary = %q, want %q", got.Intent.Summary, p.Intent.Summary)
	}
	if got.Acceptance == nil || got.Acceptance.Method != "local" {
		t.Fatalf("read back acceptance missing/wrong: %+v", got.Acceptance)
	}
}

func TestLedger_HeadEmptyForFreshLedger(t *testing.T) {
	l := Open(t.TempDir())
	head, err := l.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != "" {
		t.Fatalf("head = %q, want empty", head)
	}
}

func TestLedger_GenesisRequiresEmptyParent(t *testing.T) {
	l := Open(t.TempDir())
	p := sampleProposal()
	p.Parent = "0000000000000000000000000000000000000000000000000000000000000000" // 68 chars: not a real parent, but a fresh ledger's head is "" either way

	if _, err := acceptIn(l, p); !errors.Is(err, ErrParentMismatch) {
		t.Fatalf("got %v, want ErrParentMismatch", err)
	}
}

func TestLedger_ParentMismatchRejected(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	first := sampleProposal()
	if _, err := acceptIn(l, first); err != nil {
		t.Fatalf("Accept(first): %v", err)
	}

	second := sampleProposal()
	second.Intent.Summary = "a second, unrelated change"
	second.Parent = first.Parent // stale: should be first's ID by now
	if _, err := acceptIn(l, second); !errors.Is(err, ErrParentMismatch) {
		t.Fatalf("got %v, want ErrParentMismatch", err)
	}
}

func TestLedger_ChainedAcceptSucceeds(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	first := sampleProposal()
	acceptedFirst, err := acceptIn(l, first)
	if err != nil {
		t.Fatalf("Accept(first): %v", err)
	}

	second := sampleProposal()
	second.Intent.Summary = "a second, unrelated change"
	second.Parent = acceptedFirst.ID
	acceptedSecond, err := acceptIn(l, second)
	if err != nil {
		t.Fatalf("Accept(second): %v", err)
	}

	head, err := l.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != acceptedSecond.ID {
		t.Fatalf("head = %q, want %q", head, acceptedSecond.ID)
	}
}

func TestLedger_DuplicateProposalRejected(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	p := sampleProposal()
	accepted, err := acceptIn(l, p)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}

	// Re-append the exact same (already-accepted) record directly,
	// bypassing Accept — simulates a re-run/retry writing the same ID.
	if err := l.Append(accepted); !errors.Is(err, ErrDuplicateProposal) {
		t.Fatalf("got %v, want ErrDuplicateProposal", err)
	}
}

func TestLedger_ReadMissingProposal(t *testing.T) {
	l := Open(t.TempDir())
	_, err := l.Read("deadbeef")
	if !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("got %v, want ErrProposalNotFound", err)
	}
}

func TestLedger_ReadTruncatedProposalFile(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	if err := os.MkdirAll(filepath.Join(dir, "ledger", "proposals"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A truncated JSON file: looks like it started fine, cuts off mid-object.
	truncated := []byte(`{"schema_version":1,"stack":"payments","kind":"change","intent":{"sum`)
	if err := os.WriteFile(filepath.Join(dir, "ledger", "proposals", "badid.prop.json"), truncated, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := l.Read("badid")
	if !errors.Is(err, ErrCorruptLedgerEntry) {
		t.Fatalf("got %v, want ErrCorruptLedgerEntry", err)
	}
}

func TestLedger_ReadCorruptedProposalFile(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	if err := os.MkdirAll(filepath.Join(dir, "ledger", "proposals"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Not JSON at all -- e.g. a partially-overwritten block on disk.
	garbage := []byte("\x00\x01\xffnot even close to json")
	if err := os.WriteFile(filepath.Join(dir, "ledger", "proposals", "badid2.prop.json"), garbage, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := l.Read("badid2")
	if !errors.Is(err, ErrCorruptLedgerEntry) {
		t.Fatalf("got %v, want ErrCorruptLedgerEntry", err)
	}
}

func TestLedger_CorruptedHeadFile(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ubx", "ledger.lock"), []byte("not-a-hash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := l.Head()
	if !errors.Is(err, ErrCorruptLedgerHead) {
		t.Fatalf("got %v, want ErrCorruptLedgerHead", err)
	}
}

// TestLedger_Chain_HeadPointsToMissingProposal_TeachingError is UBI-64's own
// founder-test finding, reproduced exactly: the head file is well-formed (a
// real 64-hex hash, unlike TestLedger_CorruptedHeadFile above) but no
// proposal exists for it -- e.g. because ledger/ was deleted by hand while
// .ubx/ was left in place. Every fold-touching command routes through
// Chain(), so this is the one chokepoint fix that reaches all of them.
func TestLedger_Chain_HeadPointsToMissingProposal_TeachingError(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)

	missing := strings.Repeat("3", 64)
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ubx", "ledger.lock"), []byte(missing+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := l.Chain()
	if !errors.Is(err, ErrBrokenLedgerHead) {
		t.Fatalf("Chain: got %v, want ErrBrokenLedgerHead", err)
	}
	for _, want := range []string{".ubx/ledger.lock", "ubx init --reset-ledger", "ubx verify", "deleted or moved"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing teaching text %q", err.Error(), want)
		}
	}
}

// TestLedger_InterruptedAppendResumes is UBI-32 Arc B's own real finding
// (ubiquex-knowledge/records/retired/architecture.md's "A real gap found while building this"): a
// crash between writing the proposal object and advancing the head used
// to leave no path to recovery at all -- a retry of the identical Append
// call reported ErrDuplicateProposal for a proposal that was never
// actually accepted (the head never moved). Reproduced directly here by
// poking the store the way a crash would leave it (object written, head
// untouched), then retrying through the normal, public Append path.
func TestLedger_InterruptedAppendResumes(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	ctx := context.Background()

	p := sampleProposal()
	settings := begun(t, l, p.Stack)
	next(t, l, p)
	hash, err := validateAndHash(p)
	if err != nil {
		t.Fatalf("validateAndHash: %v", err)
	}
	p.ID = hash
	p.Status = StatusAccepted
	p.Acceptance = &Acceptance{Method: "local", Approvers: []string{"tester"}, AcceptedAt: "2026-07-19T00:00:00Z"}

	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := l.store.WriteProposalIfAbsent(ctx, p.ID, b); err != nil {
		t.Fatalf("simulate interrupted append (write proposal, no head advance): %v", err)
	}
	if head, err := l.Head(); err != nil || head != settings {
		t.Fatalf("test setup: head = %q, err = %v -- want the one before the resume", head, err)
	}

	// The retry: exactly what a real retry after the crash would send.
	if err := l.Append(p); err != nil {
		t.Fatalf("Append (resume): %v, want a clean resume, not an error", err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != p.ID {
		t.Fatalf("head = %q, want %q -- the head must now be correctly advanced", head, p.ID)
	}

	// A third call for the same, now-truly-accepted proposal must still be
	// a genuine duplicate -- the fix must never weaken this case (row 5).
	if err := l.Append(p); !errors.Is(err, ErrDuplicateProposal) {
		t.Fatalf("got %v, want ErrDuplicateProposal on a genuinely-already-accepted retry", err)
	}
}

func TestAccept_RejectsAlreadyAccepted(t *testing.T) {
	l := Open(t.TempDir())
	p := sampleProposal()
	p.ID = "already-has-an-id"

	if _, err := acceptIn(l, p); !errors.Is(err, ErrAlreadyAccepted) {
		t.Fatalf("got %v, want ErrAlreadyAccepted", err)
	}
}

// ADR 0009 part 1: Read refuses an entry whose content no longer hashes
// to the id it is filed under, and says what to do about it.
func TestLedger_ReadRefusesAlteredEntry(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	accepted, err := acceptIn(l, sampleProposal())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger", "proposals", accepted.ID+".prop.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "postgres for payments", "edited later", 1)), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = l.Read(accepted.ID)
	if !errors.Is(err, ErrLedgerEntryAltered) {
		t.Fatalf("Read of an altered entry: %v, want ErrLedgerEntryAltered", err)
	}
	for _, want := range []string{accepted.ID, "ledger/proposals/" + accepted.ID + ".prop.json", "not to the id it is filed under", "ubx verify", "git checkout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not say %q: %v", want, err)
		}
	}
	if _, err := l.Chain(); !errors.Is(err, ErrLedgerEntryAltered) {
		t.Errorf("Chain over an altered entry: %v, want ErrLedgerEntryAltered", err)
	}

	// verify reads unverified and reports the mismatch as a finding.
	res, err := VerifyChain(l)
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(res.Findings))
	for _, f := range res.Findings {
		kinds = append(kinds, f.Kind)
	}
	if !containsKind(kinds, FindingHashMismatch) {
		t.Errorf("verify findings %v, want %s", kinds, FindingHashMismatch)
	}
}

// Content intact, id field rewritten: still not the entry filed here.
func TestLedger_ReadRefusesRewrittenIDField(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	accepted, err := acceptIn(l, sampleProposal())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger", "proposals", accepted.ID+".prop.json")
	raw, _ := os.ReadFile(path)
	other := strings.Repeat("e", 64)
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"id": "`+accepted.ID+`"`, `"id": "`+other+`"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = l.Read(accepted.ID)
	if !errors.Is(err, ErrLedgerEntryAltered) || !strings.Contains(err.Error(), "own id field says") {
		t.Fatalf("Read: %v, want ErrLedgerEntryAltered naming the id field", err)
	}
}

// An entry written by a newer ubx carries a field this binary does not
// declare, and its id was computed over that field. This binary drops the
// field, so it recomputes a different hash and cannot tell the entry from
// an altered one. Read refuses it with its own sentinel and says to
// upgrade, rather than calling it altered.
func TestLedger_ReadRefusesNewerFormatEntry(t *testing.T) {
	prev := ledgerFormatWarnWriter
	ledgerFormatWarnWriter = io.Discard
	t.Cleanup(func() { ledgerFormatWarnWriter = prev })

	dir := t.TempDir()
	l := Open(dir)
	accepted, err := acceptIn(l, sampleProposal())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ledger", "proposals", accepted.ID+".prop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	generic["field_from_the_future"] = "a value a newer ubx hashes"

	// The id a newer binary that declares the field would compute: the
	// same construction as Hash, over the entry with the field in it.
	idOver := func(m map[string]any) string {
		hashed := map[string]any{}
		for k, v := range m {
			hashed[k] = v
		}
		for _, f := range excludedHashFields {
			delete(hashed, f)
		}
		hb, _ := json.Marshal(hashed)
		canon, err := CanonicalJSONBytes(hb)
		if err != nil {
			t.Fatal(err)
		}
		return sha256Hex(append([]byte(hashDomainPrefix), canon...))
	}
	without := map[string]any{}
	for k, v := range generic {
		if k != "field_from_the_future" {
			without[k] = v
		}
	}
	if got := idOver(without); got != accepted.ID {
		t.Fatalf("the test's hash construction gives %s for the unmodified entry, Hash gave %s", got, accepted.ID)
	}
	newerID := idOver(generic)
	generic["id"] = newerID
	out, _ := json.MarshalIndent(generic, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "ledger", "proposals", newerID+".prop.json"), out, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = l.Read(newerID)
	if !errors.Is(err, ErrLedgerEntryNewerFormat) {
		t.Fatalf("Read: %v, want ErrLedgerEntryNewerFormat", err)
	}
	if errors.Is(err, ErrLedgerEntryAltered) {
		t.Errorf("a newer-format entry is reported as altered: %v", err)
	}
	if !strings.Contains(err.Error(), `"field_from_the_future"`) || !strings.Contains(err.Error(), "Upgrade ubx") {
		t.Errorf("refusal does not name the field and the fix: %v", err)
	}
}
