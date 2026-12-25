package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// inputKindDataSource is the ResolutionInput.Kind of a data source read.
const inputKindDataSource = "data_source"

// AboutResource reports whether in says something about the resource at the
// address it names. Several kinds name an address, and a data source may
// share one with a resource, so an address match alone is not enough
// (UBI-339).
//
// It lists the kinds that count, so a new kind is ignored until someone
// adds it here:
//
//   - live_state: the resource was read, or a modify was planned against
//     what the ledger recorded for it.
//   - destroy_target: the resource as it is to be destroyed.
//
// These do not count:
//
//   - data_source: what a data source at that address returned.
//   - cross_stack_pin: what a $cross read from a ledger, usually another
//     one. It repeats what that ledger recorded and observes nothing. Only
//     ProposalsForAddress, which lists who touched a resource, has a use
//     for it.
//   - cross_stack_orphan_check: which ledgers were searched for references.
func (in ResolutionInput) AboutResource() bool {
	switch in.Kind {
	case "live_state", "destroy_target":
		return true
	}
	return false
}

// ResourceInput returns p's first resolution input about the resource at
// addr.
func (p *Proposal) ResourceInput(addr Address) (in ResolutionInput, found bool) {
	target := addr.String()
	for _, in := range p.Resolution.Inputs {
		if in.Resource == target && in.AboutResource() {
			return in, true
		}
	}
	return ResolutionInput{}, false
}

// pinsResource reports whether p read the resource at addr through a
// $cross.
func (p *Proposal) pinsResource(addr Address) bool {
	target := addr.String()
	for _, in := range p.Resolution.Inputs {
		if in.Kind == "cross_stack_pin" && in.Resource == target {
			return true
		}
	}
	return false
}

// SameLookup reports whether two recorded lookups are the same JSON,
// whatever order their attributes are in. Numbers are compared as written.
func SameLookup(a, b json.RawMessage) bool {
	decode := func(raw json.RawMessage) (v any, err error) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return v, d.Decode(&v)
	}
	x, errX := decode(a)
	y, errY := decode(b)
	return errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

// lookupTrail follows one address along the chain, oldest proposal first:
// the lookup last recorded for the resource there, and every lookup a data
// source at the same address was read with.
type lookupTrail struct {
	lookup json.RawMessage
	reads  []json.RawMessage
}

// misdirected reports whether a planned lookup is a data source's and not
// the resource's. Before UBI-339 LastLookup returned a data source's
// lookup for a resource with the same address, and a plan copied it.
//
// A plan that is right cannot be mistaken for one. It copies the lookup
// the ledger had for the resource, so the two differ only if the ledger
// has recorded another since, and then the plan is out of date.
func (t *lookupTrail) misdirected(planned json.RawMessage) bool {
	if SameLookup(planned, t.lookup) {
		return false
	}
	for _, read := range t.reads {
		if SameLookup(planned, read) {
			return true
		}
	}
	return false
}

func (t *lookupTrail) read(in ResolutionInput) {
	if in.Kind == inputKindDataSource && len(in.Lookup) > 0 {
		t.reads = append(t.reads, in.Lookup)
	}
}

// planned takes the lookup in, p's input about the resource, carries. One
// that p copied from a data source is left out, so a ledger that holds
// such a proposal still gives the resource's own. An adoption copies
// nothing: its lookup is how someone identified the resource, and that may
// well be the object a data source read before.
func (t *lookupTrail) planned(p *Proposal, in ResolutionInput) {
	if len(in.Lookup) > 0 && (p.Kind == KindAdoption || !t.misdirected(in.Lookup)) {
		t.lookup = in.Lookup
	}
}

// applied takes the lookup an apply recorded, if it recorded one.
func (t *lookupTrail) applied(lookup json.RawMessage) {
	if len(lookup) > 0 {
		t.lookup = lookup
	}
}

