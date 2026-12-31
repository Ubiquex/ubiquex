package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// LedgerScope says whether a neighbour stack's resource may be read from
// a ledger, and opens that ledger if so. stack is the stack of the address
// a $cross names in "to", or a cross_stack_pin records. ref is the ledger
// that $cross resolves to, or the pin records, exactly as core.OpenRef
// would be given it. Both are needed: which stack's ledger is at ref is not
// known before it is opened (UBI-333).
//
// `ubx mcp` passes one built from its served set, because there the
// intent comes from an agent and the served set is the only scope
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md).
// The CLI passes one that allows everything: a person running `ubx plan`
// names neighbour ledgers on their own machine. A caller that passes none
// is refused (ErrNoLedgerScope), so that one which forgets cannot open
// what it should not (UBI-331).
//
// The scope opens what it allows as well as deciding it, so that a
// neighbour ledger is opened under the same rules as the server's own. The
// only ledgers this package opens without asking it are known_dependents
// ones (crossStackOrphanCheck), which ADR 0010 states as its exception.
type LedgerScope interface {
	// Allow returns nil to allow the read, and an error written for
	// whoever has to act on it to refuse. It opens nothing.
	Allow(stack, ref string) error
	// OpenNeighbour opens ref, a ledger Allow has allowed stack to be read
	// from, as core.OpenRef does.
	OpenNeighbour(ctx context.Context, stack, ref string) (*core.Ledger, func() error, error)
}

// openedOnce is scope for one Resolve, which opens each ledger once, however many
// references there are to it, and reads it once (core.Ledger.Operation). What it
// returned is open until close, and is not to be closed by who asked for it.
type openedOnce struct {
	LedgerScope
	opened map[[2]string]*core.Ledger
	closes []func() error
}

func openOnce(scope LedgerScope) *openedOnce {
	return &openedOnce{LedgerScope: scope, opened: map[[2]string]*core.Ledger{}}
}

func (o *openedOnce) OpenNeighbour(ctx context.Context, stack, ref string) (*core.Ledger, func() error, error) {
	key := [2]string{stack, ref}
	if o.opened[key] == nil {
		ledger, closeLedger, err := o.LedgerScope.OpenNeighbour(ctx, stack, ref)
		if err != nil {
			return nil, nil, err
		}
		o.opened[key], o.closes = ledger.Operation(), append(o.closes, closeLedger)
	}
	return o.opened[key], func() error { return nil }, nil
}

func (o *openedOnce) close() {
	for _, c := range o.closes {
		c()
	}
}

// ErrCrossOutsideScope wraps a LedgerScope refusal of a $cross target or a
// recorded cross-stack pin.
var ErrCrossOutsideScope = errors.New("cross-stack reference is outside this server's scope")

// ErrNoLedgerScope refuses a $cross target or a recorded cross-stack pin
// because the caller gave no LedgerScope. It is a mistake in ubx, not in
// the intent or the plan.
var ErrNoLedgerScope = errors.New("the caller gave no ledger scope, so no other stack's ledger can be read")

// allowRead asks scope whether stack's resource may be read from the
// ledger at ref. what says what would read it, for the refusal.
func allowRead(scope LedgerScope, stack, ref, what string) error {
	if scope == nil {
		return fmt.Errorf("%w: %s", ErrNoLedgerScope, what)
	}
	if err := scope.Allow(stack, ref); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrCrossOutsideScope, what, err)
	}
	return nil
}

// WithLedgerScope sets what a $cross may read. Without it, Resolve refuses
// an intent that has one. It refuses any $cross whose target scope refuses.
// Every $cross in the intent is checked before anything is resolved and
// before any ledger but the stack's own is opened, and again in
// resolveCross immediately before its neighbour ledger is opened.
func WithLedgerScope(scope LedgerScope) ResolveOption {
	return func(o *resolveOptions) { o.scope = scope }
}

// inScope applies scope to the stack c reads and the ledger it reads it
// from. The stack is the one in "to": the "stack" form's own name only
// says which ledger to open.
func (c *crossTarget) inScope(scope LedgerScope) error {
	target := c.name
	if c.stack != "" {
		target = fmt.Sprintf("stack %q (%s)", c.stack, c.name)
	}
	return allowRead(scope, c.addr.Stack, c.name, fmt.Sprintf("$cross to %s reads %s", c.to, target))
}

// checkCrossScope is WithLedgerScope's pre-pass. It finds every $cross
// in intent's resource configs and data-source lookups the way
// resolveValue does, including one inside a string that holds a JSON
// document (resolveStringValue's JSON-embedded markers), and applies
// scope to each one's target. A malformed $cross is reported with the
// same error resolveCross would give it.
func checkCrossScope(l *core.Ledger, intent *IntentFile, scope LedgerScope) error {
	check := func(label string, raw json.RawMessage) error {
		if len(raw) == 0 {
			return nil
		}
		var v interface{}
		if err := decimal.Unmarshal(raw, &v); err != nil {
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
		if decoded, err := core.DecodeEmbedded(t); err == nil && containsMarker(decoded) {
			return walkCross(decoded, fn)
		}
	}
	return nil
}

// allowPin applies scope to a recorded cross_stack_pin, and returns the
// stack it reads. A pin whose resource is not an address is refused, since
// nothing says whose it is.
func allowPin(scope LedgerScope, in core.ResolutionInput) (stack string, err error) {
	addr, ok := core.ParseAddress(in.Resource)
	if !ok {
		return "", fmt.Errorf("%w: the pin on %s names %q, which is not a resource address", ErrCrossOutsideScope, core.LedgerName(in.LedgerDir), in.Resource)
	}
	return addr.Stack, allowRead(scope, addr.Stack, in.LedgerDir, fmt.Sprintf("the pin for %s reads %s", in.Resource, core.LedgerName(in.LedgerDir)))
}

// VerifyPinsWithin re-derives every cross-stack pin recorded in p (every
// resolution.inputs entry with kind "cross_stack_pin") and confirms its
// neighbor ledger's CURRENT head still matches the PinnedHead recorded at
// resolve time -- ubiquex-knowledge/docs/engine/resolver.md's own "neighbor-advance staleness"
// mechanism, made checkable (ubiquex-knowledge/records/resolver-adversarial.md row 5), the same
// "resolved-time truth vs. accept-time reality" shape core.VerifyFreshness
// already enforces for live cloud state, one level up. Returns
// ErrCrossStackPinStale (wrapping which pin and its two head values) on
// the first mismatch found. Wired into `ubx accept`, `ubx ship`, the
// approval page and the served why tool.
//
// Every pin must lie inside scope: one on a stack or ledger scope refuses
// is reported, and no ledger is opened, not even an allowed one's. A plan
// file is something anyone with write access to .ubx/plans/ can have
// edited, so its pins are agent input as much as the intent that produced
// them.
func VerifyPinsWithin(p *core.Proposal, scope LedgerScope) error {
	for _, in := range p.Resolution.Inputs {
		if in.Kind != "cross_stack_pin" {
			continue
		}
		if _, err := allowPin(scope, in); err != nil {
			return err
		}
	}
	return verifyPins(context.Background(), p, scope)
}
