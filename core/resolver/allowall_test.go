package resolver

import (
	"context"

	"github.com/ubiquex/ubiquex/core"
)

// allowAll is a LedgerScope that allows everything, as the CLI's does.
type allowAll struct{}

func (allowAll) Allow(stack, ref string) error { return nil }

func (allowAll) OpenNeighbour(ctx context.Context, stack, ref string, folds bool) (*core.Ledger, func() error, error) {
	return core.OpenRef(ctx, ref)
}
