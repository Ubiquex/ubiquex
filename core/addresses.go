package core

import "fmt"

// AddressEntry is one resource this ledger holds or has held, active or
// (with includeTombstoned) destroyed -- the ledger-level half of
// `ubx addresses` (UBI-48, the fourth of the read-only projection quartet).
// Deliberately narrower than FleetEntry: no Lookup (addresses' own job is
// "what can I reference," not "how would status re-observe this
// resource"), but the same Provider *ProviderRef a caller needs to fetch
// the real schema this address's own referenceable attributes are drawn
// from, at the version this address itself was actually built against --
// never whatever a stack's [providers] table happens to pin today.
type AddressEntry struct {
	Address    Address
	Kind       ProposalKind
	ProposalID string
	AcceptedAt string
	Provider   *ProviderRef

	// Tombstoned is true only when includeTombstoned was requested and
	// this address's own most recent touch was a shipped destroy -- an
	// active address is always Tombstoned: false, TombstonedBy: "".
	Tombstoned   bool
	TombstonedBy string // the shipped destroy's own proposal ID
}

// Addresses returns one AddressEntry per resource l holds, sorted by
// canonical address string. With includeTombstoned false this is exactly
// Fleet(stack)'s own address set: both read resourcesOverChain. true also
// returns every resource that was destroyed and not created again, each
// annotated Tombstoned/TombstonedBy, since `ubx addresses --all` is an
// inventory that includes history.
func (l *Ledger) Addresses(stack string, includeTombstoned bool) ([]AddressEntry, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("addresses: %w", err)
	}
	return l.addressesOverChain(chain, stack, includeTombstoned)
}

// AddressesAt is Addresses as of an earlier head, standing in the same
// relation to it that FoldStateAt does to FoldState: `ubx restore` needs
// every resource that was live then (UBI-227).
func (l *Ledger) AddressesAt(headID string, stack string, includeTombstoned bool) ([]AddressEntry, error) {
	chain, err := l.ChainFrom(headID)
	if err != nil {
		return nil, fmt.Errorf("addresses: %w", err)
	}
	return l.addressesOverChain(chain, stack, includeTombstoned)
}

func (l *Ledger) addressesOverChain(chain []*Proposal, stack string, includeTombstoned bool) ([]AddressEntry, error) {
	resources, err := l.resourcesOverChain(chain, stack, false)
	if err != nil {
		return nil, fmt.Errorf("addresses: %w", err)
	}
	entries := make([]AddressEntry, 0, len(resources))
	for _, r := range resources {
		if !r.live && !includeTombstoned {
			continue
		}
		entries = append(entries, AddressEntry{
			Address:      r.addr,
			Kind:         r.latest.Kind,
			ProposalID:   r.latest.ID,
			AcceptedAt:   r.acceptedAt(),
			Provider:     r.provider(),
			Tombstoned:   !r.live,
			TombstonedBy: r.destroyedBy,
		})
	}
	return entries, nil
}
