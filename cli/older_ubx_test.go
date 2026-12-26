package cli

import (
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// acceptedUnchecked puts p in l as an ubx from before core.Validate made a
// check could have accepted it. What reads a ledger still has to cope.
func acceptedUnchecked(t *testing.T, l *core.Ledger, p *core.Proposal) *core.Proposal {
	t.Helper()
	hash, err := core.Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Status = hash, core.StatusAccepted
	p.Acceptance = &core.Acceptance{Method: core.MethodLocal, Approvers: []string{"someone"}, AcceptedAt: "2026-12-20T00:00:00Z"}
	if err := l.Append(p); err != nil {
		t.Fatal(err)
	}
	return p
}
