package core

import (
	"errors"
	"fmt"
	"slices"
)

// The verbs of UnappliedChange.Op.
const (
	OpCreate  = "create"
	OpModify  = "modify"
	OpDestroy = "destroy"
)

// UnappliedChange is an approved change to one address that no apply has
// completed.
type UnappliedChange struct {
	Address    string `json:"address"`
	Op         string `json:"op"`
	ProposalID string `json:"proposal_id"`
	// ResultUnknown is whether it was tried and nobody knows what became of
	// it. For a create, the resource may exist.
	ResultUnknown bool `json:"result_unknown,omitempty"`
}

// UnappliedChanges lists what approved changes would still do to an address
// p changes too, oldest first for each address. Once one of the two is
// applied the other is refused (VerifyPlan). One whose apply failed is
// listed: it can be applied again. One that VerifyPlan refuses by now is
// not, because it can't. stack is as for VerifyPlan.
//
// A drift_adopt is a change to its address once it is accepted. An adoption is
// not asked about.
func (l *Ledger) UnappliedChanges(p *Proposal, stack StackProviders) ([]UnappliedChange, error) {
	if p.Kind == KindAdoption {
		return nil, nil
	}
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("unapplied changes: %w", err)
	}
	// Of each earlier change that touches one of p's addresses.
	canApply := map[string]bool{}
	var out []UnappliedChange
	for _, addr := range changedAddresses(p) {
		for _, i := range l.about(chain, addr) {
			earlier := chain[i]
			op := earlier.opOn(addr)
			if !earlier.Kind.NeedsApply() || op == "" {
				continue
			}
			attempts, err := l.ApplyAttempts(earlier.ID)
			if err != nil {
				return nil, fmt.Errorf("unapplied changes: %w", err)
			}
			last := lastCall(attempts, addr)
			if last == ResourceApplied {
				continue
			}
			can, checked := canApply[earlier.ID]
			if !checked {
				err := l.VerifyPlan(earlier, stack)
				if err != nil && !refusesPlan(err) {
					return nil, fmt.Errorf("unapplied changes: %w", err)
				}
				can = err == nil
				canApply[earlier.ID] = can
			}
			if can {
				out = append(out, UnappliedChange{Address: addr.String(), Op: op, ProposalID: earlier.ID, ResultUnknown: resultUnknown(last)})
			}
		}
	}
	return out, nil
}

// StoppedChanges lists what approved changes of the stack would still do, and no
// apply will any more once the stack has the providers after instead of before:
// they were planned with one that it then has in another version, with other settings,
// or not at all.
// They are oldest first.
func (l *Ledger) StoppedChanges(before, after StackProviders) ([]UnappliedChange, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("stopped changes: %w", err)
	}
	var out []UnappliedChange
	for _, p := range chain {
		if !p.Kind.NeedsApply() {
			continue
		}
		if err := l.VerifyPlan(p, before); refusesPlan(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("stopped changes: %w", err)
		}
		err := l.VerifyPlan(p, after)
		if err != nil && !refusesPlan(err) {
			return nil, fmt.Errorf("stopped changes: %w", err)
		}
		gone := slices.ContainsFunc(p.providers(), func(r *ProviderRef) bool {
			return r != nil && before.Declares(r.Source) && !after.Declares(r.Source)
		})
		if !errors.Is(err, ErrOtherProviderVersion) && !errors.Is(err, ErrOtherProviderSettings) && !gone {
			continue
		}
		attempts, err := l.ApplyAttempts(p.ID)
		if err != nil {
			return nil, fmt.Errorf("stopped changes: %w", err)
		}
		for _, addr := range changedAddresses(p) {
			if last := lastCall(attempts, addr); last != ResourceApplied {
				out = append(out, UnappliedChange{Address: addr.String(), Op: p.opOn(addr), ProposalID: p.ID, ResultUnknown: resultUnknown(last)})
			}
		}
	}
	return out, nil
}

// providers are those that p's entries name. One that names none has nil.
func (p *Proposal) providers() []*ProviderRef {
	var out []*ProviderRef
	for _, raw := range p.Delta.Creates {
		out = append(out, createNodeProvider(raw))
	}
	for i := range p.Delta.Modifies {
		out = append(out, p.Delta.Modifies[i].Provider)
	}
	for i := range p.Delta.Destroys {
		out = append(out, p.Delta.Destroys[i].Provider)
	}
	return out
}

// refusesPlan tells what VerifyPlan says of a proposal from a ledger it
// could not read.
func refusesPlan(err error) bool {
	for _, refusal := range []error{ErrDisagreesWithLedger, ErrAlreadyManaged, ErrOutsideStack, ErrTwoEntries, ErrAmbiguousKeys, ErrMisspelledKey, ErrOtherProviderVersion, ErrOtherProviderSettings, ErrNoProviderNamed} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// changedAddresses is every address p has an entry for.
func changedAddresses(p *Proposal) []Address {
	var out []Address
	for _, raw := range p.Delta.Creates {
		if addr, err := createdAddress(raw); err == nil {
			out = append(out, addr)
		}
	}
	for i := range p.Delta.Modifies {
		out = append(out, p.Delta.Modifies[i].Target)
	}
	for i := range p.Delta.Destroys {
		out = append(out, p.Delta.Destroys[i].Address)
	}
	return out
}

// opOn is what p's entry for addr does to it, or "" if it has none.
func (p *Proposal) opOn(addr Address) string {
	for _, raw := range p.Delta.Creates {
		if at, err := createdAddress(raw); err == nil && at == addr {
			return OpCreate
		}
	}
	for i := range p.Delta.Modifies {
		if p.Delta.Modifies[i].Target == addr {
			return OpModify
		}
	}
	for i := range p.Delta.Destroys {
		if p.Delta.Destroys[i].Address == addr {
			return OpDestroy
		}
	}
	return ""
}
