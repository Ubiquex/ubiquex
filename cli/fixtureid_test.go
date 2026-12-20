package cli

import (
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// setFixtureID files a hand-built fixture proposal under its real content
// hash. Ledger.Read refuses an entry whose content does not hash to its id
// (ADR 0009 part 1), so a fixture written under an invented id reads as
// altered.
func setFixtureID(t *testing.T, p *core.Proposal) {
	t.Helper()
	id, err := core.Hash(p)
	if err != nil {
		t.Fatalf("hash fixture proposal: %v", err)
	}
	p.ID = id
}
