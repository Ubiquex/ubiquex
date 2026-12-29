// Package approval takes a pending proposal to a human, somewhere the
// agent that authored it cannot act, and records the human's approval as
// an acceptance (UBI-295).
//
// An agent can plan a change and ask for it to be applied. It cannot
// approve one: no MCP tool creates an acceptance, so the agent has nothing
// to call. Approval happens through a Channel instead, which hands the
// agent a Handle (a place to send a human) and never anything that would
// let the agent approve by itself.
//
// One implementation exists, Loopback: a page served on the loopback
// interface of the machine running `ubx mcp`. It shows the human the
// deterministic render of the proposal (core.RenderProposal), stores those
// exact bytes before showing them, and on approval writes an acceptance
// whose RenderedHash names them. A hosted channel would satisfy the same
// interface.
package approval

import (
	"context"
	"errors"

	"github.com/ubiquex/ubiquex/core"
)

// Channel takes a pending proposal to a human for approval.
//
// Request never approves anything and never returns something that could.
// It returns where a human goes to approve; the acceptance is written by
// the channel when, and only if, a human does.
type Channel interface {
	Request(stack, proposalHash string) (Handle, error)
}

// Handle is where a human approves one pending proposal.
type Handle struct {
	Stack        string
	ProposalHash string
	// URL is what a human opens. It carries no credential: holding it
	// lets you look at the proposal and click, nothing more, which is
	// exactly what the agent is meant to pass on to the human.
	URL string
	// Method is the Acceptance.Method an approval through this handle
	// records.
	Method string
}

// Pending is one proposal a channel can show a human, found by Lookup.
//
// Exactly one of Draft, Accepted and Declined is set. Draft is a resolved
// proposal that is not in the ledger yet, already checked to hash to the
// handle it was looked up under. The channel may write to it. Accepted is the
// ledger's own entry, when the proposal was approved already. Declined is
// what a human said when they declined it.
type Pending struct {
	Ledger   *core.Ledger
	Close    func() error
	Draft    *core.Proposal
	Accepted *core.Proposal
	Declined *Declined

	// Effect and InTheWay are what the page says of an Accepted that has
	// settings: whether they are in effect, and what keeps ubx from using them.
	Effect, InTheWay string

	// Awaited says that the agent is waiting for the human's answer or, if
	// there is one, that it was when the answer came. It then has the answer,
	// and has gone on if it was an approval.
	Awaited bool

	// Shown, if set, is called when the page has shown Draft to somebody.
	Shown func()

	// Recheck, if set, is called by Accept before Draft is accepted, with no apply of
	// the stack running if Draft is one that waits for those. It refuses if
	// what Draft was made from is not so any more. It is not called to show
	// the page.
	Recheck func(ctx context.Context, l *core.Ledger) error
}

// Accept records that a human approved Draft on a page of this machine, having
// read the render whose hash is renderedHash. It is how a channel does that:
// what has to hold at that moment is checked here, with the locks held, and not
// by the channel.
func (p *Pending) Accept(ctx context.Context, renderedHash string) error {
	ledger, release, err := p.Ledger.LockForAcceptance(p.Draft)
	if err != nil {
		return err
	}
	defer release()
	if p.Recheck != nil {
		if err := p.Recheck(ctx, ledger); err != nil {
			return err
		}
	}
	if p.Draft.FirstSettings() { // render did not
		if _, _, err := ledger.StageRender(p.Draft); err != nil {
			return err
		}
	}
	_, err = core.AcceptFromLoopback(ledger, p.Draft, renderedHash)
	return err
}

// render is what the page shows of Draft, stored in the ledger first. A stack
// that begins with Draft has no ledger yet, and nothing is written to its
// directory for a page that somebody only looks at: then Accept stores it.
func (p *Pending) render() (renderedHash string, shown []byte, err error) {
	if !p.Draft.FirstSettings() {
		return p.Ledger.StageRender(p.Draft)
	}
	shown, err = core.RenderProposal(p.Draft)
	return core.HashRendered(shown), shown, err
}

// ErrNotPending means no proposal with that hash is waiting in that stack.
var ErrNotPending = errors.New("no pending proposal with that hash")

// Lookup finds a proposal by stack and hash. The caller (`ubx mcp`) owns
// where pending proposals live and which stacks exist; a channel only
// asks. Lookup returns ErrNotPending, wrapped, when there is nothing to
// show, and runs every check a proposal must pass before a human is asked
// to accept it.
type Lookup func(ctx context.Context, stack, proposalHash string) (*Pending, error)

// Accepted is told about each approval after the acceptance is in the
// ledger, so the caller can tidy whatever held the pending proposal.
type Accepted func(stack, proposalHash string)

// Declined is a human's answer that they do not want a proposal (UBI-364).
type Declined struct {
	Reason string // as they wrote it, "" if they gave none
}

// MaxReason is how long a reason can be, in characters.
const MaxReason = 1000

// Decline takes a pending proposal out of what waits and remembers why, so
// that the agent can be told. It writes nothing to the ledger. If there is
// nothing to decline it returns ErrAlreadyApproved or ErrNotPending, wrapped. If
// the proposal was declined already, that answer stands, and Decline returns
// ErrAlreadyDeclined unless d is the same.
//
// It does not check that the proposal could still be approved. A human can say
// no to one that the stack has moved past since they opened the page.
type Decline func(ctx context.Context, stack, proposalHash string, d Declined) error

var (
	ErrAlreadyApproved = errors.New("the proposal was approved already")
	ErrAlreadyDeclined = errors.New("the proposal was declined already")
)
