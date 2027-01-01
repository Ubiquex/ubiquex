package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// runScanFleet is UBI-49 residual round 1's "fleet-scoped --propose":
// `ubx scan --propose <mode>` (without --propose it is scanLook, UBI-375)
// with a stack resolved
// but no --type/--name walks every address the stack's own ledger already
// tracks (core.Ledger.Fleet,
// ubiquex-knowledge/records/retired/architecture.md — Fleet status) instead of demanding a
// human name each tracked resource individually. Only ever reads
// addresses Fleet already knows about, so ScanNew never legitimately
// occurs here -- --discover (a different verb entirely) is still the only
// way to find a resource nothing has recorded yet.
//
// --json/--out/--out-dir are single-resource-only concerns (validated by
// the caller before ever reaching here) -- a fleet walk's own output is N
// independent cards, not one document.

func runScanFleet(ctx context.Context, out io.Writer, st *styler, ledger *core.Ledger, at ledgerPlace, stack, propose string, noAttribution bool, cfg *Config) error {
	fleet, err := ledger.Fleet()
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan stack %s: %w", stack, err)}
	}
	if len(fleet) == 0 {
		noteNothingToScan(out, stack)
		return nil
	}

	salt, err := ledger.Salt()
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan stack %s: %w", stack, err)}
	}

	var driftedCount, notFoundCount, unreadableCount, proposalCount int
	unreadable := func(addr core.Address, reason string) {
		unreadableCount++
		fmt.Fprintf(out, "unreadable: %s: %s\n", addr, reason)
	}
	readers, err := newStackReaders(cfg, salt, newStackSecrets(cfg, envSecrets{}), nil)
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan stack %s: %w", stack, err)}
	}
	defer readers.Close()

	for _, e := range fleet {
		if len(e.Lookup) == 0 {
			unreadable(e.Address, "no lookup key recorded for this resource (authored before the resolution.inputs lookup amendment, or never had one)")
			continue
		}
		prov, err := readers.forRecorded(ctx, e.Address, e.Provider)
		if err != nil {
			unreadable(e.Address, fmt.Sprintf("provider unavailable: %v", err))
			continue
		}
		res, err := core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
			Address:        e.Address,
			ProviderConfig: prov.Config,
			CurrentState:   e.Lookup,
			ProviderSource: prov.Source,
			Through:        prov.Through,
		})
		if gone := notThere(err, e.Address, true); gone != "" {
			notFoundCount++
			_, _ = fmt.Fprintf(out, "not found: %s: %s\n", e.Address, gone)
			continue
		}
		if err != nil {
			unreadable(e.Address, err.Error())
			continue
		}
		noteNotKnown(out, e.Address, res.NotKnown)
		noteServerSet(out, e.Address, res.ServerSet)
		if res.Outcome != core.ScanDrifted {
			// ScanUnchanged: clean, nothing to do. ScanNew: shouldn't
			// happen (Fleet only ever returns addresses it already
			// tracks), but never treated as a hard stop if it somehow
			// does -- this is only defensive.
			continue
		}
		driftedCount++
		if prov.RecordedVersion != "" {
			fmt.Fprintf(out, "%s: %s\n", e.Address, readThroughNote(prov.Through.Version, prov.RecordedVersion))
		}
		hashes, _, err := generateProposeSaveAndRender(ctx, out, st, ledger, at, stack, e.Address, res, propose, noAttribution, cfg.K8sAudit, prov, declaredSource(cfg, prov.Source))
		if err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan stack %s: %w", stack, err)}
		}
		proposalCount += len(hashes)
	}

	// UBI-76: blank line before, bold throughout, whole line green (affirmative-success,
	// matching ubx init) only for the fully-clean case, yellow/red
	// per-count otherwise.
	fmt.Fprintln(out)
	switch {
	case notFoundCount+unreadableCount > 0:
		var counts, says []string
		for _, c := range []struct {
			n    int
			what string
		}{{notFoundCount, "not found"}, {unreadableCount, "unreadable"}} {
			if c.n > 0 {
				counts = append(counts, st.Red(fmt.Sprintf("%d %s", c.n, c.what)))
				says = append(says, c.what)
			}
		}
		fmt.Fprintln(out, st.forceBold(fmt.Sprintf("%d resource(s) scanned, %s, %d proposal(s) saved, %s",
			len(fleet), st.Yellow(fmt.Sprintf("%d drifted", driftedCount)), proposalCount, strings.Join(counts, ", "))))
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan stack %s: %d resource(s) %s (see above)", stack, notFoundCount+unreadableCount, strings.Join(says, " or "))}
	case driftedCount > 0:
		fmt.Fprintln(out, st.forceBold(fmt.Sprintf("%d resource(s) scanned, %s, %d proposal(s) saved",
			len(fleet), st.Yellow(fmt.Sprintf("%d drifted", driftedCount)), proposalCount)))
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("scan stack %s: %d resource(s) drifted, %q proposal(s) generated (see above)", stack, driftedCount, propose)}
	default:
		fmt.Fprintln(out, st.GreenBold(fmt.Sprintf("no drift: all %d resource(s) in stack %s match the ledger", len(fleet), stack)))
		return nil
	}
}

