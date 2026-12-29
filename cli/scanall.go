package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/stateimport"
)

// scanAllOptions is ubx scan --all's flag surface, gathered into one
// struct since runScanAll (unlike the single-resource path) has its own
// distinct set of required/optional flags -- see ubiquex-knowledge/records/retired/architecture.md's
// "Bulk onboarding" section for the full design this implements.
//
// Every resource gets its provider by its type (resolver.InferProvider), since
// one from a tfstate file has no history in the ledger that names one.
type scanAllOptions struct {
	TFStatePath string
	Stack       string
	Propose     string
	OutDir      string
	Ledger      *core.Ledger
	Config      *Config
	Timeout     time.Duration
}

// runScanAll is UBI-18's bulk onboarding: parses a Terraform state file
// once (a border-crossing artifact, never depended on again), then reuses
// the exact same core.RunScan/core.GenerateProposal pipeline a single
// `ubx scan` invocation already runs, once per resource the state file
// names. State provides identity (how to look a resource up), never
// truth -- every proposal's recorded observed state still comes from a
// live ReadResource call.
func runScanAll(ctx context.Context, out io.Writer, opts scanAllOptions) error {
	if opts.Propose != "adopt" {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: --propose must be \"adopt\" -- bulk onboarding only ever generates " +
			"adoption proposals (a resource being onboarded for the first time has nothing to revert to)")}
	}

	data, err := os.ReadFile(opts.TFStatePath)
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: read state file: %w", err)}
	}
	resources, err := stateimport.Parse(data)
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	stack := opts.Stack

	if opts.OutDir != "" {
		if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
		}
	}

	ledger := opts.Ledger
	salt, err := ledger.Salt()
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	// Every provider is started now, since most of the walk needs them.
	readers, err := newStackReaders(opts.Config, salt, newStackSecrets(opts.Config, envSecrets{}))
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}
	defer readers.Close()
	if err := readers.learnTypes(ctx); err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	// core.GenerateProposal sets each proposal's Parent from the ledger's
	// real on-disk head, which never moves during this walk -- nothing
	// gets accepted here, only proposal files get written. Left alone,
	// every one of N generated proposals would carry the exact same
	// (real) parent, valid for only the first of them to ever be
	// accepted. Since a proposal's hash is a pure function of its content
	// (Parent included, Acceptance/ID/Status excluded -- ubiquex-knowledge/docs/engine/schema.md),
	// nextParent tracks what the head *will* be after accepting every
	// proposal generated so far, in this same order, forming a real,
	// sequentially-acceptable chain the moment the batch is written --
	// not something the operator has to reorder or fix up by hand.
	nextParent, err := ledger.Head()
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	skipped := map[string]int{}
	seen := map[core.Address]bool{}
	adopted := 0
	redactedAttrs := 0

	for _, r := range resources {
		name := r.Name
		if r.Module != "" {
			name = r.Module + "." + name
		}
		addr := core.Address{Stack: stack, Type: r.Type, Name: name}

		if seen[addr] {
			skipped["duplicate address"]++
			fmt.Fprintf(out, "skipped: %s -- duplicate address (another state entry already produced this exact address)\n", addr)
			continue
		}
		seen[addr] = true

		lookup, err := stateimport.BuildLookup(r.Type, r.Attributes)
		if err != nil {
			skipped["no identity in state"]++
			fmt.Fprintf(out, "skipped: %s -- %v\n", addr, err)
			continue
		}

		prov, err := readers.forResource(ctx, addr, nil)
		if err != nil {
			skipped["provider read failed"]++
			fmt.Fprintf(out, "skipped: %s -- %v\n", addr, err)
			continue
		}

		res, err := core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
			Address:        addr,
			ProviderConfig: prov.Config,
			CurrentState:   lookup,
			ProviderSource: prov.Source,
			Through:        prov.Through,
		})
		if err != nil {
			skipped["provider read failed"]++
			fmt.Fprintf(out, "skipped: %s -- %v\n", addr, err)
			continue
		}
		if res.Outcome != core.ScanNew {
			skipped["already known to the ledger"]++
			fmt.Fprintf(out, "skipped: %s -- already known to the ledger\n", addr)
			continue
		}

		proposal, err := core.GenerateProposal(ledger, stack, res)
		if err != nil {
			skipped["proposal generation failed"]++
			fmt.Fprintf(out, "skipped: %s -- %v\n", addr, err)
			continue
		}
		if r.Module != "" {
			proposal.Intent.Summary += fmt.Sprintf(" (from module %s)", r.Module)
		}
		proposal.Parent = nextParent

		hash, err := core.Hash(proposal)
		if err != nil {
			skipped["proposal generation failed"]++
			fmt.Fprintf(out, "skipped: %s -- %v\n", addr, err)
			continue
		}
		nextParent = hash

		b, err := json.MarshalIndent(proposal, "", "  ")
		if err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: marshal proposal for %s: %w", addr, err)}
		}

		adopted++
		redactedAttrs += core.CountRedacted(res.Observed)
		if opts.OutDir == "" {
			fmt.Fprintf(out, "adopted: %s\n%s\n", addr, string(b))
			continue
		}
		outPath := filepath.Join(opts.OutDir, addressFilename(addr)+".json")
		if err := os.WriteFile(outPath, b, 0o644); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: write %s: %w", outPath, err)}
		}
		fmt.Fprintf(out, "adopted: %s -> %s\n", addr, outPath)
	}

	totalSkipped := 0
	for _, n := range skipped {
		totalSkipped += n
	}
	fmt.Fprintf(out, "%d adopted, %d skipped, %d attribute(s) redacted\n", adopted, totalSkipped, redactedAttrs)
	printSkipSummary(out, skipped)
	if totalSkipped > 0 {
		// Skips are a normal, working-as-designed outcome of a bulk walk (a
		// resource with no identity in state, a duplicate address, ...) --
		// an actionable finding for the operator to look at, not a failed
		// walk (UBI-20 exit-code contract).
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("scan --all: %d resource(s) skipped (see above)", totalSkipped)}
	}
	return nil
}

// printSkipSummary prints one line per skip reason, sorted for
// deterministic output -- ubiquex-knowledge/records/retired/architecture.md: "recorded with its
// address and reason in a skipped-summary."
func printSkipSummary(out io.Writer, skipped map[string]int) {
	if len(skipped) == 0 {
		return
	}
	reasons := make([]string, 0, len(skipped))
	for reason := range skipped {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	fmt.Fprintln(out, "--- skipped ---")
	for _, reason := range reasons {
		fmt.Fprintf(out, "%s: %d\n", reason, skipped[reason])
	}
}

// addressFilename renders addr as a filesystem-safe filename: anything
// that isn't alphanumeric, '.', '_', or '-' becomes '_' -- a for_each
// index key can contain arbitrary characters.
func addressFilename(addr core.Address) string {
	s := addr.String()
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}
