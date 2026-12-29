package core

import (
	"errors"
	"testing"
)

// beginIn and acceptIn are Begin and Accept of internal/ledgertest, which a test
// in this package can't import.

func beginIn(l *Ledger, stack string) error {
	if head, err := l.Head(); err != nil || head != "" {
		return err
	}
	p, err := l.ProposeSettings(stack, StackSettings{}, "what "+stack+" is")
	if err != nil {
		return err
	}
	_, err = acceptIn(l, p)
	return err
}

// begun is the head of l once beginIn has seen to it.
func begun(t *testing.T, l *Ledger, stack string) string {
	t.Helper()
	if err := beginIn(l, stack); err != nil {
		t.Fatal(err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// acceptIn is Accept for a proposal that a test wrote. If it has no parent, it goes after
// the settings of its stack. It names the approval of its parent, if l has that.
func acceptIn(l *Ledger, p *Proposal) (*Proposal, error) {
	if p.Parent == "" && p.Kind != KindSettings {
		if err := beginIn(l, p.Stack); err != nil {
			return nil, err
		}
		head, err := l.Head()
		if err != nil {
			return nil, err
		}
		p.Parent = head
	}
	if err := follow(l, p); err != nil {
		return nil, err
	}
	return Accept(l, p)
}

// follow makes p name the approval of its parent, if l has that and p names none.
func follow(l *Ledger, p *Proposal) error {
	if p.ParentAcceptance != "" {
		return nil
	}
	if err := l.SetParent(p, p.Parent); err != nil && !errors.Is(err, ErrProposalNotFound) {
		return err
	}
	return nil
}

// next makes p go after the newest entry of l.
func next(t *testing.T, l *Ledger, p *Proposal) {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetParent(p, head); err != nil {
		t.Fatal(err)
	}
}

// verifyIn is VerifyPlan for a proposal that a test wrote (follow).
func verifyIn(l *Ledger, p *Proposal, stack StackProviders) error {
	if err := follow(l, p); err != nil {
		return err
	}
	return l.VerifyPlan(p, stack)
}
