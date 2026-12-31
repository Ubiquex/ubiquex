package core

import (
	"encoding/json"
	"errors"
	"fmt"
)

// The id of a proposal is what somebody approves, so it can't cover the approval.
// The next proposal does: it names the hash of its parent's acceptance beside the
// parent, and both are in its own id. An apply record names the approval that it ran
// on. So an approval is covered once something comes after it or was applied on it.

// acceptanceHashDomainPrefix is that of an acceptance, as hashDomainPrefix is that
// of a proposal.
const acceptanceHashDomainPrefix = "ubx:acceptance:v1\n"

// ErrAcceptanceAltered refuses a ledger with an entry that has another approval than
// what came after it names.
var ErrAcceptanceAltered = errors.New("the approval of a ledger entry was changed after it was given")

// entry is a proposal as the ledger has it.
type entry struct {
	*Proposal
	raw            []byte
	acceptanceHash string // "" if it has no acceptance
}

// decodeEntry is the entry that raw is. The hash is over what raw says, so it covers a
// field that this ubx does not know. What is hashed is what p.Acceptance is made of,
// also if raw has the key twice.
func decodeEntry(raw []byte) (*entry, error) {
	var in struct {
		Proposal
		Acceptance json.RawMessage `json:"acceptance"` // in place of Proposal's
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	e := &entry{Proposal: &in.Proposal, raw: raw}
	if len(in.Acceptance) == 0 {
		return e, nil
	}
	if err := json.Unmarshal(in.Acceptance, &e.Acceptance); err != nil || e.Acceptance == nil {
		return e, err
	}
	canon, err := CanonicalJSONBytes(in.Acceptance)
	if err != nil {
		return nil, fmt.Errorf("its acceptance can't be hashed: %w", err)
	}
	e.acceptanceHash = sha256Hex(append([]byte(acceptanceHashDomainPrefix), canon...))
	return e, nil
}

// SetParent makes p the proposal that comes after the entry id of l. That is ""
// for the first one. p has its entries by then, and says where they happen from what
// the settings are at that entry.
func (l *Ledger) SetParent(p *Proposal, id string) error {
	p.Parent, p.ParentAcceptance, p.Resolution.Providers = id, "", nil
	if id == "" {
		return nil
	}
	parent, err := l.read(id)
	if err != nil {
		return err
	}
	p.ParentAcceptance = parent.acceptanceHash
	if !p.Kind.NeedsApply() {
		return nil
	}
	chain, err := l.ChainFrom(id)
	if errors.Is(err, ErrAcceptanceAltered) || errors.Is(err, ErrMisplacedEntry) {
		return nil // which VerifyPlan refuses p for
	}
	if err != nil {
		return err
	}
	p.Resolution.Providers = p.where(chain)
	return nil
}

// checkParentAcceptance refuses p if what it names as the approval of its parent is
// not that of the entry in l.
func (l *Ledger) checkParentAcceptance(p *Proposal) error {
	if p.Parent == "" {
		return nil
	}
	parent, err := l.read(p.Parent)
	if err != nil {
		return err
	}
	if p.ParentAcceptance == "" || p.ParentAcceptance != parent.acceptanceHash {
		return fmt.Errorf("%w: it does not name the approval that the ledger has for proposal %s, the one before it. "+
			"Either it was edited after it was made, or that approval was changed. Run `ubx verify`, and plan the change again", ErrDisagreesWithLedger, p.Parent)
	}
	return nil
}

// acceptanceSays is what is wrong with the approval of e, if next is the entry after
// it, or "".
func (e *entry) acceptanceSays(next *entry) string {
	switch {
	case e.acceptanceHash == "":
		return "it has no approval, and ubx puts nothing in a ledger without one"
	case next != nil && next.ParentAcceptance != e.acceptanceHash:
		return "its approval is not the one that proposal " + next.ID + ", which comes after it, names"
	}
	return ""
}

// appliedOnSays is the same for attempts, the apply records of e. covered is
// whether one of them names an approval at all.
func (e *entry) appliedOnSays(attempts []*ApplyRecord) (says string, covered bool) {
	for _, a := range attempts {
		if a.AcceptanceHash == "" {
			continue
		}
		covered = true
		if a.AcceptanceHash != e.acceptanceHash {
			return fmt.Sprintf("its approval is not the one that attempt %d to apply it ran on, by the record of that", a.Attempt), true
		}
	}
	return "", covered
}

// checkAcceptances refuses chain if the approval of an entry in it was changed. What
// comes after an entry covers its approval, and for the last one that can only be an
// apply.
func (l *Ledger) checkAcceptances(chain []*entry) error {
	for i, e := range chain {
		var says string
		if i+1 < len(chain) {
			says = e.acceptanceSays(chain[i+1])
		} else if says = e.acceptanceSays(nil); says == "" && e.Kind.NeedsApply() {
			attempts, err := l.applyAttempts(e.ID)
			if err != nil {
				return err
			}
			says, _ = e.appliedOnSays(attempts)
		}
		if says != "" {
			return fmt.Errorf("proposal %s: %w: %s. ubx will not use it, so nothing that depends on it was used or applied. %s",
				e.ID, ErrAcceptanceAltered, says, l.alteredEntryRemedy(e.ID))
		}
	}
	return nil
}