// lookupTrailOver follows addr over chain. Within one proposal a later
// step wins: its input, its applied modify, its applied create.
func (l *Ledger) lookupTrailOver(chain []*Proposal, addr Address) (lookupTrail, error) {
	var t lookupTrail
	target := addr.String()
	for _, p := range chain {
		for _, in := range p.Resolution.Inputs {
			if in.Resource == target {
				t.read(in)
			}
		}
		for _, in := range p.Resolution.Inputs {
			if in.Resource == target && in.AboutResource() && len(in.Lookup) > 0 {
				t.planned(p, in)
				break
			}
		}
		if p.Kind != KindChange {
			continue
		}
		for i := range p.Delta.Modifies {
			if p.Delta.Modifies[i].Target != addr {
				continue
			}
			lookup, shipped, err := l.shippedModifyFold(p.ID, addr)
			if err != nil {
				return t, err
			}
			if shipped {
				t.applied(lookup)
			}
		}
		for _, raw := range p.Delta.Creates {
			if a, ok := createNodeAddress(raw); !ok || a != addr || !isChangeCreateNode(raw) {
				continue
			}
			_, lookup, _, shipped, err := l.shippedCreateFold(p.ID, addr)
			if err != nil {
				return t, err
			}
			if shipped {
				t.applied(lookup)
			}
		}
	}
	return t, nil
}

// ErrMisdirectedLookup means a proposal would find a resource it changes
// or destroys with the lookup of a data source at the same address.
var ErrMisdirectedLookup = errors.New("planned with a data source's lookup")

// VerifyLookups refuses a change or a drift_revert that would find one of
// its targets with a data source's lookup, and so act on whatever the data
// source reads instead of the resource (ErrMisdirectedLookup). Only a
// proposal made before UBI-339 can carry one. A target p has already
// applied is passed over: nothing more will be done to it.
//
// p is judged by the ledger up to its parent, which is what it was planned
// on, so this works for a draft and for an accepted proposal alike.
func (l *Ledger) VerifyLookups(p *Proposal) error {
	if p.Kind != KindChange && p.Kind != KindDriftRevert {
		return nil
	}
	if len(p.Delta.Modifies)+len(p.Delta.Destroys) == 0 {
		return nil
	}
	chain, err := l.Chain()
	if err != nil {
		return fmt.Errorf("verify lookups: %w", err)
	}
	if p.Parent == "" {
		chain = nil
	}
	for i := range chain {
		if chain[i].ID == p.Parent {
			chain = chain[:i+1]
			break
		}
	}

	var wrong []string
	check := func(addr Address, applied func(string, Address) (bool, error)) error {
		in, ok := p.ResourceInput(addr)
		if !ok {
			return nil
		}
		trail, err := l.lookupTrailOver(chain, addr)
		if err != nil {
			return fmt.Errorf("verify lookups: %w", err)
		}
		for _, own := range p.Resolution.Inputs {
			if own.Resource == addr.String() {
				trail.read(own)
			}
		}
		if !trail.misdirected(in.Lookup) {
			return nil
		}
		if p.ID != "" {
			done, err := applied(p.ID, addr)
			if err != nil {
				return fmt.Errorf("verify lookups: %w", err)
			}
			if done {
				return nil
			}
		}
		wrong = append(wrong, addr.String())
		return nil
	}
	for i := range p.Delta.Modifies {
		if err := check(p.Delta.Modifies[i].Target, func(id string, addr Address) (bool, error) {
			_, done, err := l.shippedModifyFold(id, addr)
			return done, err
		}); err != nil {
			return err
		}
	}
	for i := range p.Delta.Destroys {
		if err := check(p.Delta.Destroys[i].Address, func(id string, addr Address) (bool, error) {
			_, done, err := l.shippedDestroyFold(id, addr)
			return done, err
		}); err != nil {
			return err
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	again := "Plan the change again"
	if p.Kind == KindDriftRevert {
		again = "Run ubx scan on the resource again, without --lookup"
	}
	return fmt.Errorf("%w: %s. A data source has the same address, and this proposal would act on what the data source reads instead of the resource. %s: a new proposal uses the resource's own lookup",
		ErrMisdirectedLookup, strings.Join(wrong, ", "), again)
}
