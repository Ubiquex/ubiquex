package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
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
		"No tool can change that. Tell the person who runs this server: `ubx verify` and `ubx stats` still read this ledger, and each of its proposals is in it under ledger/proposals", stack, errSharedLedger)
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
			return st.at.open(ctx)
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
	return core.OpenStoreAt(store, st.at.address), closeStore, nil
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
		// lack the login that --serve has, as every pin does (UBI-340), so
		// the served one is opened.
		st := s.named(stack)
		if s.parts.Ledger != nil {
			return st.openGiven(ctx)
		}
		return st.at.open(ctx)
	})
}

// nameFromLedger is the name of the stack whose ledger is at at: the one that its
// settings give it, or else file's, or else the one that its proposals are of. It
// is "" if nothing says. The store of another program (serverParts) can't be
// asked, because it takes the name. There it is file's, and also after an error.
func nameFromLedger(ctx context.Context, at ledgerPlace, file *Config, parts serverParts) (string, error) {
	if parts.Ledger != nil {
		return file.Stack, nil
	}
	ledger, closeLedger, err := at.open(ctx)
	if err != nil {
		return file.Stack, err
	}
	defer closeLedger()
	settings, err := ledger.SettingsOfLedger()
	if err != nil {
		return file.Stack, err
	}
	if settings != nil {
		return settings.Stack, nil
	}
	if file.Stack != "" {
		return file.Stack, nil
	}
	names, err := stacksIn(ledger)
	if err != nil || len(names) == 0 {
		return "", err
	}
	return names[0], nil // checkServedLedgers refuses a ledger that has others
}

// checkServedLedgers is the startup half of ADR 0011: no two served stacks
// may be served from one ledger, and no served ledger may hold another
// stack's proposal. The error names the root, for the person starting the
// server.
//
// A ledger that cannot be read at all does not stop the server, as before:
// it is reported on warnOut, and every call that opens it checks again and
// gives the error. So is a config file that says something else than the
// ledger's settings.
func (s *servedStacks) checkServedLedgers(ctx context.Context, warnOut io.Writer) error {
	names := s.names()
	for i, name := range names {
		for _, other := range names[i+1:] {
			if a, b := s.byName[name], s.byName[other]; a.sameLedgerAs(b) {
				return fmt.Errorf("%s (stack %q) and %s (stack %q) have one ledger, and %w. "+
					"`ubx verify` and `ubx stats` still read it", a.at, a.Name, b.at, b.Name, errSharedLedger)
			}
		}
	}
	for _, name := range names {
		st := s.byName[name]
		if s.unnamed != nil && st.sameLedgerAs(&servedStack{at: s.unnamed.at, set: s}) {
			return fmt.Errorf("%s (stack %q) and %s have one ledger, and %w", st.at, name, s.unnamed.at, errSharedLedger)
		}
		ledger, closeLedger, err := st.openLedger(ctx)
		if errors.Is(err, errSharedLedger) {
			return fmt.Errorf("%s: its ledger holds proposals of a stack other than %q, which it is served as, and %w. "+
				"`ubx verify` and `ubx stats` still read it", st.at, st.Name, errSharedLedger)
		}
		if err != nil {
			fmt.Fprintf(warnOut, "ubx mcp: %s: could not check that its ledger holds only stack %q, so every call that opens it will check: %v\n", st.at, st.Name, err)
			continue
		}
		// The tools that use the settings say it too, until it is corrected.
		if _, err := st.inCall(ledger); err != nil {
			fmt.Fprintf(warnOut, "ubx mcp: %s: %v\n", st.at, err)
		}
		closeLedger()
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
