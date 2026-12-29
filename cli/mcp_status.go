package cli

import (
	"context"

	"github.com/ubiquex/ubiquex/core"
)

// stackProposalCount is how many proposals in chain belong to stack, or
// all of them when stack is empty. One git-local ledger can hold more than
// one stack's proposals, and a count for a named stack that included the
// others is the number state tells an agent to rely on (UBI-322).
func stackProposalCount(chain []*core.Proposal, stack string) int {
	if stack == "" {
		return len(chain)
	}
	n := 0
	for _, p := range chain {
		if p.Stack == stack {
			n++
		}
	}
	return n
}

// statusJSON is what the state tool says of a whole stack. Comparing with
// live state is scan's job, so DriftChecked is always false, and Drifted and
// Unreadable in Summary count nothing.
type statusJSON struct {
	Format       int                  `json:"format"`
	DriftChecked bool                 `json:"drift_checked"`
	Resources    []statusResourceJSON `json:"resources"`
	Summary      statusSummaryJSON    `json:"summary"`
}

type statusResourceJSON struct {
	Address    addressJSON `json:"address"`
	Kind       string      `json:"kind"`
	ProposalID string      `json:"proposal_id"`
	AcceptedAt string      `json:"accepted_at"`
}

type statusSummaryJSON struct {
	Total      int `json:"total"`
	Drifted    int `json:"drifted"`
	Unreadable int `json:"unreadable"`
	// ProposalsTotal is how many proposals the ledger holds of this stack,
	// which is NOT Total.
	//
	// Total is a fold, and a fold can legitimately be empty while the
	// ledger holds real history: a resource created and later destroyed
	// is tombstoned and skipped (core/fleet.go), so a ledger with two
	// proposals reports zero resources. An MCP session read exactly that
	// and concluded the ledger was empty. Without this field the two
	// situations are byte-identical in the response and the only way to
	// tell them apart is a second call the caller has no reason to make.
	ProposalsTotal int `json:"proposals_total"`
}

// computeStatusJSON is what st holds: its fold, from the ledger only, and
// its settings if the ledger has any.
func computeStatusJSON(ctx context.Context, st *servedStack) (*statusJSON, *settingsJSON, error) {
	ledger, closeLedger, err := st.openLedgerToFold(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer closeLedger()

	fleet, err := ledger.Fleet(st.Name)
	if err != nil {
		return nil, nil, err
	}
	// See statusSummaryJSON.ProposalsTotal for why this
	// second pass exists and what it costs.
	chain, err := ledger.Chain()
	if err != nil {
		return nil, nil, err
	}

	settings, err := ledger.SettingsOfLedger()
	if err != nil {
		return nil, nil, err
	}

	resources := make([]statusResourceJSON, 0, len(fleet))
	for _, e := range fleet {
		resources = append(resources, statusResourceJSON{
			Address:    addressToJSON(e.Address),
			Kind:       string(e.Kind),
			ProposalID: e.ProposalID,
			AcceptedAt: e.AcceptedAt,
		})
	}
	return &statusJSON{
		Format:       jsonFormatVersion,
		DriftChecked: false,
		Resources:    resources,
		Summary:      statusSummaryJSON{Total: len(fleet), ProposalsTotal: stackProposalCount(chain, st.Name)},
	}, settingsOf(settings), nil
}
