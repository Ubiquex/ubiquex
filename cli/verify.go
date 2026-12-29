package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// newVerifyCmd is UBI-38, the auditor's command: independent full-chain
// verification, one command, offline. The product's own claim is
// "independently verifiable" -- this makes the claim a demo. It re-checks
// everything checkable without trusting a single already-computed value
// anywhere: every proposal's own content hash against its own id, the approval
// of every entry against what came after it names (UBI-387), the parent-chain
// walk itself (never core.Ledger.Chain's own all-or-nothing error return,
// so one broken link is a reported finding, not a command crash), every
// sealed apply record's own hash and its prior-sealed-attempt chaining,
// every $redacted marker's own inner shape (core.IsRedactedValue only
// ever checked the outer shape).
//
// Read-only, offline, no provider and no credentials. A loopback acceptance (UBI-298) is re-checked offline
// from the ledger alone: its stored render, that render's hash, and a
// fresh render of the proposal. Local acceptance is reported as convenience-tier --
// there is nothing to independently re-derive it against, and reporting
// it as "verified" would be exactly the kind of rounding-up this command
// exists to refuse.
//
// Exit codes (UBI-20): 0 everything checks out; 1 a real finding (a
// broken hash, a chain break, a failed acceptance re-check); 2 a genuine
// error (corrupt head, an unreadable store). An inconclusive acceptance
// check is reported honestly and never rounds up to either 1 or 2 --
// "couldn't check" and "checked and found a problem" are not the same
// claim.
func newVerifyCmd() *cobra.Command {
	var (
		ledgerFlag string
		jsonOut    bool
	)

	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Independently re-verify the ledger's own chain integrity, offline",
		Long: `Check a ledger from its own files, offline: that no entry was changed since it was
written, that no approval was changed since something came after it or was
applied on it, and that the approval page still shows what it showed then.

The ledger alone can't show that somebody changed it and then computed
everything after the change again, but its newest id is another one then, so a
copy of that id kept somewhere else covers every approval before it.

Exit codes: 0 if all of it checks out, 1 if something does not, 2 if the ledger
could not be read.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, ledger, closeLedger, err := openLedger(cmd, ledgerFlag)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("verify: %w", err)}
			}
			defer closeLedger()

			result, err := core.VerifyChain(ledger)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("verify: %w", err)}
			}

			warnRecordedInClear(cmd.ErrOrStderr(), ledger)

			out := cmd.OutOrStdout()
			worst := 0
			if !result.ChainIntact {
				worst = 1
			}

			var checks []acceptanceCheckJSON
			derived, convenience, inconclusive := 0, 0, 0
			for _, p := range result.Proposals {
				if p.Acceptance == nil {
					continue
				}
				entry, err := checkAcceptance(ledger, p)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("verify: %w", err)}
				}
				switch {
				case entry.Inconclusive:
					inconclusive++
				case entry.Method == core.MethodLocal:
					convenience++
				case entry.Method == core.MethodLoopback:
					derived++
				}
				if entry.failed() {
					worst = 1
				}
				checks = append(checks, entry)
			}

			if jsonOut {
				payload := verifyJSON{
					Format:           jsonFormatVersion,
					ProposalsChecked: result.ProposalsChecked,
					ChainIntact:      result.ChainIntact,
					Findings:         chainFindingsToJSON(result.Findings),
					Acceptance: verifyAcceptanceSummaryJSON{
						Derived:      derived,
						Convenience:  convenience,
						Inconclusive: inconclusive,
						Uncovered:    result.UncoveredApproval,
						Checks:       checks,
					},
				}
				if err := writeJSON(out, payload); err != nil {
					return &ExitCodeError{Code: 2, Err: err}
				}
			} else {
				renderVerifyHuman(out, result, checks, derived, convenience, inconclusive)
			}

			if worst == 0 {
				return nil
			}
			return &ExitCodeError{Code: worst, Err: fmt.Errorf("verify: %d chain finding(s), %d acceptance re-derivation(s) failed -- see above", len(result.Findings), countFailedAcceptance(checks))}
		},
	}

	addLedgerFlag(cmd, &ledgerFlag)
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit one JSON document instead of human text")
	return cmd
}

func renderVerifyHuman(out io.Writer, result *core.VerifyResult, checks []acceptanceCheckJSON, derived, convenience, inconclusive int) {
	fmt.Fprintf(out, "verify: %d proposal(s) checked\n", result.ProposalsChecked)
	for _, f := range result.Findings {
		fmt.Fprintf(out, "  %s: %s -- %s\n", f.ProposalID, f.Kind, f.Detail)
	}
	if result.ChainIntact {
		fmt.Fprintln(out, "chain: intact")
	} else {
		fmt.Fprintf(out, "chain: BROKEN (%d finding(s), see above)\n", len(result.Findings))
	}

	fmt.Fprintf(out, "acceptance: %d re-derived, %d convenience-tier (local), %d inconclusive", derived, convenience, inconclusive)
	fmt.Fprintln(out)
	for _, c := range checks {
		if c.OK && c.Method == core.MethodLoopback {
			// A passing loopback check is printed, unlike other passes,
			// because what it proves is narrower than "verified" suggests.
			fmt.Fprintf(out, "  %s (loopback): VERIFIED -- %s\n", c.ProposalID, c.Note)
			continue
		}
		if c.OK {
			continue
		}
		status := "INCONCLUSIVE"
		if !c.Inconclusive {
			status = "FAILED"
		}
		fmt.Fprintf(out, "  %s (%s): %s -- %s\n", c.ProposalID, c.Method, status, c.Note)
	}
	if id := result.UncoveredApproval; id != "" {
		fmt.Fprintf(out, "Nothing covers the approval of the newest entry, %s, yet. Until something comes after it or it is applied, verify can't say whether that approval was changed.\n", id)
	}
}

func countFailedAcceptance(checks []acceptanceCheckJSON) int {
	n := 0
	for _, c := range checks {
		if c.failed() {
			n++
		}
	}
	return n
}

// checkAcceptance re-checks one proposal's acceptance from the ledger
// alone. It is the whole of what `ubx verify` decides about an acceptance,
// and the served why tool calls it for each record it returns (UBI-307),
// so the two cannot come to different conclusions about the same entry.
// p must carry an acceptance. err is a failure to read the ledger, never a
// finding: a failed check is an entry with OK false.
func checkAcceptance(ledger *core.Ledger, p *core.Proposal) (acceptanceCheckJSON, error) {
	if says := p.Acceptance.NotAsWritten(); says != "" {
		return acceptanceCheckJSON{ProposalID: p.ID, Method: p.Acceptance.Method, Note: says}, nil
	}
	switch p.Acceptance.Method {
	case core.MethodLocal:
		return acceptanceCheckJSON{
			ProposalID: p.ID, Method: core.MethodLocal, OK: true,
			Note: "convenience-tier acceptance -- nothing to independently re-derive it against",
		}, nil
	case core.MethodLoopback:
		// UBI-298: re-checked from the ledger alone -- the stored
		// render, its hash, and a fresh render of the proposal.
		lc, err := core.VerifyLoopbackAcceptance(ledger, p)
		if err != nil {
			return acceptanceCheckJSON{}, err
		}
		entry := acceptanceCheckJSON{
			ProposalID: p.ID, Method: core.MethodLoopback,
			Outcome: lc.Outcome, Note: lc.Detail,
		}
		switch {
		case lc.Inconclusive():
			entry.Inconclusive = true
		case lc.Failed():
		default:
			entry.OK = true
		}
		return entry, nil
	default:
		return acceptanceCheckJSON{
			ProposalID: p.ID, Method: string(p.Acceptance.Method),
			Note: "unrecognized acceptance method -- not re-verified",
		}, nil
	}
}

// failed reports whether the check was made and did not hold.
func (c acceptanceCheckJSON) failed() bool { return !c.OK && !c.Inconclusive }

// exitCodeOf extracts an *ExitCodeError's own Code, defaulting to 2 for
// any other non-nil error (a tool failure this command didn't anticipate
// is still an error, never silently treated as a mere finding) and 0 for
// nil.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ec *ExitCodeError
	if errors.As(err, &ec) {
		return ec.Code
	}
	return 2
}

// verifyJSON is `ubx verify --json`'s own top-level document (UBI-20
// workstream 2, UBI-38).
type verifyJSON struct {
	Format           int                         `json:"format"`
	ProposalsChecked int                         `json:"proposals_checked"`
	ChainIntact      bool                        `json:"chain_intact"`
	Findings         []chainFindingJSON          `json:"findings,omitempty"`
	Acceptance       verifyAcceptanceSummaryJSON `json:"acceptance"`
}

type chainFindingJSON struct {
	ProposalID string `json:"proposal_id"`
	Kind       string `json:"kind"`
	Detail     string `json:"detail"`
}

func chainFindingsToJSON(findings []core.ChainFinding) []chainFindingJSON {
	out := make([]chainFindingJSON, 0, len(findings))
	for _, f := range findings {
		out = append(out, chainFindingJSON{ProposalID: f.ProposalID, Kind: f.Kind, Detail: f.Detail})
	}
	return out
}

type verifyAcceptanceSummaryJSON struct {
	Derived      int `json:"derived"`
	Convenience  int `json:"convenience_tier"`
	Inconclusive int `json:"inconclusive"`
	// Uncovered is the id of the newest entry if nothing covers its approval yet
	// (core.VerifyResult.UncoveredApproval).
	Uncovered string                `json:"uncovered,omitempty"`
	Checks    []acceptanceCheckJSON `json:"checks,omitempty"`
}

type acceptanceCheckJSON struct {
	ProposalID   string `json:"proposal_id"`
	Method       string `json:"method"`
	OK           bool   `json:"ok"`
	Inconclusive bool   `json:"inconclusive,omitempty"`
	// Outcome is set for method "loopback" only (UBI-298): one of
	// verified, no_rendered_hash, rendered_missing,
	// rendered_hash_mismatch, rerender_differs, renderer_version_changed
	// (core's Loopback* constants), so a script can tell the failures
	// apart without parsing Note. Additive under format 1.
	Outcome string `json:"outcome,omitempty"`
	Note    string `json:"note,omitempty"`
}
