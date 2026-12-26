package core

import "fmt"

// UnappliedCreate is an approved create that no apply has completed.
type UnappliedCreate struct {
	Address    string `json:"address"`
	ProposalID string `json:"proposal_id"`
}

// UnappliedCreates lists the proposals in the ledger that create an address
// p creates too and whose create has not been applied, oldest first. Whichever
// is applied first stops the other (VerifyPlan). One whose apply failed is
// listed as well: it can be applied again, and its resource may exist. One
// that something else has stopped already is not.
func (l *Ledger) UnappliedCreates(p *Proposal) ([]UnappliedCreate, error) {
	if p.Kind != KindChange || len(p.Delta.Creates) == 0 {
		return nil, nil
	}
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("unapplied creates: %w", err)
	}
	var out []UnappliedCreate
	for _, raw := range p.Delta.Creates {
		addr, err := createdAddress(raw)
		if err != nil {
			return nil, err
		}
		for _, earlier := range chain {
			if earlier.Kind != KindChange || !earlier.SetsOutToCreate(addr) {
				continue
			}
			_, _, _, applied, err := l.shippedCreateFold(earlier.ID, addr)
			if err != nil {
				return nil, fmt.Errorf("unapplied creates: %w", err)
			}
			if applied {
				continue
			}
			stopped, _, err := l.madeLiveSince(chain, earlier.ID, earlier.Parent, addr)
			if err != nil {
				return nil, fmt.Errorf("unapplied creates: %w", err)
			}
			if stopped == nil {
				out = append(out, UnappliedCreate{Address: addr.String(), ProposalID: earlier.ID})
			}
		}
	}
	return out, nil
}
