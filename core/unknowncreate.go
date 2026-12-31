package core

import "fmt"

// inputKindEarlierCreate is the kind of the resolution input that says, of
// an address the proposal creates, that an earlier proposal's create of it
// has an unknown result, so the resource may be there already (UBI-353).
// Resource is the address, From the earlier proposal and Status "unknown".
// It is part of what the proposal's hash covers, so it is what the approver
// was shown.
const inputKindEarlierCreate = "earlier_create"

// EarlierCreate is the resolution input that says proposal by may have
// created addr already.
func EarlierCreate(addr Address, by string) ResolutionInput {
	return ResolutionInput{Kind: inputKindEarlierCreate, Resource: addr.String(), From: by, Status: "unknown"}
}

// IsEarlierCreate reports whether in is what EarlierCreate returns.
func (in ResolutionInput) IsEarlierCreate() bool { return in.Kind == inputKindEarlierCreate }

func (p *Proposal) namesEarlierCreate(addr Address, by string) bool {
	for _, in := range p.Resolution.Inputs {
		if in.IsEarlierCreate() && in.Resource == addr.String() && in.From == by {
			return true
		}
	}
	return false
}

// lastCall is the state that says what became of the last change to addr
// that attempts asked the provider for, or "" if they recorded nothing about
// addr. An attempt that ended at pending asked for nothing, so it does not
// settle an earlier call (UBI-350).
func lastCall(attempts []*ApplyRecord, addr Address) ResourceState {
	var last ResourceState
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address != addr {
				continue
			}
			for _, t := range ra.Transitions {
				if t.State != ResourcePending || !resultUnknown(last) {
					last = t.State
				}
			}
		}
	}
	return last
}

// resultUnknown reports whether s leaves open whether the change was made.
func resultUnknown(s ResourceState) bool {
	return s == ResourceInFlight || s == ResourceUnknownPostTimeout || s == ResourceStillUnknown
}

// UnknownCreates is the resources that p creates and that may exist without
// the ledger holding them: attempts, which are p's, asked the provider for
// the create, and nobody has learned the result. Nothing can look such a
// resource up, so a person has to. A create that never reached the provider
// is not one, nor is one the ledger holds as applied.
//
// in_flight counts, so while another apply of p is running its creates are
// listed too. Read attempts with the apply lock held (LockApply) to tell an
// interrupted create from a running one.
func UnknownCreates(p *Proposal, attempts []*ApplyRecord) []Address {
	if p.Kind != KindChange {
		return nil
	}
	var out []Address
	for _, raw := range p.Delta.Creates {
		if addr, err := createdAddress(raw); err == nil && resultUnknown(lastCall(attempts, addr)) {
			out = append(out, addr)
		}
	}
	return out
}

// EarlierUnknownCreates is the proposals whose create of addr has an unknown
// result, oldest first. One no longer counts once another proposal has
// changed addr since: the resource was adopted, or somebody looked, found
// nothing and had it created again.
func (l *Ledger) EarlierUnknownCreates(addr Address) ([]string, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("earlier creates: %w", err)
	}
	out, err := l.unknownCreatesOver(chain, "", addr)
	if err != nil {
		return nil, fmt.Errorf("earlier creates: %w", err)
	}
	return out, nil
}

// unknownCreatesOver is EarlierUnknownCreates over chain, without the
// proposal whose hash is id.
func (l *Ledger) unknownCreatesOver(chain []*Proposal, id string, addr Address) ([]string, error) {
	var out []string
	about := l.about(chain, addr)
	for n, i := range about {
		q := chain[i]
		if q.ID == id || q.Kind != KindChange || !q.SetsOutToCreate(addr) {
			continue
		}
		attempts, err := l.ApplyAttempts(q.ID)
		if err != nil {
			return nil, err
		}
		if !resultUnknown(lastCall(attempts, addr)) {
			continue
		}
		settled := false
		for _, j := range about[n+1:] {
			_, sure, err := l.changeTo(chain[j], addr)
			if err != nil {
				return nil, err
			}
			settled = settled || sure
		}
		if !settled {
			out = append(out, q.ID)
		}
	}
	return out, nil
}
