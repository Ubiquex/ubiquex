package core

import (
	"encoding/json"
	"fmt"
	"sort"
)

// FleetEntry is one resource's ledger-recorded state, as `ubx status`
// reports it (ubiquex-knowledge/records/retired/architecture.md — Fleet status). Kind/ProposalID/
// AcceptedAt describe the *latest* proposal that touched Address, not
// Ledger.Head() (the single global chain head, an unrelated concept) — see
// Ledger.Fleet's own doc comment for why "latest per address" and "global
// head" are different things.
type FleetEntry struct {
	Address    Address
	Kind       ProposalKind
	ProposalID string
	AcceptedAt string          // "" if the latest touching proposal was somehow never accepted (shouldn't happen via Accept/AcceptFromMerge, kept defensive)
	Lookup     json.RawMessage // the most recently recorded lookup key for Address, the same one LastLookup returns; nil if none was ever recorded

	// Provider is ubiquex-knowledge/docs/engine/schema.md's own "Amendment: the provider field
	// returns" (UBI-43), read back the same "most recent wins, falling
	// back to the shipped create's own recorded value" way Lookup already
	// is: a KindChange proposal's own Delta.Modifies/Delta.Destroys entry
	// for Address, if the winning proposal's own latest touch names one
	// directly, else whichever provider originally created Address (a
	// later drift_adopt/drift_revert never carries one at all --
	// core/scan.go's own Modification entries never populate it -- so
	// falling through here is the common case for any address that's ever
	// drifted after its own creation, not an edge case). Nil for a
	// resource this ledger only ever adopted or drift-recorded, or one
	// created before this amendment -- see ubiquex-knowledge/docs/engine/executor.md's own
	// "Scan/status/fleet" section for how a caller is expected to handle
	// that: attribute it to whichever single provider the invocation's
	// own --source/--provider named, or, for a genuinely multi-provider
	// stack, infer it fresh by type against the declared set (the same
	// mechanism core/resolver already uses for a brand-new resource).
	Provider *ProviderRef
}

// Fleet returns one FleetEntry per resource the ledger holds, sorted by
// canonical address string: one an applied change created, or an adoption
// recorded, that no applied destroy has removed since (UBI-336). It is the
// set of addresses FoldState finds, and everything that lists resources
// lists it. If stack is non-empty, only addresses in that stack are
// returned; otherwise those of every stack the ledger holds are (one
// git-local ledger can hold several stacks' proposals).
//
// A resolution.inputs entry does not make an address a resource. A change
// records one for each data source it read, whether or not it was ever
// applied, and those addresses are not listed.
//
// The walk is a single pass over Chain(), so each entry reflects the most
// recent proposal that touched its resource, not the first.
func (l *Ledger) Fleet(stack string) ([]FleetEntry, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("fleet: %w", err)
	}
	resources, err := l.resourcesOverChain(chain, stack, true)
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
	latest      *Proposal    // the last one to touch it while it was live
	createdWith *ProviderRef // the provider of its last applied create
	destroyedBy string       // the applied destroy that removed it, "" while it is live
	lookup      json.RawMessage
}

func (r *ledgerResource) acceptedAt() string {
	if r.latest.Acceptance == nil {
		return ""
	}
	return r.latest.Acceptance.AcceptedAt
}

