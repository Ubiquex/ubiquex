package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// ErrNoLedgerHead means that a ledger has entries and nothing says which of them is
// the newest. It is not a new ledger, and whoever took it for one would begin a
// second chain beside the first.
var ErrNoLedgerHead = errors.New("the ledger has entries, and nothing says which one is the newest")

// headWait is how long a ledger with a single entry and no head is asked again. Its
// first append writes the entry, and then the head.
var headWait = []time.Duration{0, 50 * time.Millisecond, 100 * time.Millisecond}

// storeHead is the head that the store has. If it has none, there must be no entry
// either. except is an entry that may be there all the same, or "".
func (l *Ledger) storeHead(ctx context.Context, except string) (string, error) {
	head, err := l.store.Head(ctx)
	if err != nil || head != "" {
		return head, err
	}
	ids, err := l.store.ListProposals(ctx)
	if err != nil {
		return "", fmt.Errorf("the ledger has no head, and its entries can't be listed: %w", err)
	}
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == except })
	if len(ids) == 0 {
		return "", nil
	}
	for i, wait := range headWait {
		if i > 0 && len(ids) > 1 {
			break
		}
		time.Sleep(wait)
		if head, err := l.store.Head(ctx); err != nil || head != "" {
			return head, err
		}
	}
	return "", l.noHead(ids)
}

// noHead is the error for a ledger that has the entries ids and no head.
func (l *Ledger) noHead(ids []string) error {
	// It is asked for the chain to each of several entries, and none of them is the
	// one that an operation goes by.
	bare := *l
	bare.verified = nil

	// An entry that can't be read, or that is gone, can be the newest one. Then the
	// one before it looks like that.
	broken := l.appliedAndGone(ids)
	parents := map[string]bool{}
	for _, id := range ids {
		raw, err := l.store.ReadProposal(context.Background(), id)
		if err != nil {
			broken = err
			continue
		}
		var p struct {
			Parent string `json:"parent"`
		}
		if err := json.Unmarshal(raw, &p); err == nil {
			parents[p.Parent] = true
		}
	}
	var newest []string
	for _, id := range slices.Sorted(slices.Values(ids)) {
		if parents[id] {
			continue
		}
		if _, err := bare.ChainFrom(id); err != nil {
			if errors.Is(err, ErrLedgerFromBefore) || errors.Is(err, ErrLedgerEntryNewerFormat) {
				return err
			}
			broken = err
			continue
		}
		newest = append(newest, id)
	}

	where, lost := "the object head-hint", "the objects under heads/ are missing"
	if l.dir != "" {
		where, lost = ".ubx/ledger.lock", "there is no .ubx/ledger.lock, or nothing is in it"
	}
	var back string
	switch {
	case broken != nil:
		back = fmt.Sprintf("Restore it from where the ledger is kept, with its entries. Not all of these check out, so nothing here says which hash belongs in %s: %v", where, broken)
	case len(newest) == 1:
		back = fmt.Sprintf("Restore what is missing from where the ledger is kept. Without a copy: the entries make one chain that checks out, and its newest is %s. If that is the newest approval you know of, write this hash to %s, and run `ubx verify`", newest[0], where)
	default:
		back = fmt.Sprintf("Restore what is missing from where the ledger is kept. Without a copy: each of these can be the newest, and only who knows which approval was the last can say which one is: %s. Write its hash to %s, and run `ubx verify`", strings.Join(newest, ", "), where)
	}
	return fmt.Errorf("%w: %s, and %d in %s. ubx takes this for no new stack, and changes nothing. %s",
		ErrNoLedgerHead, lost, len(ids), l.entriesAre(), back)
}

// appliedAndGone is an error if there is an apply record of an entry that isn't
// among ids.
func (l *Ledger) appliedAndGone(ids []string) error {
	lister, ok := l.store.(ApplyLister)
	if !ok {
		return nil
	}
	attempts, err := lister.ListAllApplyAttempts(context.Background())
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(attempts)) {
		if !slices.Contains(ids, id) {
			return fmt.Errorf("%w: %s, which was applied", ErrProposalNotFound, id)
		}
	}
	return nil
}

func (l *Ledger) entriesAre() string {
	if l.dir != "" {
		return "ledger/proposals"
	}
	return "proposals/"
}
