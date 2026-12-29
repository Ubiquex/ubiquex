package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Ledger is a per-stack append-only proposal chain, backed by a
// LedgerStore (UBI-32 Arc B, ubiquex-knowledge/records/retired/architecture.md — "LedgerStore
// interface"). Open constructs the git-directory reference
// implementation, matching ubiquex-knowledge/docs/engine/schema.md's Ledger layout, unchanged:
//
//	<dir>/
//	  ledger/proposals/<id>.prop.json
//	  .ubx/ledger.lock
//
// OpenStore wraps an arbitrary LedgerStore directly -- what a remote
// (s3://, gs://, azblob://) store uses.
type Ledger struct {
	dir   string // "" unless backed by the git-directory store; see Dir/Exists
	store LedgerStore

	// baseStore/externalStacks are UBI-32 Arc B's own addressing metadata
	// (ubiquex-knowledge/records/retired/architecture.md — Addressing): set only via OpenStoreForStack,
	// "" and nil for the ordinary Open/OpenStore cases. They exist purely
	// so core/resolver's own $cross "stack" resolution (refs.go's
	// resolveCross) can derive a SIBLING stack's address from the ledger
	// it already has in hand, without core/resolver ever needing its own
	// copy of .ubx/config or importing anything ledgerstore-shaped.
	baseStore      string
	externalStacks map[string]string

	// verified is non-nil only on a Ledger returned by Operation: the
	// proposals Read has already checked during that one operation
	// (UBI-325). A Ledger from Open, OpenStore or OpenStoreForStack never
	// has one, so a long-lived Ledger never answers "verified" from
	// memory.
	verified *verifiedSet

	// only is non-nil on a view returned by OnlyStack: the one stack whose
	// proposals the chain may hold.
	only *onlyStack

	// applying is set on the view LockApply returns: this operation holds
	// the stack's apply lock.
	applying bool

	// clear is shared by every view: what is known of the values the files
	// hold in clear, which Read and ApplyAttempts hide.
	clear *clearPlaces
}

// Open returns a Ledger backed by the git-directory reference
// implementation, rooted at dir. dir need not exist yet; it (and the
// ledger/proposals and .ubx subdirectories) are created on first Append.
func Open(dir string) *Ledger {
	return &Ledger{dir: dir, store: newGitLedgerStore(dir), clear: &clearPlaces{}}
}

// OpenStore returns a Ledger backed by an arbitrary LedgerStore -- the
// entry point a remote store's own opener uses (see ubiquex-knowledge/records/retired/architecture.md
// — Addressing). Carries no addressing metadata of its own; use
// OpenStoreForStack when $cross's own "stack" resolution needs to work
// against this ledger.
func OpenStore(store LedgerStore) *Ledger {
	return &Ledger{store: store, clear: &clearPlaces{}}
}

// OpenStoreForStack is OpenStore's richer sibling: base is this ledger's
// own configured [ledger] store address (the same string .ubx/config's
// store key names), external is .ubx/config's own [ledger.external]
// table (stack name -> a genuinely different base) -- both needed so a
// $cross "stack" reference resolved against this ledger can derive its
// neighbor's own address (ubiquex-knowledge/records/retired/architecture.md's own <base store>/
// <stack>/ rule) or honor an explicit external override, without
// core/resolver needing to read .ubx/config itself.
func OpenStoreForStack(store LedgerStore, base string, external map[string]string) *Ledger {
	return &Ledger{store: store, baseStore: base, externalStacks: external, clear: &clearPlaces{}}
}

// BaseStore returns the store address l was opened against (via
// OpenStoreForStack), or "" if none was given -- including for the
// ordinary git-directory Open/OpenStore cases.
func (l *Ledger) BaseStore() string { return l.baseStore }

// Dir returns the root directory l was opened with, or "" for a Ledger
// opened via OpenStore against a non-git-directory store.
func (l *Ledger) Dir() string { return l.dir }

// Exists reports whether l has ever actually been used -- distinct from
// "this ledger has no record of address X" (FoldState's own found=false),
// which never errors and never tells you whether the ledger itself was
// ever initialized at all. core/resolver (UBI-27) needs this distinction
// for a cross-stack pin against an empty/missing neighbor ledger_dir: "no
// ledger here at all" and "a real ledger that's simply never recorded
// this address" are different, both-real scenarios, not the same "not
// found."
func (l *Ledger) Exists() bool {
	exists, err := l.store.Exists(context.Background())
	return err == nil && exists
}

