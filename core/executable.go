package core

import (
	"errors"
	"fmt"
	"slices"
)

// ErrAcceptanceNotExecutable means a proposal's acceptance is not one apply
// executes: its method is removed, unknown or empty (ADR 0009 part 3), or
// it names a render that is missing or does not hash to its name (part 2).
// The proposal stays in the ledger as history either way; ubx verify still
// reports on it. Only execution is refused.
var ErrAcceptanceNotExecutable = errors.New("acceptance cannot be executed")

// Acceptance tiers an apply record names (ApplyRecord.AcceptanceTier).
const (
	// AcceptanceTierLoopback: the acceptance is method loopback, and before
	// executing apply read the render its rendered_hash names and found
	// those bytes hash to it.
	AcceptanceTierLoopback = "loopback_render_checked"

	// AcceptanceTierConvenience: the acceptance is method local, the
	// convenience tier `ubx accept` and `ubx ship` write. It carries no
	// rendered_hash, so nothing about what the approver saw was re-derived
	// before executing. Recorded so the ledger says so, rather than letting
	// a local execution read the same as a checked one.
	AcceptanceTierConvenience = "convenience"
)

// CheckExecutable is what ADR 0009 parts 2 and 3 require of an acceptance
// before anything is executed on it. It returns the tier to record on the
// apply record, or an error wrapping ErrAcceptanceNotExecutable whose text
// says what is wrong and what to do.
//
// It reads, and never re-renders. Re-rendering would couple execution to
// the renderer's version, so a renderer change would strand every
// acceptance written before it; hashing the stored bytes has no such
// coupling and catches both a rendered_hash naming nothing and a render
// altered after it was stored. That the proposal's content still hashes to
// its id is part 1, checked by Read: CheckExecutable assumes p came from
// Read, and relies on it.
//
// A nil acceptance is the caller's own "not accepted" case and is reported
// here only as a fallback.
func (l *Ledger) CheckExecutable(p *Proposal) (string, error) {
	a := p.Acceptance
	if a == nil {
		return "", fmt.Errorf("proposal %s: %w: it has no acceptance", p.ID, ErrAcceptanceNotExecutable)
	}
	if says := a.NotAsWritten(); says != "" {
		return "", fmt.Errorf("proposal %s: %w: %s. %s", p.ID, ErrAcceptanceNotExecutable, says, l.alteredEntryRemedy(p.ID))
	}
	switch a.Method {
	case MethodLoopback:
		if err := l.checkLoopbackRender(p.ID, a.RenderedHash); err != nil {
			return "", err
		}
		return AcceptanceTierLoopback, nil
	case MethodLocal:
		return AcceptanceTierConvenience, nil
	}
	method := fmt.Sprintf("%q", a.Method)
	if a.Method == "" {
		method = "empty"
	}
	return "", fmt.Errorf("proposal %s: %w: its acceptance method is %s, and apply executes only %s and %s. "+
		"No version of ubx writes that method, so the acceptance was written or edited by hand. "+
		"Run `ubx verify`, restore the proposal file from version control, or plan the change again and approve it on the approval page",
		p.ID, ErrAcceptanceNotExecutable, method, MethodLoopback, MethodLocal)
}

// NotAsWritten is what a has that no ubx writes with its method, or "". Nothing covers
// the approval of the newest entry until something comes after it, and this finds one
// that got another method in the meantime.
func (a *Acceptance) NotAsWritten() string {
	fromPage := slices.Equal(a.Approvers, []string{LoopbackApprover})
	switch {
	case a.Method == MethodLocal && (a.RenderedHash != "" || slices.Contains(a.Approvers, LoopbackApprover)):
		return "its acceptance has the method " + MethodLocal + ", and what else is in it is of an approval on the approval page. ubx writes no such acceptance, so it was edited"
	case a.Method == MethodLoopback && !fromPage:
		return "its acceptance has the method " + MethodLoopback + ", and not the approver " + LoopbackApprover + " that goes with it. ubx writes no such acceptance, so it was edited"
	}
	return ""
}

// Approval is what an apply record says about the approval it ran on.
type Approval struct {
	Tier string // AcceptanceTierLoopback or AcceptanceTierConvenience
	Hash string
}

// ReadForExecution is the whole of ADR 0009's gate, for a caller about to
// execute proposal id: it walks the chain from the head, so every entry an
// execution will fold is known to hash to its id, and to have the approval it was
// given, before anything runs rather than when the fold first touches it (part 1).
// Then it checks the acceptance of the proposal (parts 2 and 3). It returns the
// proposal, and what to say of its approval in the apply record.
//
// The proposal has to be in that chain. A file that is only stored beside it is
// nothing that the ledger records.
//
// The chain walk costs one fold, measured with the part 1 check at
// UBI-324; an execution folds the chain anyway.
func (l *Ledger) ReadForExecution(id string) (*Proposal, Approval, error) {
	if _, err := l.Read(id); err != nil {
		return nil, Approval{}, err
	}
	head, err := l.Head()
	if err != nil {
		return nil, Approval{}, err
	}
	chain, err := l.entriesFrom(head)
	if err != nil {
		return nil, Approval{}, fmt.Errorf("proposal %s builds on a ledger entry that fails the same check: %w", id, err)
	}
	at := slices.IndexFunc(chain, func(e *entry) bool { return e.ID == id })
	if at < 0 {
		return nil, Approval{}, fmt.Errorf("proposal %s: %w: it is stored, and the ledger's head does not lead to it", id, ErrAcceptanceNotExecutable)
	}
	e := chain[at]
	tier, err := l.CheckExecutable(e.Proposal)
	if err != nil {
		return nil, Approval{}, err
	}
	return e.Proposal, Approval{Tier: tier, Hash: e.acceptanceHash}, nil
}

// checkLoopbackRender is ADR 0009 part 2: a loopback acceptance's
// rendered_hash must name a stored render whose bytes hash to it.
func (l *Ledger) checkLoopbackRender(id, renderedHash string) error {
	const restore = "Restore the ledger's rendered/ and proposals/ files from version control, or plan the change again and approve it on the approval page"
	if renderedHash == "" {
		return fmt.Errorf("proposal %s: %w: its loopback acceptance carries no rendered_hash, so there is no record of what the approver was shown. "+
			"The approval page always writes one, so the acceptance was edited after it was written. %s",
			id, ErrAcceptanceNotExecutable, restore)
	}
	if !IsHash(renderedHash) {
		return fmt.Errorf("proposal %s: %w: its acceptance's rendered_hash %q is not a 64-character hash, so the acceptance was edited after it was written. %s",
			id, ErrAcceptanceNotExecutable, renderedHash, restore)
	}
	_, err := l.ReadRendered(renderedHash)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrStoreObjectNotFound):
		return fmt.Errorf("proposal %s: %w: its acceptance says the approver was shown render %s, and no such render is stored. "+
			"Either the acceptance's rendered_hash was edited, or the render file was deleted. %s",
			id, ErrAcceptanceNotExecutable, shortID(renderedHash), restore)
	case errors.Is(err, ErrRenderedHashMismatch):
		return fmt.Errorf("proposal %s: %w: the stored render its acceptance names (%s) no longer hashes to that name, so what is stored is not what the approver was shown. %s",
			id, ErrAcceptanceNotExecutable, shortID(renderedHash), restore)
	default:
		return fmt.Errorf("proposal %s: reading the render its acceptance names: %w", id, err)
	}
}
