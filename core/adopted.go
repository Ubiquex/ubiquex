package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// ErrAlreadyManaged refuses an adoption of a resource the stack already
// manages at another address.
var ErrAlreadyManaged = errors.New("the stack already manages this resource at another address")

// AdoptedLookup is the lookup an adoption or a drift_adopt records for an
// address: how the resource there is found from then on.
type AdoptedLookup struct {
	Address Address
	Lookup  json.RawMessage // nil if it records none
}

// AdoptedLookups lists what accepting p records about how resources are
// found. Every other kind repeats what the ledger holds, and has none. The
// addresses in p's delta come first. After them comes any other that p has an
// input about: no verb writes one, but the ledger takes a lookup from it all
// the same (lookupTrail.planned).
func (p *Proposal) AdoptedLookups() ([]AdoptedLookup, error) {
	if p.Kind != KindAdoption && p.Kind != KindDriftAdopt {
		return nil, nil
	}
	var addrs []Address
	for _, raw := range p.Delta.Creates {
		addr, err := createdAddress(raw)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, addr)
	}
	for _, m := range p.Delta.Modifies {
		addrs = append(addrs, m.Target)
	}
	for _, in := range p.Resolution.Inputs {
		if addr, ok := ParseAddress(in.Resource); ok && in.AboutResource() && !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}
	out := make([]AdoptedLookup, len(addrs))
	for i, addr := range addrs {
		out[i].Address = addr
		target := addr.String()
		for _, in := range p.Resolution.Inputs {
			// The first that has one, as the ledger does.
			if in.Resource == target && in.AboutResource() && len(in.Lookup) > 0 {
				out[i].Lookup = in.Lookup
				break
			}
		}
	}
	return out, nil
}

// checkAdoptedLookups refuses p if it records, for one address, the lookup
// of another live resource of the same type, or records one lookup for two
// addresses (UBI-348). Lookups are compared as SameLookup does, so one that
// finds the same resource by other attributes is not recognized.
func (l *Ledger) checkAdoptedLookups(p *Proposal) error {
	adopted, err := p.AdoptedLookups()
	if err != nil || len(adopted) == 0 {
		return err
	}
	managed, err := l.Fleet(p.Stack)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	for _, a := range adopted {
		if a.Lookup == nil {
			continue
		}
		for _, m := range managed {
			if m.Address != a.Address && m.Address.Type == a.Address.Type && SameLookup(m.Lookup, a.Lookup) {
				return fmt.Errorf("%s has the lookup of %s, which is live: %w", a.Address, m.Address, ErrAlreadyManaged)
			}
		}
		managed = append(managed, FleetEntry{Address: a.Address, Lookup: a.Lookup})
	}
	return nil
}