// generateProposeSaveAndRender is the propose-mode proposal generation,
// drift_adopt attribution, plan-store save, and card rendering shared by
// both single-resource and fleet-scoped scan (UBI-49 residual round 1) --
// everything downstream of "a real ScanResult was found" that doesn't
// depend on --json/--out, which stay single-resource-only
// concerns their own caller (newScanCmd's RunE) still handles alone --
// jsonOut short-circuits before ever rendering a card at all, and --out
// only ever makes sense for a single generated proposal.
func generateProposeSaveAndRender(ctx context.Context, out io.Writer, st *styler, ledger *core.Ledger, at ledgerPlace, stack string, addr core.Address, res *core.ScanResult, propose string, noAttribution bool, k8sAudit core.K8sAudit, prov *stackProvider, source string) ([]string, *core.Proposal, error) {
	var proposals []*core.Proposal
	switch {
	case res.Outcome == core.ScanNew:
		// --propose has no effect on a never-seen-before resource --
		// there's nothing recorded yet to revert to, so adoption is the
		// only valid resolution regardless of the flag's value.
		p, err := core.GenerateProposal(ledger, stack, res)
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	case propose == "adopt":
		p, err := core.GenerateProposal(ledger, stack, res)
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	case propose == "revert":
		p, err := proposeRevert(ctx, ledger, stack, prov.Reader, prov.Source, res)
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	default: // both
		adopt, err := core.GenerateProposal(ledger, stack, res)
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{adopt}
		revert, err := proposeRevert(ctx, ledger, stack, prov.Reader, prov.Source, res)
		switch {
		case cannotRevert(err):
			fmt.Fprintf(out, "scan %s: no revert was proposed: %v\n", addr, err)
		case err != nil:
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		default:
			proposals = append(proposals, revert)
		}
	}

	// CloudTrail attribution is drift_adopt-specific (ubiquex-knowledge/docs/engine/schema.md:
	// attribution sources attach to drift_adopt proposals only) --
	// applied to whichever generated proposal is the drift_adopt, if any.
	var adoptProposal *core.Proposal
	for _, p := range proposals {
		if p.Kind == core.KindDriftAdopt {
			adoptProposal = p
		}
	}
	if adoptProposal != nil && !noAttribution && res.StateMissing == "" {
		attributeDrift(ctx, ledger, addr, res, adoptProposal, prov.Config, source, k8sAudit)
	}

	kindLabel := "new"
	if res.Outcome == core.ScanDrifted {
		kindLabel = "drifted"
	}
	header := st.Yellow("Drift found")
	if kindLabel == "new" {
		header = st.Green("New resource found")
	}
	fmt.Fprintf(out, "%s  %s\n\n", header, addr)
	if res.StateMissing != "" {
		fmt.Fprintf(out, "%s\n\n", neverRecorded(addr, res.StateMissing))
	}
	if len(res.Another) > 0 {
		_, _ = fmt.Fprintf(out, "%s\n\n", core.AnotherThing(addr, res.Another))
	}

	hashes := make([]string, 0, len(proposals))
	needsConfirm := false
	for _, p := range proposals {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: marshal proposal: %w", addr, err)
		}
		hash, err := core.Hash(p)
		if err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		if _, err := writePlanFile(at, hash, b); err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		hashes = append(hashes, hash)
		if p.BlastRadius.Destroys > 0 {
			needsConfirm = true
		}
		renderScanCard(out, st, p, hash)
	}
	fmt.Fprintf(out, "\n  saved to plan store            next: %s\n\n", nextShipHint(hashes, needsConfirm))
	return hashes, adoptProposal, nil
}

// readThroughNote says that what a scan found can come from the version of the
// provider that it was read with.
func readThroughNote(read, recorded string) string {
	return fmt.Sprintf("read through version %s of the provider. The ledger recorded %s, and the difference can come from that", read, recorded)
}
