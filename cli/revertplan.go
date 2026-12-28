package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// newRevertPlanCmd is UBI-16's "revert emits plan"
// (ubiquex-knowledge/records/retired/architecture.md's Revert path): takes an already-accepted
// drift_revert proposal and prints what the revert changes. It never writes
// a file, never touches cloud, and has no --write flag at all. `ubx ship`
// and the MCP apply tool make the change; this command only ever emits.
func newRevertPlanCmd() *cobra.Command {
	var (
		ledgerDir string
		stack     string
	)

	cmd := &cobra.Command{
		Use:   "revert-plan <proposal-id>",
		Short: "Emit the reconciliation plan for an accepted drift_revert proposal -- never makes any change",
		Long: `Emit the reconciliation plan for an accepted drift_revert proposal: a human-readable
list of what changed and what restoring it requires.

ubx revert-plan NEVER writes a file and NEVER touches cloud. To make the correction, run
"ubx ship <proposal-id>", or have an agent call the MCP tool apply with that id. ubx can't
restore a value shown as (redacted), because the ledger has only a fingerprint of it: set
that one yourself.`,
		Args: cobra.ExactArgs(1),
		// Exit code is a CI contract (UBI-20, docs/exit-codes.mdx): 0 (the
		// plan was emitted, or there was nothing to plan) or 2 (error).
		// Exit 1 meant "manual .tf steps are needed", which ended with
		// --tf-dir (UBI-301). SilenceUsage/Errors: same reasoning as
		// status.go.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := LoadConfig(cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("revert-plan: %w", err)}
			}
			applyStackDefault(cmd, &stack, cfg)

			// A bare proposal ID carries no stack of its own (ubiquex-knowledge/records/retired/architecture.md
			// -- Addressing) -- --stack (or its config default) is what a
			// remote store needs to know which chain to open at all, exactly
			// like `ubx why`/`ubx ship`.
			ledger, closeLedger, err := openLedgerForStack(cmd.Context(), ledgerDir, stack, cfg)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("revert-plan: %w", err)}
			}
			defer closeLedger()

			ref, refErr := resolveProposalPrefix(ledgerDir, args[0])
			if refErr != nil {
				ref = args[0]
			}
			p, err := ledger.Read(ref)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: err}
			}
			if p.Kind != core.KindDriftRevert {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("revert-plan: proposal %s is kind %q, not drift_revert -- revert-plan only works on a proposed revert", p.ID, p.Kind)}
			}
			if p.Status != core.StatusAccepted {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("revert-plan: proposal %s is not accepted (status %q)", p.ID, p.Status)}
			}
			if len(p.Delta.Modifies) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "revert-plan: proposal has no delta.modifies entries -- nothing to plan")
				return nil
			}

			out := cmd.OutOrStdout()
			printPlan(out, p.Delta.Modifies)

			fmt.Fprintf(out, "\nnothing was changed. To make the correction above: ubx ship %s\n", shortRef(p.ID))
			if left := redactedTargets(p.Delta.Modifies); len(left) > 0 {
				fmt.Fprintf(out, "ubx can't restore a redacted value, and ship declines a resource that has one. Correct these yourself: %s\n", strings.Join(left, ", "))
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&ledgerDir, "ledger-dir", ".", "root directory containing ledger/ and .ubx/")
	cmd.Flags().StringVar(&stack, "stack", "", "which stack's ledger to open -- required only when .ubx/config's [ledger] store is a remote store; unused for the default git store")
	return cmd
}

// redactedTargets is every resource with a value to restore that the ledger
// holds only a fingerprint of. ship declines those.
func redactedTargets(modifies []core.Modification) []string {
	var out []string
	for _, m := range modifies {
		for _, after := range m.After {
			if core.IsRedactedValue(after) {
				out = append(out, m.Target.String())
				break
			}
		}
	}
	return out
}

// printPlan prints the human-readable reconciliation plan: one line per
// changed attribute, current (drifted) value -> restore-to (ledger-truth)
// value.
func printPlan(out io.Writer, modifies []core.Modification) {
	fmt.Fprintln(out, "--- plan ---")
	for _, m := range modifies {
		for _, path := range sortedAttributePaths(m.Before, m.After) {
			fmt.Fprintf(out, "%s: %s: %s -> %s\n", m.Target, path, rawOrAbsent(m.Before[path]), rawOrAbsent(m.After[path]))
		}
	}
}

// sortedAttributePaths returns the union of before/after's dot-paths,
// sorted -- Modification.Before/After are independently populated maps
// (core/state.go's diffObjects: a path may legitimately appear in only one
// of the two, e.g. an attribute that was added or removed entirely), so
// neither map alone is guaranteed to name every changed path, and Go map
// iteration order is never relied on for user-facing output here either.
func sortedAttributePaths(before, after map[string]json.RawMessage) []string {
	seen := make(map[string]struct{}, len(before)+len(after))
	for k := range before {
		seen[k] = struct{}{}
	}
	for k := range after {
		seen[k] = struct{}{}
	}
	paths := make([]string, 0, len(seen))
	for k := range seen {
		paths = append(paths, k)
	}
	sort.Strings(paths)
	return paths
}

// rawOrAbsent renders a Modification.Before/After entry for display,
// distinguishing "absent" (attribute didn't exist on this side) from an
// actual JSON value. A $redacted value (UBI-23, ubiquex-knowledge/records/retired/architecture.md --
// Secrets) renders as "(redacted)" rather than its raw JSON -- the salted
// hash isn't secret material itself, but it has no business appearing
// inline next to a human-readable attribute name either. Always compacted
// (UBI-61): a proposal round-tripped through a saved plan file
// (.ubx/plans/<hash>.json, itself written pretty-printed for human
// readability on disk) would otherwise carry that same indentation as
// literal bytes into this one-line rendering, making `ubx ship`'s receipt
// for a plan-store hash look different from `ubx plan`'s own receipt for
// identical content -- one visual language, not two by accident.
func rawOrAbsent(raw json.RawMessage) string {
	if raw == nil {
		return "(absent)"
	}
	if core.IsRedactedValue(raw) {
		return "(redacted)"
	}
	var v any
	if json.Unmarshal(raw, &v) == nil {
		if name, ok := core.SecretName(v); ok {
			return "$secret:" + name
		}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
