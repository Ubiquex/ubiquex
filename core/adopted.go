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
// the same (lookupOver).
func (p *Proposal) AdoptedLookups() ([]AdoptedLookup, error) {
	if !p.Kind.recordsLookup() {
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

// ManagedLookups says which live resource of a stack a lookup finds. Lookups are
// compared as SameLookup does.
type ManagedLookups map[string][]Address

// ManagedLookups is that of the resources that l has now.
func (l *Ledger) ManagedLookups() (ManagedLookups, error) {
	fleet, err := l.Fleet()
	if err != nil {
		return nil, err
	}
	managed := ManagedLookups{}
	for _, m := range fleet {
		managed.Add(AdoptedLookup{Address: m.Address, Lookup: m.Lookup})
	}
	return managed, nil
}

// key is the same for two of one type exactly if SameLookup says so.
func (a AdoptedLookup) key() (string, bool) {
	v, err := decodeAsWritten(a.Lookup)
	if err != nil {
		return "", false
	}
	b, err := json.Marshal(v)
	return a.Address.Type + " " + string(b), err == nil
}

// Add adds a.
func (m ManagedLookups) Add(a AdoptedLookup) {
	if key, ok := a.key(); ok {
		m[key] = append(m[key], a.Address)
	}
}

// Other is another address of the same type than a's that a's lookup finds, if
// there is one.
func (m ManagedLookups) Other(a AdoptedLookup) (Address, bool) {
	if key, ok := a.key(); ok {
		for _, addr := range m[key] {
			if addr != a.Address {
				return addr, true
			}
		}
	}
	return Address{}, false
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
	managed, err := l.ManagedLookups()
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	for _, a := range adopted {
		if other, ok := managed.Other(a); ok {
			return fmt.Errorf("%s has the lookup of %s, which is live: %w", a.Address, other, ErrAlreadyManaged)
		}
		managed.Add(a)
	}
	return nil
}
