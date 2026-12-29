package core

import (
	"errors"
	"fmt"
)

// A ledger is one stack's. Its first entry is the first settings of the stack,
// and every other entry is of the same stack
// (ubiquex-knowledge/decisions/0019-no-config-file.md). Append writes nothing that
// breaks this, every walk of a chain refuses one that is broken, and `ubx verify`
// says where.

// ErrFirstEntry refuses to begin a ledger with anything but settings.
var ErrFirstEntry = errors.New("the first entry of a ledger is the settings of its stack, so those have to be proposed and approved first")

// ErrMisplacedEntry refuses a ledger with an entry that ubx would not have put
// where it is.
var ErrMisplacedEntry = errors.New("the ledger has an entry that ubx did not put there")

// misplaced says what is wrong with p in the ledger that begins with first, or returns "".
// first is nil for the first entry.
func misplaced(p, first *Proposal) string {
	switch {
	case p.Kind == KindSettings && p.Settings == nil:
		return "it is a settings proposal without settings"
	case first == nil && p.Kind != KindSettings:
		return fmt.Sprintf("it is the first entry and of kind %s, and a ledger begins with the settings of its stack", p.Kind)
	case first == nil && p.Settings.Before != nil:
		return "it is the first entry, and it says that there were settings before it"
	case first == nil && p.ParentAcceptance != "":
		return "it is the first entry, and it names the approval of one before it"
	case first == nil:
		return ""
	case p.Stack != first.Stack:
		return "it is of another stack than the first entry"
	case p.ParentAcceptance == "":
		return namesNoApproval
	case p.Kind == KindSettings && p.Settings.Before == nil:
		return "it says that these are the first settings of the stack, and it is not the first entry"
	}
	return ""
}

// namesNoApproval comes last in misplaced, so nothing else is wrong with an entry that
// it is said of.
const namesNoApproval = "it does not name the approval of the entry before it"

// fromBefore reports whether p, the entry at index at of a chain, is what a ledger
// from before v0.1.0 has there. Those don't begin with settings, and the last ones do
// but name no approval.
func fromBefore(p *Proposal, at int) bool {
	return at == 0 && p.Kind != KindSettings || at == 1 && p.ParentAcceptance == ""
}

// checkPlaces refuses chain, a whole one, if an entry in it is misplaced.
func checkPlaces(chain []*Proposal) error {
	var first *Proposal
	for i, p := range chain {
		if fromBefore(p, i) {
			return fmt.Errorf("proposal %s: %w", p.ID, ErrLedgerFromBefore)
		}
		if says := misplaced(p, first); says != "" {
			return fmt.Errorf("proposal %s: %w: %s. Nothing that depends on it was used or applied. Run `ubx verify` to see every such entry", p.ID, ErrMisplacedEntry, says)
		}
		first = chain[0]
	}
	return nil
}

// checkNext refuses p as the next entry of l, after the one that it names. That
// one's stack is the ledger's, because it came through here too.
func (l *Ledger) checkNext(p *Proposal) error {
	var before *Proposal
	if p.Parent != "" {
		var err error
		if before, err = l.Read(p.Parent); err != nil {
			return err
		}
	} else if p.Kind != KindSettings {
		return ErrFirstEntry
	}
	if says := misplaced(p, before); says != "" {
		return fmt.Errorf("the proposal can't be the next entry of this ledger: %s", says)
	}
	if p.Acceptance == nil {
		return errors.New("the proposal can't be the next entry of this ledger: nobody has approved it")
	}
	return l.checkParentAcceptance(p)
}
