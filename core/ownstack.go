package core

import (
	"errors"
	"fmt"
)

// ErrOutsideStack refuses a proposal of one stack that creates, modifies
// or destroys an address in another.
var ErrOutsideStack = errors.New("a stack's proposal may only change that stack's own resources")

// CheckOwnStack refuses p if anything in its delta is outside p.Stack.
// Nothing that resolves an intent makes such a proposal, but a plan file
// can be written by hand (UBI-331). Validate calls it, so it holds wherever
// a proposal is accepted.
//
// A create is decoded as the executor decodes it, so what is checked here
// is the address that would be created.
func (p *Proposal) CheckOwnStack() error {
	check := func(verb string, addr Address) error {
		if addr.Stack == p.Stack {
			return nil
		}
		return fmt.Errorf("it %s %s, which is not in stack %q: %w", verb, addr, p.Stack, ErrOutsideStack)
	}
	for _, raw := range p.Delta.Creates {
		addr, err := createdAddress(raw)
		if err != nil {
			return err
		}
		if err := check("creates", addr); err != nil {
			return err
		}
	}
	for _, m := range p.Delta.Modifies {
		if err := check("modifies", m.Target); err != nil {
			return err
		}
	}
	for _, d := range p.Delta.Destroys {
		if err := check("destroys", d.Address); err != nil {
			return err
		}
	}
	adopted, err := p.AdoptedLookups()
	if err != nil {
		return err
	}
	for _, a := range adopted {
		if err := check("records how to find", a.Address); err != nil {
			return err
		}
	}
	return nil
}