func (r *ledgerResource) provider() *ProviderRef {
	if p := nodeProviderForAddress(r.latest, r.addr); p != nil {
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
// withLookups also fills in lookup, by LastLookup's rule (UBI-335): within
// one proposal, the key its apply recorded for a shipped create or modify,
// or else the first one its inputs carry, which is the key from before it
// was applied. That reads the apply records of modifies as well, so a
// caller that does not need it leaves it out.
func (l *Ledger) resourcesOverChain(chain []*Proposal, stack string, withLookups bool) ([]*ledgerResource, error) {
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
		planned := map[Address]bool{}
		for _, in := range p.Resolution.Inputs {
			addr, ok := ParseAddress(in.Resource)
			if !ok {
				continue
			}
			r := at(addr)
			if len(in.Lookup) > 0 && !planned[addr] {
				r.lookup = in.Lookup
				planned[addr] = true
			}
			if r.live {
				r.latest = p
			}
		}
		if withLookups && p.Kind == KindChange {
			for i := range p.Delta.Modifies {
				target := p.Delta.Modifies[i].Target
				lookup, shipped, err := l.shippedModifyFold(p.ID, target)
				if err != nil {
					return nil, err
				}
				if shipped && len(lookup) > 0 {
					at(target).lookup = lookup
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
				r.live, r.latest, r.destroyedBy = true, p, ""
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
			r.live, r.latest, r.destroyedBy, r.createdWith = true, p, "", createNodeProvider(raw)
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
				r.live, r.latest, r.destroyedBy = false, p, p.ID
			}
		}
	}

	var out []*ledgerResource
	for addr, r := range known {
		if !r.live && r.destroyedBy == "" {
			continue // never a resource here
		}
		if stack != "" && addr.Stack != stack {
			continue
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

// LastLookup returns the most recently recorded lookup key for addr — a
// shipped create's or shipped modify's own fresh, post-apply lookup takes
// precedence over a proposal's own resolution.inputs entry (frozen at
// resolve time, before that same proposal ever shipped), which is only
// ever a fallback for a not-yet-shipped proposal or a legacy apply record
// that predates lookup capture entirely. Added for core/resolver (UBI-30,
// ubiquex-knowledge/docs/engine/schema.md's "Amendment: destroys"): a delta.destroys entry's own
// resolution.inputs["destroy_target"] requires a Lookup, and a destroy
// target is, by construction, already-ledgered (ubiquex-knowledge/docs/engine/resolver.md's own
// resolve-time presence validation) — its lookup key was already recorded
// when it was first observed/adopted/shipped, so this never derives a new
// one at need-time (Slice 3's own lesson, reused again). found is false if
// addr was never given a lookup key at all (an ancient apply record
// predating UBI-29, with no derivable "id" either) — distinct from "addr
// was never recorded," which is a FoldState/resolver concern, not this
// function's.
//
// UBI-238: the modify half of this precedence is new. Before this, a
// modify's own resolution.inputs entry was checked and returned FIRST,
// unconditionally, for every proposal -- never reaching shippedModifyFold
// at all, so a modify's own fresh post-apply lookup (core/executor's
// shipModifyNode, since UBI-238) could never actually surface here. A
// resource type whose provider-required lookup key includes an attribute
// a modify can change (see ubiquex-knowledge/records/retired/architecture.md's own "Lookup keys must
// be derivable from immutable attributes" invariant) would accumulate a
// lookup frozen at create time forever, and every later freshness check
// would compare against it -- confirmed live, fake_widget's own
// degenerate constant "id" forcing its mutable "name" into that role.
func (l *Ledger) LastLookup(addr Address) (lookup json.RawMessage, found bool, err error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, false, fmt.Errorf("last lookup: %w", err)
	}
	target := addr.String()
	for i := len(chain) - 1; i >= 0; i-- {
		p := chain[i]
		if p.Kind == KindChange {
			for _, raw := range p.Delta.Creates {
				a, ok := createNodeAddress(raw)
				if !ok || a != addr || !isChangeCreateNode(raw) {
					continue
				}
				_, shippedLookup, _, shipped, ferr := l.shippedCreateFold(p.ID, addr)
				if ferr != nil {
					return nil, false, fmt.Errorf("last lookup: %w", ferr)
				}
				if shipped && len(shippedLookup) > 0 {
					return shippedLookup, true, nil
				}
			}
			for _, mod := range p.Delta.Modifies {
				if mod.Target != addr {
					continue
				}
				shippedLookup, shipped, ferr := l.shippedModifyFold(p.ID, addr)
				if ferr != nil {
					return nil, false, fmt.Errorf("last lookup: %w", ferr)
				}
				if shipped && len(shippedLookup) > 0 {
					return shippedLookup, true, nil
				}
			}
		}
		for _, in := range p.Resolution.Inputs {
			if in.Resource == target && len(in.Lookup) > 0 {
				return in.Lookup, true, nil
			}
		}
	}
	return nil, false, nil
}
