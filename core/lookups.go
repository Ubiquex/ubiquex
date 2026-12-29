package core

import (
	"bytes"
	"encoding/json"
	"reflect"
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
func SameLookup(a, b json.RawMessage) bool { return sameJSON(a, b) }

func sameJSON(a, b json.RawMessage) bool {
	x, errX := decodeAsWritten(a)
	y, errY := decodeAsWritten(b)
	return errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

// decodeAsWritten decodes raw without making a float64 of its numbers.
func decodeAsWritten(raw json.RawMessage) (v any, err error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	err = d.Decode(&v)
	return v, err
}

// recordsLookup reports whether accepting a proposal of kind k records the
// lookups of its inputs. An adoption and a drift_adopt say how someone found a
// resource. Every other kind repeats what the ledger has (VerifyPlan), and its
// apply records what the resource has from then on.
func (k ProposalKind) recordsLookup() bool {
	return k == KindAdoption || k == KindDriftAdopt
}

// lookupOver is the lookup last recorded for addr over chain, oldest proposal
// first. Within one proposal a later step wins: its input, its applied modify,
// its applied create.
func (l *Ledger) lookupOver(chain []*Proposal, addr Address) (json.RawMessage, error) {
	var lookup json.RawMessage
	target := addr.String()
	for _, p := range chain {
		if p.Kind.recordsLookup() {
			for _, in := range p.Resolution.Inputs {
				if in.Resource == target && in.AboutResource() && len(in.Lookup) > 0 {
					lookup = in.Lookup
					break
				}
			}
		}
		if !p.Kind.NeedsApply() {
			continue
		}
		for i := range p.Delta.Modifies {
			if p.Delta.Modifies[i].Target != addr {
				continue
			}
			applied, _, err := l.shippedModifyFold(p.ID, addr)
			if err != nil {
				return nil, err
			}
			if len(applied) > 0 {
				lookup = applied
			}
		}
		for _, raw := range p.Delta.Creates {
			if a, ok := createNodeAddress(raw); !ok || a != addr || !isChangeCreateNode(raw) {
				continue
			}
			_, applied, _, _, err := l.shippedCreateFold(p.ID, addr)
			if err != nil {
				return nil, err
			}
			if len(applied) > 0 {
				lookup = applied
			}
		}
	}
	return lookup, nil
}
