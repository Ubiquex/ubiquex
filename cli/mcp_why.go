package cli

import (
	"context"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
)

// computeWhyJSON is the `ubx_why` MCP tool's own "do the lookup, build the
// payload" logic (UBI-25, ubiquex-knowledge/records/retired/architecture.md -- MCP server). It produces
// the exact same *whyJSON shape `ubx why --json` does, but is no longer
// literally shared code with it -- `cli/why.go`'s own RunE grew its own
// [ledger]-aware lookup (openLedgerForStack, UBI-32) independently, and
// this function is the one place left that still needed the identical
// fix; a stale version of this comment claimed the two were still one
// shared implementation, which stopped being true the moment that
// happened and was never corrected until now. err is non-nil only for a
// genuine failure (bad argument, unreadable ledger, no proposals found).
func computeWhyJSON(ctx context.Context, cfg *Config, ledgerDir, stack, arg string) (*whyJSON, error) {
	if proposalIDPattern.MatchString(arg) {
		// A bare proposal ID carries no stack of its own (ubiquex-knowledge/records/retired/architecture.md
		// -- Addressing) -- the caller-supplied stack is what a remote store
		// needs to know which chain to open at all, exactly like `ubx why
		// --stack`.
		ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, stack, cfg)
		if err != nil {
			return nil, err
		}
		defer closeLedger()

		// The stack is the served stack the call named (UBI-332). A
		// git-local ledger opens whatever the stack, so the id has to be
		// held to it here.
		p, err := readStackProposal(ledger, stack, arg)
		if err != nil {
			return nil, err
		}
		return &whyJSON{Format: jsonFormatVersion, Proposal: p}, nil
	}

	addr, ok := core.ParseAddress(arg)
	if !ok {
		return nil, fmt.Errorf("%q is not a valid proposal ID (64-char hex) or resource address (<stack>.<type>.<name>)", arg)
	}
	// The address itself already names its own stack -- used directly,
	// regardless of the caller-supplied stack, since it's unambiguous by
	// construction (matching `ubx why`'s own address branch).
	ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, addr.Stack, cfg)
	if err != nil {
		return nil, err
	}
	defer closeLedger()

	proposals, err := ledger.ProposalsForAddress(addr)
	if err != nil {
		return nil, err
	}
	proposals = ownProposals(proposals, addr.Stack)
	if len(proposals) == 0 {
		return nil, fmt.Errorf("no proposals found for %s", addr)
	}
	// Newest first, matching the human/--json view's own order.
	chain := make([]*core.Proposal, len(proposals))
	for i, p := range proposals {
		chain[len(proposals)-1-i] = p
	}
	return &whyJSON{Format: jsonFormatVersion, Chain: chain}, nil
}
