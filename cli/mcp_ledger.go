package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// Every ledger `ubx mcp` opens is opened in this file, through
// openOneStackLedger: a served stack's own, for a tool or the approval
// page, and a neighbour's, for a $cross or a pin. MCP serves a stack only
// from a ledger that holds that stack and no other
// (ubiquex-knowledge/decisions/0011-mcp-serves-one-stack-per-ledger.md),
// and the check has to run on each open, because the ledger can change
// while the server runs.
//
// Two tests hold new code to that. TestMCP_LedgersAreOpenedInOnePlace
// fails if any other MCP file, or the approval package, opens a ledger
// itself. TestMCP_EveryToolRefusesASharedLedger fails if a registered tool
// has no case there showing that it refuses.
//
// The one ledger opened elsewhere on an MCP call is a known_dependents
// one, ADR 0010's stated exception (knownDependentsFor).

// errSharedLedger marks the refusal of a ledger that holds a stack other
// than the one it is served as.
var errSharedLedger = errors.New("ubx mcp serves only single-stack ledgers")

// sharedLedgerRefusal is what a call gets when stack's ledger holds another
// stack too. It says nothing about the other stack, not its name either:
// that stack may not be served. There is no command that splits a ledger,
// and this must not suggest one (ADR 0011).
func sharedLedgerRefusal(stack string) error {
	return fmt.Errorf("the ledger of stack %q holds proposals of another stack, and %w, so this call is refused. "+
		"No tool can change that. Tell the person who runs this server: the ubx CLI still works on this ledger (scan, plan, ship and verify), and each of its proposals is a file in ledger/proposals", stack, errSharedLedger)
}

// stackCheck is when a ledger is checked to hold one stack.
type stackCheck int

const (
	// checkOnOpen walks the chain before the ledger is handed over.
	checkOnOpen stackCheck = iota
	// checkInFold leaves the check to the caller's own first fold of the
	// chain, which refuses in the same words, so the chain is not walked
	// twice. It is only for a caller that folds before it uses or writes
	// anything.
	checkInFold
)

// openOneStackLedger opens a ledger with open and holds it to stack. The
// returned ledger refuses to fold a chain that holds another stack's
// proposal whichever check is given, so a ledger that becomes shared after
// it was opened is refused too.
func openOneStackLedger(ctx context.Context, stack string, check stackCheck, open func(context.Context) (*core.Ledger, func() error, error)) (*core.Ledger, func() error, error) {
	opened, closeLedger, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	ledger := opened.OnlyStack(stack, sharedLedgerRefusal(stack))
	if check == checkOnOpen {
		if err := ledger.CheckOnlyStack(); err != nil {
			closeLedger()
			return nil, nil, err
		}
	}
	return ledger, closeLedger, nil
}

// openLedger opens st's ledger, the one every CLI verb would open for it,
// and refuses it if it holds another stack. A tool uses this one unless
// openLedgerToFold's condition holds.
func (st *servedStack) openLedger(ctx context.Context) (*core.Ledger, func() error, error) {
	return st.open(ctx, checkOnOpen)
}

// openLedgerToFold is openLedger for a tool that folds the whole chain
// before it uses or writes anything: the fold makes the check (checkInFold).
func (st *servedStack) openLedgerToFold(ctx context.Context) (*core.Ledger, func() error, error) {
	return st.open(ctx, checkInFold)
}

func (st *servedStack) open(ctx context.Context, check stackCheck) (*core.Ledger, func() error, error) {
	return openOneStackLedger(ctx, st.Name, check, func(ctx context.Context) (*core.Ledger, func() error, error) {
		if st.set.parts.Ledger == nil {
			return openLedgerForStack(ctx, st.Root, st.Name, st.Cfg)
		}
		return st.openGiven(ctx)
	})
}

// openGiven opens st's ledger in the store that the program running this server
// has for it, and that it names by the stack alone.
func (st *servedStack) openGiven(ctx context.Context) (*core.Ledger, func() error, error) {
	store, closeStore, err := st.set.parts.Ledger(ctx, st.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("ledger store: %w", err)
	}
	return core.OpenStoreForStack(store, st.Cfg.Ledger.Store, st.Cfg.Ledger.External), closeStore, nil
}

// servedScope is the served set as a resolver.LedgerScope.
type servedScope struct{ *servedStacks }

func (s *servedStacks) ledgerScope() resolver.LedgerScope { return servedScope{s} }

// OpenNeighbour opens a ledger Allow has allowed: it is a served stack's
// own, and is held to that stack like any other.
func (s servedScope) OpenNeighbour(ctx context.Context, stack, ref string, folds bool) (*core.Ledger, func() error, error) {
	check := checkOnOpen
	if folds {
		check = checkInFold
	}
	return openOneStackLedger(ctx, stack, check, func(ctx context.Context) (*core.Ledger, func() error, error) {
		// Allow found ref to be this served stack's own ledger. ref may
		// lack the credentials the stack's config has, as every pin does
		// (UBI-340), so the configured address is the one opened.
		st := s.byName[stack]
		if s.parts.Ledger != nil {
			return st.openGiven(ctx)
		}
		if st.remoteStore() {
			own, err := ledgerstore.WithStack(st.Cfg.Ledger.Store, st.Name)
			if err != nil {
				return nil, nil, err
			}
			ref = own
		}
		return core.OpenRef(ctx, ref)
	})
}

// checkServedLedgers is the startup half of ADR 0011: no two served stacks
// may be served from one ledger, and no served ledger may hold another
// stack's proposal. The error names the root, for the person starting the
// server.
//
// A ledger that cannot be read at all does not stop the server, as before:
// it is reported on warnOut, and every call that opens it checks again and
// gives the error.
func (s *servedStacks) checkServedLedgers(ctx context.Context, warnOut io.Writer) error {
	names := s.names()
	for i, name := range names {
		for _, other := range names[i+1:] {
			if a, b := s.byName[name], s.byName[other]; a.sameLedgerAs(b) {
				return fmt.Errorf("stack roots %s (stack %q) and %s (stack %q) have the same ledger, and %w. "+
					"The ubx CLI still works on this one", a.Root, a.Name, b.Root, b.Name, errSharedLedger)
			}
		}
	}
	for _, name := range names {
		st := s.byName[name]
		_, closeLedger, err := st.openLedger(ctx)
		if errors.Is(err, errSharedLedger) {
			return fmt.Errorf("stack root %s: its ledger holds proposals of a stack other than %q, the one its .ubx/config names, and %w. "+
				"The ubx CLI still works on this one", st.Root, st.Name, errSharedLedger)
		}
		if err != nil {
			fmt.Fprintf(warnOut, "ubx mcp: stack root %s: could not check that its ledger holds only stack %q, so every call that opens it will check: %v\n", st.Root, st.Name, err)
			continue
		}
		closeLedger()
	}
	return nil
}

// sameLedgerAs reports whether st and other, two served stacks, have one
// ledger between them.
func (st *servedStack) sameLedgerAs(other *servedStack) bool {
	if !other.remoteStore() {
		return st.ownsLedger(other.Root)
	}
	addr, err := ledgerstore.WithStack(other.Cfg.Ledger.Store, other.Name)
	return err == nil && st.ownsLedger(addr)
}
