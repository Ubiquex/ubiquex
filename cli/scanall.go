package cli

import (
	"context"
	"fmt"
	"io"
	"os"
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
	Out         string // the file for the proposal, or ""
	Ledger      *core.Ledger
	Config      *Config
	Timeout     time.Duration
}

// runScanAll is UBI-18's bulk onboarding: parses a Terraform state file
// once (a border-crossing artifact, never depended on again), then reuses
// the exact same core.RunScan/core.GenerateProposal pipeline a single
// `ubx scan` invocation already runs, once per resource the state file
// names. State provides identity (how to look a resource up), never
// truth: the observed state that is recorded still comes from a live
// ReadResource call. One proposal adopts all that it finds (adoptions).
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

	ledger := opts.Ledger
	salt, err := ledger.Salt()
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	// Every provider is started now, since most of the walk needs them.
	readers, err := newStackReaders(opts.Config, salt, newStackSecrets(opts.Config, envSecrets{}), nil)
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}
	defer readers.Close()
	if err := readers.learnTypes(ctx); err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}

	batch, err := newAdoptions(out, ledger)
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %w", err)}
	}
	seen := map[core.Address]bool{}

	for _, r := range resources {
		name := r.Name
		if r.Module != "" {
			name = r.Module + "." + name
		}
		addr := core.Address{Stack: stack, Type: r.Type, Name: name}

		if seen[addr] {
			batch.skip(addr, "duplicate address", "duplicate address (another state entry already produced this exact address)")
			continue
		}
		seen[addr] = true

		lookup, err := stateimport.BuildLookup(r.Type, r.Attributes)
		if err != nil {
			batch.skip(addr, "no identity in state", err.Error())
			continue
		}

		prov, err := readers.forResource(ctx, addr, nil)
		if err != nil {
			batch.skip(addr, "provider read failed", err.Error())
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
			batch.skip(addr, "provider read failed", err.Error())
			continue
		}
		if res.Outcome != core.ScanNew {
			batch.skip(addr, "already known to the ledger", "already known to the ledger")
			continue
		}

		proposal, err := core.GenerateProposal(ledger, stack, res)
		if err != nil {
			batch.skip(addr, "proposal generation failed", err.Error())
			continue
		}
		note := ""
		if r.Module != "" {
			note = fmt.Sprintf(" (from module %s)", r.Module)
		}
		if err := batch.add(addr, proposal, res.Observed, note); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: %s: %w", addr, err)}
		}
	}
	return batch.write("scan --all", opts.Out)
}
