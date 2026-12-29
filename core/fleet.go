package core

import (
	"encoding/json"
	"fmt"
	"sort"
)

// FleetEntry is one resource's ledger-recorded state, as the state tool
// reports it (ubiquex-knowledge/records/retired/architecture.md — Fleet status). Kind/ProposalID/
// AcceptedAt describe the last proposal that took effect on Address, not
// Ledger.Head() (the single global chain head, an unrelated concept) — see
// Ledger.Fleet's own doc comment.
type FleetEntry struct {
	Address    Address
	Kind       ProposalKind
	ProposalID string
	AcceptedAt string          // "" if the latest touching proposal was somehow never accepted (shouldn't happen via Accept/AcceptFromMerge, kept defensive)
	Lookup     json.RawMessage // the most recently recorded lookup key for Address, the same one LastLookup returns; nil if none was ever recorded

	// Provider is the one that the last change to Address names, or else the
	// one that created it: a drift_adopt and a drift_revert name none. It is nil
	// for a resource that was only ever adopted or drift-recorded.
	Provider *ProviderRef
}

// Fleet returns one FleetEntry per resource the ledger holds, sorted by
// canonical address string: one an applied change created, or an adoption
// recorded, that no applied destroy has removed since (UBI-336). It is the
// set of addresses FoldState finds, and everything that lists resources
// lists it.
//
// A resolution.inputs entry does not make an address a resource. A change
// records one for each data source it read, whether or not it was ever
// applied, and those addresses are not listed.
//
// Each entry names the last proposal that took effect on its resource
// (UBI-349): an applied create, modify or drift_revert, an adoption, or
// adopted drift. One that was approved and never applied, or whose apply
// failed or was refused, changed nothing and is not named.
func (l *Ledger) Fleet() ([]FleetEntry, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("fleet: %w", err)
	}
	resources, err := l.resourcesOverChain(chain)
	if err != nil {
		return nil, fmt.Errorf("fleet: %w", err)
	}
	entries := make([]FleetEntry, 0, len(resources))
	for _, r := range resources {
		if !r.live {
			continue
		}
		entries = append(entries, FleetEntry{
			Address:    r.addr,
			Kind:       r.latest.Kind,
			ProposalID: r.latest.ID,
			AcceptedAt: r.acceptedAt(),
			Lookup:     r.lookup,
			Provider:   r.provider(),
		})
	}
	return entries, nil
}

// ledgerResource is what one walk over the chain knows about a resource
// the ledger holds or has held.
type ledgerResource struct {
	addr        Address
	live        bool
	latest      *Proposal       // the last one that took effect on it
	named       *Proposal       // the last change to it while it was live, applied or not. A drift record names none for what it changes
	createdWith *ProviderRef    // the provider of its last applied create
	destroyedBy string          // the applied destroy that removed it, "" while it is live
	lookup      json.RawMessage // the last one recorded for it
}

func (r *ledgerResource) acceptedAt() string {
	if r.latest.Acceptance == nil {
		return ""
	}
	return r.latest.Acceptance.AcceptedAt
}

func (r *ledgerResource) provider() *ProviderRef {
	if p := nodeProviderForAddress(r.named, r.addr); p != nil {
		return p
	}
	return r.createdWith
}

