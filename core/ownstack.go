package core

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrOutsideStack refuses a proposal of one stack that creates, modifies
// or destroys an address in another.
var ErrOutsideStack = errors.New("a stack's proposal may only change that stack's own resources")

// CheckOwnStack refuses p if anything in its delta is outside p.Stack.
// Nothing that resolves an intent makes such a proposal, but a plan file
// can be written by hand (UBI-331).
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
		var create struct {
			Stack string `json:"stack"`
			Type  string `json:"type"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal(raw, &create); err != nil {
			return fmt.Errorf("decode create: %w", err)
		}
		if err := check("creates", Address(create)); err != nil {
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
	return nil
}
