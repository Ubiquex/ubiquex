package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
)

// LedgerScope says whether a neighbour ledger may be read: ref is the
// ledger address a $cross resolves to, or a cross_stack_pin records,
// exactly as core.OpenRef would be given it. It returns nil to allow the
// read and an error, written for whoever has to act on it, to refuse it.
//
// `ubx mcp` passes one built from its served set, because there the
// intent comes from an agent and the served set is the only scope
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md).
// The CLI passes none: a person running `ubx plan` names neighbour
// ledgers on their own machine, as before.
type LedgerScope func(ref string) error

// ErrCrossOutsideScope wraps a LedgerScope refusal of a $cross target or a
// recorded cross-stack pin.
var ErrCrossOutsideScope = errors.New("cross-stack reference is outside this server's scope")

// WithLedgerScope refuses any $cross whose target ledger scope refuses.
// Every $cross in the intent is checked before anything is resolved and
// before any ledger but the stack's own is opened, and again in
// resolveCross immediately before its neighbour ledger is opened.
func WithLedgerScope(scope LedgerScope) ResolveOption {
	return func(o *resolveOptions) { o.scope = scope }
}

// inScope applies scope to c's ledger address.
func (c *crossTarget) inScope(scope LedgerScope) error {
	if scope == nil {
		return nil
	}
	if err := scope(c.ref); err != nil {
		target := c.ref
		if c.stack != "" {
			target = fmt.Sprintf("stack %q (%s)", c.stack, c.ref)
		}
		return fmt.Errorf("%w: $cross to %s reads %s: %v", ErrCrossOutsideScope, c.to, target, err)
	}
	return nil
}

// checkCrossScope is WithLedgerScope's pre-pass. It finds every $cross
// in intent's resource configs and data-source lookups the way
// resolveValue does, including one inside a string that holds a JSON
// document (resolveStringValue's JSON-embedded markers), and applies
// scope to each one's target. A malformed $cross is reported with the
// same error resolveCross would give it.
func checkCrossScope(l *core.Ledger, intent *IntentFile, scope LedgerScope) error {
	if scope == nil {
		return nil
	}
	check := func(label string, raw json.RawMessage) error {
		if len(raw) == 0 {
			return nil
		}
		var v interface{}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil // resolveOnce reports an undecodable config itself
		}
		return walkCross(v, func(inner map[string]interface{}) error {
			c, err := parseCross(inner, l)
			if err != nil {
				return fmt.Errorf("resolve %s: %w", label, err)
			}
			if err := c.inScope(scope); err != nil {
				return fmt.Errorf("resolve %s: %w", label, err)
			}
			return nil
		})
	}
	for _, ri := range intent.Resources {
		label := core.Address{Stack: intent.Stack, Type: ri.Type, Name: ri.Name}.String()
		if err := check(label, ri.Config); err != nil {
			return err
		}
	}
	for _, di := range intent.DataSources {
		if err := check(di.Type+"."+di.Name, di.Lookup); err != nil {
			return err
		}
	}
	return nil
}

// walkCross calls fn on the inner object of every $cross marker in v.
func walkCross(v interface{}, fn func(map[string]interface{}) error) error {
	switch t := v.(type) {
	case map[string]interface{}:
		if inner, ok := asMarker(t, markerCross); ok {
			return fn(inner)
		}
		for _, vv := range t {
			if err := walkCross(vv, fn); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, vv := range t {
			if err := walkCross(vv, fn); err != nil {
				return err
			}
		}
	case string:
		var decoded interface{}
		if err := json.Unmarshal([]byte(t), &decoded); err == nil && containsMarker(decoded) {
			return walkCross(decoded, fn)
		}
	}
	return nil
}

// VerifyPinsWithin is VerifyPins for a proposal whose pins must lie
// inside scope: a cross_stack_pin naming a ledger scope refuses is
// reported, and that ledger is never opened. The approval page and the
// served why tool use it; a plan file is something anyone with write
// access to .ubx/plans/ can have edited, so its pins are agent input as
// much as the intent that produced them.
func VerifyPinsWithin(p *core.Proposal, scope LedgerScope) error {
	if scope != nil {
		for _, in := range p.Resolution.Inputs {
			if in.Kind != "cross_stack_pin" {
				continue
			}
			if err := scope(in.LedgerDir); err != nil {
				return fmt.Errorf("%w: the pin for %s reads %s: %v", ErrCrossOutsideScope, in.Resource, in.LedgerDir, err)
			}
		}
	}
	return verifyPins(context.Background(), p)
}