// resourcesOverChain is the one walk Fleet, Addresses and AddressesAt
// share: every resource the chain holds or has destroyed, sorted by
// address. What makes one live is foldStateOverChain's rule, applied in
// its order (creates, then destroys), so an address is live here exactly
// when that fold finds it: TestFleet_IsWhatFoldStateFinds.
//
// Each lookup follows LastLookup's rule (lookupOver).
func (l *Ledger) resourcesOverChain(chain []*Proposal) ([]*ledgerResource, error) {
	// known also holds addresses that only an input or a destroy names.
	known := map[Address]*ledgerResource{}
	at := func(addr Address) *ledgerResource {
		r := known[addr]
		if r == nil {
			r = &ledgerResource{addr: addr}
			known[addr] = r
		}
		return r
	}
	for _, p := range chain {
		recorded := map[Address]bool{}
		for _, in := range p.Resolution.Inputs {
			addr, ok := ParseAddress(in.Resource)
			if !ok || !in.AboutResource() {
				continue
			}
			r := at(addr)
			if p.Kind.recordsLookup() && len(in.Lookup) > 0 && !recorded[addr] {
				r.lookup, recorded[addr] = in.Lookup, true
			}
			if r.live {
				if p.Kind == KindChange {
					r.named = p
				}
				if p.Kind == KindDriftAdopt {
					// The cloud already holds it: accepting it is all of it.
					r.latest = p
				}
			}
		}
		if p.Kind.NeedsApply() {
			for i := range p.Delta.Modifies {
				r := at(p.Delta.Modifies[i].Target)
				lookup, shipped, err := l.shippedModifyFold(p.ID, r.addr)
				if err != nil {
					return nil, err
				}
				if !shipped {
					continue
				}
				if len(lookup) > 0 {
					r.lookup = lookup
				}
				if r.live {
					r.latest = p
				}
			}
		}
		for _, raw := range p.Delta.Creates {
			addr, ok := createNodeAddress(raw)
			if !ok {
				continue
			}
			if isAdoptedNode(raw) {
				r := at(addr)
				r.live, r.latest, r.named, r.destroyedBy = true, p, p, ""
				continue
			}
			if !isChangeCreateNode(raw) {
				continue
			}
			_, lookup, _, shipped, err := l.shippedCreateFold(p.ID, addr)
			if err != nil {
				return nil, err
			}
			if !shipped {
				continue
			}
			r := at(addr)
			r.live, r.latest, r.named, r.destroyedBy, r.createdWith = true, p, p, "", createNodeProvider(raw)
			if len(lookup) > 0 {
				r.lookup = lookup
			}
		}
		for i := range p.Delta.Destroys {
			addr := p.Delta.Destroys[i].Address
			_, shipped, err := l.shippedDestroyFold(p.ID, addr)
			if err != nil {
				return nil, err
			}
			if shipped {
				r := at(addr)
				r.live, r.latest, r.named, r.destroyedBy = false, p, p, p.ID
			}
		}
	}

	var out []*ledgerResource
	for addr, r := range known {
		if !r.live && r.destroyedBy == "" {
			continue // never a resource here
		}
		// An address no one can write down, such as one whose type holds
		// a dot, cannot be asked for either.
		if parsed, ok := ParseAddress(addr.String()); !ok || parsed != addr {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].addr.String() < out[j].addr.String() })
	return out, nil
}

// nodeProviderForAddress finds addr's own recorded provider within p's
// Delta.Modifies/Delta.Destroys specifically (never Delta.Creates -- the
// caller's own create-ships branch already handles that case, since a
// create's provider is only real once the create has actually shipped,
// the identical gating Lookup's own latestShippedLookup already applies).
// nil if p doesn't carry an explicit provider for addr at all -- p.Kind
// != KindChange, or a KindChange proposal whose only touch of addr was a
// resolution.inputs entry from an adopt/drift path with no Modification/
// DestroyEntry of its own (shouldn't happen in practice, since those
// entries are always KindAdoption/KindDriftAdopt/KindDriftRevert, but
// checked directly rather than assumed).
func nodeProviderForAddress(p *Proposal, addr Address) *ProviderRef {
	if p.Kind != KindChange {
		return nil
	}
	for i := range p.Delta.Modifies {
		if p.Delta.Modifies[i].Target == addr {
			return p.Delta.Modifies[i].Provider
		}
	}
	for i := range p.Delta.Destroys {
		if p.Delta.Destroys[i].Address == addr {
			return p.Delta.Destroys[i].Provider
		}
	}
	return nil
}

// LastLookup returns the lookup last recorded for addr: how the resource there is
// found. An adoption or a drift_adopt records the one it was read with, and an
// applied create or modify the one the resource has from then on. A modify can
// change an attribute that the provider needs to find the resource, so the one
// from before it won't do (UBI-238).
//
// found is false if none was recorded. A provider can return nothing for a create
// that would identify the resource (DeriveLookupFromResult).
//
// A data source's lookup is never returned for a resource with the same address
// (UBI-339).
func (l *Ledger) LastLookup(addr Address) (lookup json.RawMessage, found bool, err error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, false, fmt.Errorf("last lookup: %w", err)
	}
	if lookup, err = l.lookupOver(chain, addr); err != nil {
		return nil, false, fmt.Errorf("last lookup: %w", err)
	}
	return lookup, len(lookup) > 0, nil
}
