package core

import "testing"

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
	_, err = Accept(l, p)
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
	return Accept(l, p)
}
