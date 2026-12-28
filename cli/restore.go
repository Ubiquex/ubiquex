package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// newRestoreCmd is UBI-227's CLI surface for restoring a stack to an
// earlier ledger head. A restore is a normal proposal, not a rewind --
// the ledger is append-only, so restoring means appending a proposal
// whose delta produces the target head's own shape, resolved against
// CURRENT reality, signed like anything else, and shipped through the
// normal executor path (ubiquex-knowledge/records/retired/architecture.md's own core thesis, applied
// here without exception).
//
// Exact-state semantics, decided (2026-08-30, Linear UBI-227): a resource
// that exists now but not in the target head is destroyed. This is a
// literal restore, not a merge. The safety comes from the proposal
// itself, not from softening the semantics -- blast radius names every
// destroy, the diff is reviewable before signing, and "ubx accept" already
// requires --confirm-destroys for any proposal with a real destroy in it,
// the same protection every other destructive change already gets. No new
// safety mechanism is added here.
//
// Reuses ordinary kind:"change" and the unmodified resolver.Resolve
// pipeline -- never a new proposal kind. core.KindRevert ("revert") is a
// real, declared, but never-implemented enum slot (core/proposal.go); it
// stays untouched rather than repurposed here, since restore's own shape
// (real creates and destroys, folded only once shipped) matches
// KindChange, not drift_revert's own modify-only, folds-on-accept
// posture. What names a restore is provenance, not kind -- the same
// mechanism "ubx promote" already established: an additive
// core.IntentSource{Kind: "restore", Ref: <target head>}, rendered by
// cli/why.go's renderIntentSource right next to "promotion" -- so "ubx
// why" can later explain that a change restored a specific earlier head
// without inferring it from a gap in history.
//
// What is restored is worked out by resolver.Restore, which the plan tool of
// `ubx mcp` calls too (UBI-317).
//
// A restore of a restore needs no special handling: its own resulting
// head is an ordinary head like any other, valid as a future restore
// target the same way any other head is, and each restore's own
// IntentSource names its own specific target -- ubx why never conflates
// one restore with another.
//
// UBI-228: the target argument accepts a human-readable alias
// (resolveHeadOrAlias, cli/alias.go) as well as a raw hash -- naming a
// head rather than pasting one is exactly the interaction that ticket
// exists for. A raw hash still resolves exactly as it always has; alias
// resolution only ever runs when the argument doesn't already match the
// hash shape.
func newRestoreCmd() *cobra.Command {
	var (
		ledgerDir       string
		stack           string
		providerPath    string
		source          string
		providerVersion string
		out             string
		timeout         time.Duration
		knownDependents []string
	)

	cmd := &cobra.Command{
		Use:   "restore <head-or-alias>",
		Short: "Generate a proposal restoring a stack to an earlier ledger head",
		Long: `Reads <head-or-alias> (a real, already-recorded proposal id -- "ubx history" lists
real candidates -- or an alias assigned via "ubx alias set", UBI-228) and reconstructs
the stack's own exact shape as it existed at that head:
every resource the target head's own chain actually contains, with its own resolved
config as it was recorded then. A value that the ledger records as taken from another
resource, such as its id, is taken from that one again if the restore creates it again.

The result is worked out against what the ledger records now, not copied: a resource the
target head had but the ledger does not have now is a create; one both have, with a
different value, is a modify; one the ledger has now but the target head did not is a
destroy. No resource is read from the provider, so a change made outside ubx is not seen
here. "ubx scan" finds those. Blast radius and cost delta come out of the ordinary
resolver path, real and reviewable, the same as any other proposal.

This is exact-state restore, not a merge: a resource created since the target head is
destroyed, unconditionally -- the same "does not need its own special handling" posture
"ubx accept --confirm-destroys" already gives every other destructive proposal.

Never touches the ledger directly, exactly like "ubx resolve"/"ubx plan"/"ubx promote" --
the result is saved as a hash-addressed plan file under .ubx/plans/, ready for
"ubx ship <hash>" or "ubx accept" like any other proposal.`,
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := LoadConfig(cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			applyStackDefault(cmd, &stack, cfg)

			// UBI-228: args[0] is either a real hash or an alias assigned
			// via "ubx alias set" -- resolveHeadOrAlias tries the hash
			// shape first, completely unchanged from before this ticket,
			// so a raw hash here behaves exactly as it always has.
			targetHead, resolvedStack, err := resolveHeadOrAlias(ledgerDir, stack, args[0])
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			if resolvedStack != "" {
				stack = resolvedStack
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()

			ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, stack, cfg)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			defer closeLedger()

			targetProposal, err := ledger.Read(targetHead)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			// The target proposal's own recorded Stack, never the --stack
			// flag/config default -- --stack only ever selects WHICH
			// ledger to open (openLedgerForStack, relevant for a remote
			// store; unused for the default git-local one), and is never
			// guaranteed to be set at all for the common local case. The
			// proposal itself already names its own real stack
			// unambiguously; using anything else here risks synthesizing
			// an intent for the wrong (or an empty) stack.
			restoreStack := targetProposal.Stack

			providers, err := loadResolveProviders(ctx, cmd, cfg, &providerPath, &source, &providerVersion)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}

			p, left, err := resolver.Restore(ledger, providers, targetProposal, fmt.Sprintf("restore %s to ledger head %s", restoreStack, displayHash(targetHead, false)),
				knownDependentsFor(cfg, knownDependents), resolver.WithLedgerScope(allowAllLedgers{ledger}), resolveSecrets(cfg))
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}

			hash, err := core.Hash(p)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			data, err := json.MarshalIndent(p, "", "  ")
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: marshal proposal: %w", err)}
			}
			planPath, err := writePlanFile(ledgerDir, hash, data)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
			}
			if out != "" {
				if err := os.WriteFile(out, data, 0o644); err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("restore: %w", err)}
				}
			}

			outWriter := cmd.OutOrStdout()
			st := newStyler(cmd)
			fmt.Fprintf(outWriter, "restoring %s -> ledger head %s\n", restoreStack, st.Hash(targetHead))
			renderPlanReceipt(outWriter, st, p, planReceiptHeader(st, p.Stack, ""), true, nil)
			if old := oldValues(left); len(old) > 0 {
				fmt.Fprintf(outWriter, "\nwarning: %s:\n  %s\n", core.WhyOldValue, strings.Join(old, "\n  "))
			}
			fmt.Fprintf(outWriter, "\nplan: %s\nubx-proposal: %s\nnext: %s\n", planPath, st.Blue(hash), nextShipHint([]string{hash}, p.BlastRadius.Destroys > 0))
			return nil
		},
	}

	cmd.Flags().StringVar(&ledgerDir, "ledger-dir", ".", "root directory containing ledger/ and .ubx/")
	cmd.Flags().StringVar(&stack, "stack", "", "which stack to restore -- required only when .ubx/config's [ledger] store is a remote store; unused for the default git store")
	cmd.Flags().StringVar(&providerPath, "provider", "", "path to the provider binary (mutually exclusive with --source)")
	cmd.Flags().StringVar(&source, "source", "", "provider source address, e.g. hashicorp/aws (mutually exclusive with --provider; requires --provider-version; unused if config declares [thirdparty_providers])")
	cmd.Flags().StringVar(&providerVersion, "provider-version", "", "explicit provider version to acquire (required with --source)")
	cmd.Flags().StringVar(&out, "out", "", "additionally write the full resolved proposal here (the plan is always saved under .ubx/plans/ regardless)")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "timeout for provider acquisition and schema fetch")
	cmd.Flags().StringArrayVar(&knownDependents, "known-dependent", nil, "ledger_dir of a neighbor stack to check for cross-stack orphan references before destroying (repeatable; adds to .ubx/config's own known_dependents list rather than replacing it)")
	return cmd
}