var (
	// ErrProposalNotFound means no ledger entry exists for the given ID.
	ErrProposalNotFound = errors.New("proposal not found in ledger")

	// ErrCorruptLedgerEntry means a ledger file exists but its contents
	// aren't a well-formed proposal record (truncated write, disk
	// corruption, hand-editing, ...).
	ErrCorruptLedgerEntry = errors.New("corrupt ledger entry")

	// ErrLedgerEntryAltered means a proposal entry parses but its content
	// does not hash to the id it is filed under: it was changed after it
	// was written (ADR 0009 part 1). Read refuses it.
	ErrLedgerEntryAltered = errors.New("ledger entry altered after it was written")

	// ErrLedgerEntryNewerFormat means a proposal entry does not hash to
	// its id and also carries fields this binary does not declare, so the
	// mismatch may be this binary's, not the entry's. Read refuses it all
	// the same: an entry that cannot be checked is not used unchecked.
	ErrLedgerEntryNewerFormat = errors.New("ledger entry was written by a newer ubx and cannot be checked by this one")

	// ErrCorruptLedgerHead means the ledger's own head pointer exists but
	// doesn't contain a well-formed hash.
	ErrCorruptLedgerHead = errors.New("corrupt ledger head")

	// ErrParentMismatch means a proposal's Parent doesn't match the
	// ledger's current head — it was resolved against a stale or wrong
	// chain position.
	ErrParentMismatch = errors.New("proposal parent does not match ledger head")

	// ErrDuplicateProposal means a proposal with this ID already exists in
	// the ledger. Ledger entries are immutable once written.
	ErrDuplicateProposal = errors.New("proposal already exists in ledger")

	// ErrBrokenLedgerHead means Head() resolved a well-formed hash, but no
	// proposal exists for it -- the ledger's own entry point is dangling,
	// as opposed to ErrProposalNotFound's broader "some proposal is
	// missing," which also covers a deeper broken parent link found mid-
	// history (UBI-64: deleting ledger/ while leaving .ubx/ in place
	// produces exactly this shape). Distinguished from that broader case
	// because it's immediately, specifically actionable: there is no
	// chain to walk at all yet, so Chain's every caller hits this first,
	// before any "which proposal in the history is bad" question even
	// applies.
	ErrBrokenLedgerHead = errors.New("ledger head references a proposal that no longer exists")
)

// ledgerLockTTL is the TTL a remote LedgerStore's own distributed lock
// uses to decide a lock is abandoned (ubiquex-knowledge/records/retired/architecture.md — "Locking: a
// TTL, not a PID, is the staleness signal"); the git-directory store
// ignores it entirely, since it has a strictly better signal available
// (process liveness). A package var, not a constant, so a live
// conformance test can shrink it instead of waiting out a real,
// multi-minute-scale TTL.
var ledgerLockTTL = 2 * time.Minute

// Head returns the current ledger head hash, or "" if the ledger has no
// accepted proposals yet (genesis state).
func (l *Ledger) Head() (string, error) {
	head, err := l.store.Head(context.Background())
	if err == nil && l.verified != nil {
		l.verified.observeHead(head)
	}
	return head, err
}

