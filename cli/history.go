package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// newHistoryCmd is UBI-227's read-only half: a stack's own real ledger
// history, newest head first (matching "ubx why <address>"'s own chain-
// view ordering, and git log's own convention) -- each real accepted
// head, its kind, a short summary of what actually changed, when it was
// resolved, and who accepted it. Never a "finding" the way "ubx status
// --drift"/"ubx verify" produce one: 0 on any successful listing,
// including an empty one, 2 on a genuine error, matching every other
// read-only projection command's own UBI-20 exit-code contract.
//
// Deliberately narrower than "ubx why": this is an overview across the
// whole chain, not the full per-attribute diff/acceptance/apply-history
// detail "ubx why <id>" already renders for one proposal at a time --
// naming a real head from this list is exactly what "ubx restore <head>"
// and "ubx why <head>" both need next.
func newHistoryCmd() *cobra.Command {
	var (
		ledgerDir  string
		stack      string
		jsonOut    bool
		fullHashes bool
	)

	cmd := &cobra.Command{
		Use:           "history",
		Short:         "List a stack's own real ledger history, newest head first",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := LoadConfig(cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("history: %w", err)}
			}
			applyStackDefault(cmd, &stack, cfg)

			ledger, closeLedger, err := openLedgerForStack(cmd.Context(), ledgerDir, stack, cfg)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("history: %w", err)}
			}
			defer closeLedger()

			chain, err := ledger.Chain()
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("history: %w", err)}
			}

			out := cmd.OutOrStdout()
			if jsonOut {
				return writeJSON(out, historyToJSON(chain))
			}
			st := newStylerFull(cmd, fullHashes)
			renderHistoryHuman(out, st, stack, chain)
			return nil
		},
	}

	cmd.Flags().StringVar(&ledgerDir, "ledger-dir", ".", "root directory containing ledger/ and .ubx/")
	cmd.Flags().StringVar(&stack, "stack", "", "which stack's history to list -- required only when .ubx/config's [ledger] store is a remote store; unused for the default git store")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	cmd.Flags().BoolVar(&fullHashes, "full-hashes", false, "render every hash in full, never truncated")
	return cmd
}

// renderHistoryHuman prints chain newest-first, one line per proposal,
// using the exact same "+N create(s) ~N change(s) -N terminate(s)"
// vocabulary "ubx scan"'s own renderScanCard already established
// (cli/scan.go) rather than inventing a second phrasing for the same
// three counts.
func renderHistoryHuman(out io.Writer, st *styler, stack string, chain []*core.Proposal) {
	if len(chain) == 0 {
		fmt.Fprintln(out, "(empty -- no proposals recorded yet)")
		return
	}
	now := time.Now().UTC()
	fmt.Fprintln(out, readHeader(st, "History", stack,
		fmt.Sprintf("%d proposal%s", len(chain), plural(len(chain)))))
	for i := len(chain) - 1; i >= 0; i-- {
		p := chain[i]
		who := st.Dim("not yet accepted")
		when := relativeTime(p.Resolution.ResolvedAt, now)
		if p.Acceptance != nil {
			who = st.Approver(strings.Join(p.Acceptance.Approvers, ", ")) +
				st.Dim(" via "+methodLabel(p.Acceptance.Method))
			when = relativeTime(p.Acceptance.AcceptedAt, now)
		}
		fmt.Fprintln(out)
		fmt.Fprintln(out, readGroup(st,
			fmt.Sprintf("%s  %s", st.Hash(p.ID), st.Dim(string(p.Kind))),
			deltaCounts(st, p.BlastRadius.Creates, p.BlastRadius.Modifies, p.BlastRadius.Destroys),
			who,
			st.Dim(when)))
		if p.Intent.Summary != "" {
			fmt.Fprintf(out, "    %s\n", p.Intent.Summary)
		}
	}
}

