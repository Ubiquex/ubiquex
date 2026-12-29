// Package ledgertest is for tests that need a ledger with something in it.
package ledgertest

import (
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

// Accept is core.Accept for a ledger that can have nothing in it. Then it gets the
// settings of p's stack first, and p goes after them.
func Accept(l *core.Ledger, p *core.Proposal) (*core.Proposal, error) {
	if p.Parent == "" && p.Kind != core.KindSettings {
		if err := Begin(l, p.Stack); err != nil {
			return nil, err
		}
		head, err := l.Head()
		if err != nil {
			return nil, err
		}
		p.Parent = head
	}
	return core.Accept(l, p)
}
