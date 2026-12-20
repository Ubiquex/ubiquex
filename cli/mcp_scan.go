package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// recordedProvider is the provider the ledger recorded for addr's live
// resource, or nil if none is recorded (an adoption, or a resource the
// ledger does not track).
func recordedProvider(ledger *core.Ledger, addr core.Address) (*core.ProviderRef, error) {
	fleet, err := ledger.Fleet(addr.Stack)
	if err != nil {
		return nil, err
	}
	for _, e := range fleet {
		if e.Address == addr {
			return e.Provider, nil
		}
	}
	return nil, nil
}

// scanJSONOptions is computeScanJSON's input -- mirrors `ubx scan`'s own
// single-resource flags (UBI-25, ubiquex-knowledge/records/retired/architecture.md -- MCP server).
// Deliberately excludes --all (bulk onboarding) -- "boundary by
// omission." Excludes the provider flags too: the provider comes from
// Config, never from the call (stackReaders, UBI-328).
type scanJSONOptions struct {
	Config        *Config
	Stack         string
	ResourceType  string
	ResourceName  string
	Lookup        string
	LedgerDir     string
	Timeout       time.Duration
	NoAttribution bool
	Propose       string // "adopt" | "revert" | "both"; defaults to "adopt"
	K8sAudit      K8sAuditConfig
}

// computeScanJSON is the `ubx_scan` MCP tool's own "read live state,
// compare, propose" logic. It produces the exact same *scanJSON shape
// `ubx scan --json` does, but is no longer literally shared code with
// it -- `cli/scan.go`'s own RunE grew its own [ledger]-aware open
// (openLedgerForStack, UBI-32) independently, and this function is the
// one place left that still needed the identical fix; a stale version of
// this comment claimed the two were still one shared implementation,
// which stopped being true the moment that happened and was never
// corrected until now. Read-only: it never calls core.Accept. err is
// non-nil only for a genuine failure (bad --propose, provider
// acquisition/launch failed, the read itself failed); a classification
// of "new"/"drifted"/"unchanged" is always a successful result, never an
// error, matching how a CLI --json caller already sees scan outcomes (the
// exit-code-1-for-a-finding convention has no equivalent concept here).
func computeScanJSON(ctx context.Context, opts scanJSONOptions) (*scanJSON, error) {
	propose := opts.Propose
	if propose == "" {
		propose = "adopt"
	}
	switch propose {
	case "adopt", "revert", "both":
	default:
		return nil, fmt.Errorf("scan: propose must be \"adopt\", \"revert\", or \"both\", got %q", propose)
	}

	addr := core.Address{Stack: opts.Stack, Type: opts.ResourceType, Name: opts.ResourceName}

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ledger, closeLedger, err := openLedgerForStack(ctx, opts.LedgerDir, opts.Stack, opts.Config)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	defer closeLedger()

	// The provider is resolved before the salt is read: a stack with no
	// provider configured is refused without writing anything.
	if err := requireStackProvider(opts.Config); err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	salt, err := ledger.Salt()
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	readers, err := newStackReaders(opts.Config, salt)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	defer readers.Close()
	recorded, err := recordedProvider(ledger, addr)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	prov, err := readers.forResource(ctx, addr, recorded)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", addr, err)
	}
	res, err := core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
		Address:          addr,
		ProviderConfig:   prov.Config,
		CurrentState:     json.RawMessage(opts.Lookup),
		ProviderChecksum: prov.Checksum,
		ProviderSource:   prov.Source,
	})
	if err != nil {
		return nil, err
	}

	if res.Outcome == core.ScanUnchanged {
		return &scanJSON{
			Format:       jsonFormatVersion,
			Address:      addressToJSON(addr),
			Outcome:      "unchanged",
			ObservedHash: res.ObservedHash,
		}, nil
	}

	var proposals []*core.Proposal
	switch {
	case res.Outcome == core.ScanNew:
		p, err := core.GenerateProposal(ledger, opts.Stack, res)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	case propose == "adopt":
		p, err := core.GenerateProposal(ledger, opts.Stack, res)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	case propose == "revert":
		p, err := core.GenerateRevertProposal(ledger, opts.Stack, res)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{p}
	default: // both
		adopt, err := core.GenerateProposal(ledger, opts.Stack, res)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		revert, err := core.GenerateRevertProposal(ledger, opts.Stack, res)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", addr, err)
		}
		proposals = []*core.Proposal{adopt, revert}
	}

	// CloudTrail/audit-k8s attribution is drift_adopt-specific (ubiquex-knowledge/docs/engine/schema.md),
	// same as the CLI's own scan path -- apply it to whichever generated
	// proposal is the drift_adopt, if any.
	var adoptProposal *core.Proposal
	for _, p := range proposals {
		if p.Kind == core.KindDriftAdopt {
			adoptProposal = p
		}
	}
	if adoptProposal != nil && !opts.NoAttribution {
		attributeDrift(ctx, ledger, addr, res, adoptProposal, prov.Config, prov.Source, opts.K8sAudit)
	}

	kindLabel := "new"
	if res.Outcome == core.ScanDrifted {
		kindLabel = "drifted"
	}
	return &scanJSON{
		Format:       jsonFormatVersion,
		Address:      addressToJSON(addr),
		Outcome:      kindLabel,
		ObservedHash: res.ObservedHash,
		Proposals:    proposals,
	}, nil
}
