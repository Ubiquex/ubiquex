// Package ledgertest is for tests that need a ledger with something in it.
package ledgertest

import (
	"errors"

	"github.com/ubiquex/ubiquex/core"
)

// Begin gives l the first settings of stack, if there is nothing in it. They name
// no provider.
func Begin(l *core.Ledger, stack string) error {
	if head, err := l.Head(); err != nil || head != "" {
		return err
	}
	p, err := l.ProposeSettings(stack, core.StackSettings{}, "what "+stack+" is")
	if err != nil {
		return err
	}
	_, err = core.Accept(l, p)
	return err
}

// Accept is core.Accept for a proposal that a test wrote. If it has no parent, it
// goes after the settings of its stack, which an empty ledger gets first. If it has
// one, it names the approval of that.
func Accept(l *core.Ledger, p *core.Proposal) (*core.Proposal, error) {
	if p.Kind != core.KindSettings || p.Parent != "" {
		if err := follow(l, p); err != nil {
			return nil, err
		}
	}
	return core.Accept(l, p)
}

// Next makes p go after the newest entry of l, which is the settings of p's stack if
// there was nothing in it.
func Next(l *core.Ledger, p *core.Proposal) error {
	if err := Begin(l, p.Stack); err != nil {
		return err
	}
	head, err := l.Head()
	if err != nil {
		return err
	}
	return l.SetParent(p, head)
}

// AcceptNext is Next, and then core.Accept.
func AcceptNext(l *core.Ledger, p *core.Proposal) (*core.Proposal, error) {
	if err := Next(l, p); err != nil {
		return nil, err
	}
	return core.Accept(l, p)
}

func follow(l *core.Ledger, p *core.Proposal) error {
	if p.Parent == "" {
		return Next(l, p)
	}
	if err := l.SetParent(p, p.Parent); err != nil && !errors.Is(err, core.ErrProposalNotFound) {
		return err
	}
	return nil
}