// Append writes p — which must already have ID/Status/Acceptance set, see
// Accept — to the ledger and advances the head to p.ID. It refuses to
// append if p.Parent doesn't match the current head, and refuses to
// overwrite an existing entry for the same ID (ledger entries are
// immutable once written).
//
// A proposal object that already exists is only treated as a genuine,
// already-accepted duplicate if the head already reflects it (this ID is
// the current head, or the head has moved on past it via some other
// proposal). If the object exists but the head still names this
// proposal's own Parent as current, Append resumes rather than refuses --
// a real gap found and closed in UBI-32 Arc B: a crash between writing
// the proposal object and advancing the head, before this fix, left no
// path to recovery at all (a retry of the identical Append would have
// reported ErrDuplicateProposal for a proposal that was never actually
// accepted). See ubiquex-knowledge/records/retired/architecture.md's own "A real gap found while
// building this" and ubiquex-knowledge/records/ledgerstore-adversarial.md's rows 4-5.
func (l *Ledger) Append(p *Proposal) error {
	if p.ID == "" {
		return errors.New("append: proposal has no ID (compute and set it first, e.g. via Accept)")
	}
	ctx := context.Background()

	// Locked for the whole check-then-write sequence below, not just the
	// final write -- two concurrent Accept calls that both read the same
	// head before either writes would otherwise both think they're
	// building on the current head and race to append (UBI-20 workstream
	// 4, ubiquex-knowledge/records/retired/architecture.md — Ledger lock). scan/why/status never call
	// Append, so they never contend for this.
	release, err := l.store.Lock(ctx, ledgerLockTTL)
	if err != nil {
		return fmt.Errorf("append: %w", err)
	}
	defer release(ctx)

	existing, readErr := l.store.ReadProposal(ctx, p.ID)
	switch {
	case readErr == nil:
		// The object already exists -- resolved below, once we know
		// whether the head already reflects it.
	case errors.Is(readErr, ErrStoreObjectNotFound):
		existing = nil
	default:
		return fmt.Errorf("append: %w", readErr)
	}

	head, err := l.store.Head(ctx)
	if err != nil {
		return fmt.Errorf("append: %w", err)
	}

	if existing != nil {
		if head != p.Parent {
			// Either already fully accepted (head is this ID, or has
			// moved past it via some other proposal) -- a genuine
			// duplicate either way.
			return fmt.Errorf("append: %w: %s", ErrDuplicateProposal, p.ID)
		}
		// Interrupted append: the object landed, the head never advanced.
		// Confirm the existing bytes really do parse before completing
		// the resume -- a corrupt object here is a real corruption
		// finding, never silently papered over.
		var existingProp Proposal
		if err := json.Unmarshal(existing, &existingProp); err != nil {
			return fmt.Errorf("append: %w: %v", ErrCorruptLedgerEntry, err)
		}
		if err := l.store.AdvanceHead(ctx, head, p.ID); err != nil {
			return fmt.Errorf("append: %w", err)
		}
		l.verified.reset(p.ID)
		return nil
	}

	if p.Parent != head {
		return fmt.Errorf("append: %w: proposal parent %q, ledger head %q", ErrParentMismatch, p.Parent, head)
	}

	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("append: marshal proposal: %w", err)
	}
	if err := l.store.WriteProposalIfAbsent(ctx, p.ID, b); err != nil {
		return fmt.Errorf("append: %w", err)
	}
	if err := l.store.AdvanceHead(ctx, head, p.ID); err != nil {
		return fmt.Errorf("append: %w", err)
	}
	l.verified.reset(p.ID)
	return nil
}

// Read loads one proposal record by ID and checks that its content
// hashes to that ID (ADR 0009 part 1). A missing file reports
// ErrProposalNotFound; a truncated or otherwise malformed file reports
// ErrCorruptLedgerEntry; content that no longer hashes to the ID it is
// filed under reports ErrLedgerEntryAltered, or ErrLedgerEntryNewerFormat
// when the entry carries fields this binary cannot read and so cannot
// check. Never a panic or a silently-wrong partial value.
//
// The check lives here rather than in any one caller because every reader
// of a proposal is entitled to it: a content-addressed store whose reads
// do not verify addressing is not one. The single deliberate exception is
// readUnverified, used only by VerifyChain, whose job is to report a bad
// hash rather than stop at it.
//
// On a Ledger returned by Operation, an entry whose bytes are exactly the
// ones that already passed this check during the operation is not hashed
// again (UBI-325). Any other bytes are checked in full.
//
// What it returns has a fingerprint for each sensitive value that the file is
// known to hold in clear (clear.go).
func (l *Ledger) Read(id string) (*Proposal, error) {
	p, raw, err := l.readUnverified(id)
	if err != nil {
		return nil, err
	}
	if !l.verified.holds(id, raw) {
		if err := l.checkFiledUnder(p, raw, id); err != nil {
			return nil, err
		}
		l.verified.add(id, raw)
	}
	return l.mask(p)
}

// readUnverified is Read without the content-hash check. It has exactly
// one caller, VerifyChain, which recomputes the hash itself and reports a
// mismatch as FindingHashMismatch with the rest of the chain's findings.
// Routing verify through the verified Read would turn every hash mismatch
// into a FindingCorruptEntry that stops the walk, which is the report
// verify exists to make. Do not add callers: anything that uses a
// proposal's content rather than auditing it goes through Read.
func (l *Ledger) readUnverified(id string) (*Proposal, []byte, error) {
	b, err := l.store.ReadProposal(context.Background(), id)
	if errors.Is(err, ErrStoreObjectNotFound) {
		return nil, nil, fmt.Errorf("proposal %s: %w", id, ErrProposalNotFound)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read proposal %s: %w", id, err)
	}
	var p Proposal
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, nil, fmt.Errorf("proposal %s: %w: %v", id, ErrCorruptLedgerEntry, err)
	}
	warnIfNewerLedgerFormat(b, id)
	return &p, b, nil
}

