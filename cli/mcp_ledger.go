package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// Every ledger `ubx mcp` opens is opened in this file: a served stack's own, for a
// tool or the approval page, and a neighbour's, for a $cross or a pin. A ledger is
// one stack's (core.Ledger.Append, and every walk of a chain), but which one is in
// the place that a stack is served from can change while the server runs. So each
// open looks at whose it is.
//
// TestMCP_LedgersAreOpenedInOnePlace fails if any other MCP file, or the approval
// package, opens a ledger itself.
//
// The one ledger opened elsewhere on an MCP call is a known_dependents
// one, ADR 0010's stated exception (knownDependentsFor).

// openAs opens a ledger with open, and refuses one that is not stack's. It says
// nothing about the other stack, not its name either: that one may not be served.
//
// The newest entry says whose it is. If that one can't be used, the read that needs
// it says why.
func openAs(ctx context.Context, stack string, open func(context.Context) (*core.Ledger, func() error, error)) (*core.Ledger, func() error, error) {
	ledger, closeLedger, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	// One call is one operation, which reads the ledger once (UBI-418).
	ledger = ledger.Operation()
	refuse := func(err error) (*core.Ledger, func() error, error) {
		closeLedger()
		return nil, nil, err
	}
	head, err := ledger.Head()
	if err != nil {
		return refuse(err)
	}
	if head == "" {
		return ledger, closeLedger, nil
	}
	newest, err := ledger.Read(head)
	switch {
	case errors.Is(err, core.ErrProposalNotFound), errors.Is(err, core.ErrCorruptLedgerEntry), errors.Is(err, core.ErrLedgerEntryAltered):
	case err != nil:
		return refuse(err)
	case newest.Stack != stack:
		return refuse(fmt.Errorf("where stack %q is served from there is the ledger of another stack now, so this call is refused. No tool can change that. Tell the person who runs this server", stack))
	}
	return ledger, closeLedger, nil
}

// openLedger opens st's ledger, the one that every command would open for it.
func (st *servedStack) openLedger(ctx context.Context) (*core.Ledger, func() error, error) {
	return openAs(ctx, st.Name, st.open)
}

func (st *servedStack) open(ctx context.Context) (*core.Ledger, func() error, error) {
	if st.set.parts.Ledger != nil {
		return st.openGiven(ctx)
	}
	return st.at.open(ctx)
}

// openGiven opens st's ledger in the store that the program running this server
// has for it, and that it names by the stack alone.
func (st *servedStack) openGiven(ctx context.Context) (*core.Ledger, func() error, error) {
	store, closeStore, err := st.set.parts.Ledger(ctx, st.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("ledger store: %w", err)
	}
	return core.OpenStoreAt(store, st.at.address), closeStore, nil
}

// servedScope is the served set as a resolver.LedgerScope.
type servedScope struct{ *servedStacks }

func (s *servedStacks) ledgerScope() resolver.LedgerScope { return servedScope{s} }

// OpenNeighbour opens a ledger Allow has allowed, which is a served stack's own.
// ref may lack the login that --serve has, as every pin does (UBI-340), so the
// served one is opened.
func (s servedScope) OpenNeighbour(ctx context.Context, stack, ref string) (*core.Ledger, func() error, error) {
	return s.named(stack).openLedger(ctx)
}

// nameFromLedger is the name of the stack whose ledger is at at, or "" if that has
// nothing in it. The store of another program (serverParts) can't be asked,
// because it takes the name.
func nameFromLedger(ctx context.Context, at ledgerPlace, parts serverParts) (string, error) {
	if parts.Ledger != nil {
		return "", nil
	}
	ledger, closeLedger, err := at.open(ctx)
	if err != nil {
		return "", err
	}
	defer closeLedger()
	settings, err := ledger.Settings()
	if err != nil || settings == nil {
		return "", err
	}
	return settings.Stack, nil
}

// checkServedLedgers refuses two served stacks with one ledger, which can be new
// and have no name of its own yet. A ledger that cannot be read does not stop the
// server: it is reported on warnOut, and every call that opens it gives the error.
func (s *servedStacks) checkServedLedgers(ctx context.Context, warnOut io.Writer) error {
	names := s.names()
	for i, name := range names {
		for _, other := range names[i+1:] {
			if a, b := s.byName[name], s.byName[other]; a.sameLedgerAs(b) {
				return fmt.Errorf("%s (stack %q) and %s (stack %q) have one ledger, and a ledger is one stack's", a.at, a.Name, b.at, b.Name)
			}
		}
	}
	for _, name := range names {
		st := s.byName[name]
		if s.unnamed != nil && st.sameLedgerAs(&servedStack{at: s.unnamed.at, set: s}) {
			return fmt.Errorf("%s (stack %q) and %s have one ledger, and a ledger is one stack's", st.at, name, s.unnamed.at)
		}
		ledger, closeLedger, err := st.openLedger(ctx)
		if err == nil {
			_, err = st.inCall(ledger)
			closeLedger()
		}
		if err != nil {
			fmt.Fprintf(warnOut, "ubx mcp: %s: %v\n", st.at, err)
		}
	}
	return nil
}

// sameLedgerAs reports whether st and other, two served stacks, have one
// ledger between them.
func (st *servedStack) sameLedgerAs(other *servedStack) bool {
	if other.at.remote() {
		return st.ownsLedger(other.at.address)
	}
	return st.ownsLedger(other.at.dir)
}
