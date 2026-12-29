package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/ubiquex/ubiquex/core"
)

// adoptions collects what scan --all or scan --discover finds and the ledger does
// not have. All of it becomes one proposal: a proposal names the approval of the one
// before it, so nothing can be planned to come after one that nobody has approved
// yet.
type adoptions struct {
	out      io.Writer
	managed  core.ManagedLookups // what the ledger has, and then what this has too
	found    []*core.Proposal    // each adopts one resource
	skipped  map[string]int
	redacted int
}

func newAdoptions(out io.Writer, ledger *core.Ledger) (*adoptions, error) {
	managed, err := ledger.ManagedLookups()
	if err != nil {
		return nil, err
	}
	return &adoptions{out: out, managed: managed, skipped: map[string]int{}}, nil
}

// skip says that addr is not adopted, and why.
func (a *adoptions) skip(addr core.Address, reason, why string) {
	a.skipped[reason]++
	fmt.Fprintf(a.out, "skipped: %s -- %s\n", addr, why)
}

// add takes p, which adopts addr, and note goes next to its address. One that
// ubx accept would refuse is skipped, because it would take the others with it.
func (a *adoptions) add(addr core.Address, p *core.Proposal, observed json.RawMessage, note string) error {
	lookups, err := p.AdoptedLookups()
	if err != nil {
		return err
	}
	for _, l := range lookups {
		if other, ok := a.managed.Other(l); ok {
			a.skip(addr, "the same resource as another address", fmt.Sprintf("it has the lookup of %s, so the two are one resource", other))
			return nil
		}
	}
	for _, l := range lookups {
		a.managed.Add(l)
	}
	a.found = append(a.found, p)
	a.redacted += core.CountRedacted(observed)
	fmt.Fprintf(a.out, "adopted: %s%s\n", addr, note)
	return nil
}

// write writes the proposal to the file outPath, or to a.out if that is "", and sums up.
// what names the command in an error.
func (a *adoptions) write(what, outPath string) error {
	if len(a.found) > 0 {
		p, err := core.JoinAdoptions(a.found)
		if err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: %w", what, err)}
		}
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: marshal proposal: %w", what, err)}
		}
		if outPath == "" {
			fmt.Fprintln(a.out, string(b))
		} else if err := os.WriteFile(outPath, b, 0o644); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: write %s: %w", what, outPath, err)}
		}
	}
	total := 0
	for _, n := range a.skipped {
		total += n
	}
	fmt.Fprintf(a.out, "%d adopted, %d skipped, %d attribute(s) redacted\n", len(a.found), total, a.redacted)
	a.sumUpSkipped()
	if len(a.found) > 0 && outPath != "" {
		fmt.Fprintf(a.out, "One proposal in %s adopts all of them. next: ubx accept %s\n", outPath, shellWord(outPath))
	}
	if total > 0 {
		// Skips are a normal, working-as-designed outcome of a bulk walk (a
		// resource with no identity in state, a duplicate address, ...) --
		// an actionable finding for the operator to look at, not a failed
		// walk (UBI-20 exit-code contract).
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("%s: %d resource(s) skipped (see above)", what, total)}
	}
	return nil
}

// sumUpSkipped prints one line for each reason, sorted.
func (a *adoptions) sumUpSkipped() {
	if len(a.skipped) == 0 {
		return
	}
	reasons := make([]string, 0, len(a.skipped))
	for reason := range a.skipped {
		reasons = append(reasons, reason)
	}
	slices.Sort(reasons)
	fmt.Fprintln(a.out, "--- skipped ---")
	for _, reason := range reasons {
		fmt.Fprintf(a.out, "%s: %d\n", reason, a.skipped[reason])
	}
}