// checkFiledUnder is Read's ADR 0009 part 1 check: p, read from the entry
// filed under id, must carry that id and hash to it.
//
// The refusal is written for the person who hits it, who is usually not
// an attacker but someone whose ledger met a bad merge, a truncated sync
// or a hand edit, and who until this check existed would have had the
// entry used without complaint. So it says what is wrong, that nothing
// built on the entry was used, and how to get back to a working ledger.
//
// It hashes with hashForVerification, a single canonicalization run, not
// Hash's double run (ADR 0009's 2026-12-20 amendment). The double run
// guards the write path, where an id is minted and a nondeterministic
// canonicalization would mint one nothing can reproduce. Here a
// nondeterministic canonicalization shows up as a mismatch, which
// refuses, so a second run would only repeat the cost.
func (l *Ledger) checkFiledUnder(p *Proposal, raw []byte, id string) error {
	if onContentVerified != nil {
		onContentVerified(id)
	}
	recomputed, herr := hashForVerification(p)
	if herr == nil && recomputed == id && p.ID == id {
		return nil
	}
	if err := refuseNewerEntry(raw, id); err != nil {
		return err
	}
	var what string
	switch {
	case herr != nil:
		what = fmt.Sprintf("can no longer be hashed (%v)", herr)
	case recomputed != id:
		what = fmt.Sprintf("now hashes to %s, not to the id it is filed under", shortID(recomputed))
	default:
		what = fmt.Sprintf("is filed under this id but its own id field says %s", shortID(p.ID))
	}
	return fmt.Errorf("proposal %s: %w: %s %s. "+
		"ubx will not use it, so nothing that depends on it was used or applied. %s",
		id, ErrLedgerEntryAltered, l.proposalEntryName(id), what, l.alteredEntryRemedy(id))
}

// proposalEntryName names where the entry for id lives, as specifically
// as the store allows.
func (l *Ledger) proposalEntryName(id string) string {
	if l.dir != "" {
		return filepath.Join("ledger", "proposals", id+".prop.json")
	}
	return "the ledger store's entry for this proposal"
}

// alteredEntryRemedy is what to do about an altered entry. A ledger entry
// is never edited, so the fix is always to put the original bytes back;
// an intended change goes through plan and approval like any other.
func (l *Ledger) alteredEntryRemedy(id string) string {
	if l.dir != "" {
		path := l.proposalEntryName(id)
		return fmt.Sprintf("Run `ubx verify` to see every affected entry, then restore this one from version control "+
			"(`git log -p -- %s` shows what changed, `git checkout <commit> -- %s` puts it back). "+
			"If the edit was meant as a change, it cannot be made by editing the ledger: revert the file, then plan the change and approve it", path, path)
	}
	return "Run `ubx verify` to see every affected entry, then restore this one from the store's own versioning or backup. " +
		"If the edit was meant as a change, it cannot be made by editing the ledger: restore the entry, then plan the change and approve it"
}

// ledgerFormatWarnWriter is where the newer-ledger advisory goes. A
// package var so a test can capture it, defaulting to stderr, matching
// the one other place in this codebase where a library layer has an
// advisory a user genuinely needs (provider's own
// generated_by_binary_version fallback).
var ledgerFormatWarnWriter io.Writer = os.Stderr

// warnedNewerLedger fires the advisory once per process rather than once
// per proposal. A chain of five hundred would otherwise print it five
// hundred times, which is its own kind of silence.
//
// A pointer rather than a value so a test can reset it by swapping in a
// fresh one. Copying a sync.Once to save and restore it copies its lock,
// which go vet rejects, correctly.
var warnedNewerLedger = new(sync.Once)

// unknownFieldPrefix is what encoding/json says when a strict decode
// meets a field the structs do not declare. There is no exported error
// type for it, so the string is the contract. If a future Go changes the
// wording this check silently stops firing, which is the same silence it
// was written to end: the test below pins it against the real decoder
// rather than against a copy of the string.
const unknownFieldPrefix = "json: unknown field "

// refuseNewerEntry is the refusal of an entry that does not hash to its id, if
// that can come from a field that this ubx does not know, or nil.
func refuseNewerEntry(raw []byte, id string) error {
	field, ok := unknownLedgerField(raw)
	if !ok {
		return nil
	}
	return fmt.Errorf("proposal %s: %w: it carries %s, which this binary does not understand. "+
		"Fields it cannot read are dropped, so it cannot check that the entry still hashes to its id, "+
		"and it refuses to use an entry it cannot check. This does not mean that somebody changed the ledger. "+
		"Nothing that depends on it was used or applied. Upgrade ubx and run the command again",
		id, ErrLedgerEntryNewerFormat, field)
}

