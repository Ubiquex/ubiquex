package cli

import (
	"context"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// serverParts are the four parts of the MCP server that another program can
// have its own of (ubiquex-knowledge/decisions/0015-one-engine-two-binaries.md).
// ubxParts are those of `ubx mcp`.
//
// A part can refuse more than the engine does, and never less. What decides
// whether a change may be applied is in the engine: apply reads the change and
// its acceptance from the ledger, checks every entry it builds on, and asks
// neither Approval nor Plans. A plan from Plans is checked each time it is read.
type serverParts struct {
	// Approval makes what takes a plan to a human. The three functions are the
	// server's, for the channel to call.
	Approval func(approval.Lookup, approval.Accepted, approval.Decline) (approval.Channel, error)

	// Plans keeps the plans that wait for a human.
	Plans approval.Plans

	// Ledger opens the store of a served stack's own ledger. It is called for
	// every tool call that needs it, and what it returns is closed after that.
	// If the store is a core.ApplyLocker too, that keeps applies in other
	// processes out. Nil takes the ledger that the stack's .ubx/config says, as
	// ubx does.
	Ledger func(ctx context.Context, stack string) (store core.LedgerStore, closeStore func() error, err error)

	// Secrets has the values of the declared secrets.
	Secrets SecretValues
}

// ubxParts has no Approval, which needs the address to listen on: see
// startServing.
func ubxParts() serverParts {
	return serverParts{Plans: approval.NewMemoryPlans(), Secrets: envSecrets{}}
}