type historyEntryJSON struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
	// Outcome, ApplyFinishedAt, Resources and ResourcesOmitted are what became of
	// it. Like RemovedMethod, only the history MCP tool sets them.
	Outcome          string                `json:"outcome,omitempty"`
	ApplyFinishedAt  string                `json:"apply_finished_at,omitempty"`
	Resources        []historyResourceJSON `json:"resources,omitempty"`
	ResourcesOmitted int                   `json:"resources_omitted,omitempty"`
	// Restored is the proposal that a restore takes the stack back to. Only
	// the history MCP tool sets it.
	Restored    string   `json:"restored,omitempty"`
	ResolvedAt  string   `json:"resolved_at"`
	Creates     int64    `json:"creates"`
	Changes     int64    `json:"changes"`
	Terminates  int64    `json:"terminates"`
	Accepted    bool     `json:"accepted"`
	AcceptedAt  string   `json:"accepted_at,omitempty"`
	AcceptedBy  []string `json:"accepted_by,omitempty"`
	AcceptedVia string   `json:"accepted_via,omitempty"`
	// RemovedMethod marks an AcceptedVia that names a method that no
	// longer exists (pr_merge, pr_review; UBI-300), under the name
	// `ubx verify --json` uses for it. Only the history MCP tool sets it
	// (servedHistory): `ubx history --json` gives the recorded method
	// and nothing more, as it always has.
	RemovedMethod bool `json:"removed_method,omitempty"`
}

// historyResourceJSON is one resource a proposal sets out to change, and
// what became of that.
type historyResourceJSON struct {
	Address string `json:"address"`
	Op      string `json:"op"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

type historyJSON struct {
	Format int `json:"format"`
	// Words explains the outcomes that are not plain on their own. Only the
	// history MCP tool sets it.
	Words   words              `json:"words,omitempty"`
	Entries []historyEntryJSON `json:"entries"`
	// Total is how many proposals the chain holds, which is len(Entries)
	// unless something limited the walk. Truncated says so outright
	// rather than leaving a consumer to compare the two and guess.
	//
	// The CLI never limits: `ubx history` prints the whole chain, so
	// Total == len(Entries) and Truncated is false on every CLI
	// invocation. The history MCP tool does limit, because an
	// unbounded chain dumped into a model's context is a real cost with
	// no ceiling, and a silently short list would read as a complete
	// history.
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
}

// historyToJSON mirrors renderHistoryHuman's own newest-first ordering
// and field selection, structured rather than pre-formatted -- the same
// "human and machine output describe the identical real data, never two
// independently-assembled views" discipline every other --json command
// in this package already holds to.
func historyToJSON(chain []*core.Proposal) historyJSON {
	return historyToJSONLimited(chain, 0)
}

// historyToJSONLimited is historyToJSON with a cap on how many entries
// it emits, newest first. limit <= 0 means no cap, which is what every
// CLI caller passes. Total always counts the whole chain, never the
// emitted subset, so a truncated payload still reports how much history
// exists.
func historyToJSONLimited(chain []*core.Proposal, limit int) historyJSON {
	emit := len(chain)
	if limit > 0 && limit < emit {
		emit = limit
	}
	payload := historyJSON{
		Format:    jsonFormatVersion,
		Entries:   make([]historyEntryJSON, 0, emit),
		Total:     len(chain),
		Truncated: emit < len(chain),
	}
	for i := len(chain) - 1; i >= 0 && len(payload.Entries) < emit; i-- {
		p := chain[i]
		entry := historyEntryJSON{
			ID:         p.ID,
			Kind:       string(p.Kind),
			Summary:    p.Intent.Summary,
			ResolvedAt: p.Resolution.ResolvedAt,
			Creates:    p.BlastRadius.Creates,
			Changes:    p.BlastRadius.Modifies,
			Terminates: p.BlastRadius.Destroys,
		}
		if p.Acceptance != nil {
			entry.Accepted = true
			entry.AcceptedAt = p.Acceptance.AcceptedAt
			entry.AcceptedBy = p.Acceptance.Approvers
			entry.AcceptedVia = p.Acceptance.Method
		}
		payload.Entries = append(payload.Entries, entry)
	}
	return payload
}