// warnIfNewerLedgerFormat says so when a ledger entry carries fields this
// binary does not understand.
//
// # The problem it makes visible
//
// An entry is checked by re-hashing the DESERIALISED proposal, and
// encoding/json silently drops any field the reading structs do not know.
// So a binary older than the ledger it is reading computes a different
// hash. ubx verify reported the chain as BROKEN for that until UBI-390:
// not "written by a newer version", but broken, by the one tool whose job
// is saying whether the ledger is intact.
//
// That is not hypothetical. Modification.provider (UBI-43) and
// Modification.sources (UBI-281) are both additive fields on typed
// hashed content, so every binary predating each of them mis-reports
// every ledger written since.
//
// # Where this is a warning and where it is a refusal
//
// Here, on every read, it is a warning: it changes no outcome, it makes
// the outcome legible. It used to be the whole story, on the reasoning
// that refusing to read turns a silent problem into a hard stop for
// someone whose ledger is fine.
//
// ADR 0009 part 1 changed that for Read. Read now checks that an entry
// hashes to its id, and an older binary cannot do that for an entry
// carrying fields it drops, so Read refuses such an entry with
// ErrLedgerEntryNewerFormat and says to upgrade. The trade the old
// reasoning weighed is real and was taken the other way: an entry that
// cannot be checked is not used unchecked, because the same mismatch is
// what an altered entry looks like. ubx verify reads through
// readUnverified and compares the hashes itself, and it ends with the same
// refusal (refuseNewerEntry), because it could not check the ledger.
//
// # Why schema_version cannot do this job
//
// An additive field deliberately does not bump it (ubiquex-knowledge/docs/engine/schema.md's own
// destroys amendment draws that line), so a version comparison sees
// nothing wrong and then mis-hashes anyway. A strict decode names the
// real condition, which is not "the version differs" but "this entry
// contains something I do not understand, so any hash I compute from it
// is meaningless".
//
// Costs one extra parse per proposal until it fires, measured at roughly
// 39us on a 25-resource proposal, against file I/O that dwarfs it.
func warnIfNewerLedgerFormat(raw []byte, id string) {
	field, ok := unknownLedgerField(raw)
	if !ok {
		return
	}
	warnedNewerLedger.Do(func() {
		fmt.Fprintf(ledgerFormatWarnWriter,
			"warning: this ledger was written by a newer ubx: proposal %s carries %s, which this binary does not understand.\n"+
				"  Fields it cannot read are dropped, so it may not be able to check this ledger. That does not mean that somebody changed it.\n"+
				"  Upgrade ubx before using this ledger.\n",
			shortID(id), field)
	})
}

// unknownLedgerField reports the first field in raw that the Proposal
// structs do not declare, if any.
func unknownLedgerField(raw []byte) (string, bool) { return unknownField(raw, new(Proposal)) }

// unknownField reports the first field in raw that into's type does not
// declare, if any.
func unknownField(raw []byte, into any) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(into)
	if err == nil || !strings.HasPrefix(err.Error(), unknownFieldPrefix) {
		// Anything else is either fine or a malformed entry the lenient
		// decode already rejected.
		return "", false
	}
	return strings.TrimPrefix(err.Error(), unknownFieldPrefix), true
}

// shortID trims a proposal id for a message a human reads, matching the
// 12-char convention every other surface uses.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12] + "…"
	}
	return id
}

// brokenHeadDetail builds the UBI-64 teaching diagnostic for a head that
// resolves to a well-formed hash naming no proposal that actually exists --
// phrased differently for the git-directory store (which names the exact
// local file to remove) than for a remote store (no local file exists to
// point at; the fix, if any, is resetting the store's own head object).
// suggestVerify is false when this text is embedded inside ubx verify's own
// output, where telling the user to run verify would be circular.
func (l *Ledger) brokenHeadDetail(head string, suggestVerify bool) string {
	short := head
	if len(short) > 12 {
		short = short[:12] + "…"
	}
	var where, remedy string
	if l.dir != "" {
		where = fmt.Sprintf("the ledger head (.ubx/ledger.lock) references proposal %s", short)
		remedy = "the ledger directory may have been deleted or moved -- if this is intentional (starting fresh), remove .ubx/ledger.lock (or run `ubx init --reset-ledger`); if not, restore the ledger files"
	} else {
		where = fmt.Sprintf("the ledger's head object references proposal %s", short)
		remedy = "the store's proposal objects may have been partially wiped or restored from an incomplete backup -- if this is intentional (starting fresh), reset the store's head; if not, restore the missing proposal objects"
	}
	detail := fmt.Sprintf("%s, which does not exist in the ledger store -- %s.", where, remedy)
	if suggestVerify {
		detail += " `ubx verify` can assess the damage."
	}
	return detail
}
