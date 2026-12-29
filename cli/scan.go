package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/discovery"
	"github.com/ubiquex/ubiquex/provider"
)

func newScanCmd() *cobra.Command {
	var (
		providerPath    string
		source          string
		providerVersion string
		stack           string
		resourceType    string
		resourceName    string
		lookup          string
		providerConfig  string
		ledgerDir       string
		out             string
		timeout         time.Duration
		noAttribution   bool
		propose         string
		all             bool
		tfstatePath     string
		outDir          string
		jsonOut         bool
		discover        bool
		tagFlags        []string
		discoverTypes   []string
		region          string
		limit           int
		yes             bool
		suggestStacks   bool
		stackTag        string
		fullHashes      bool
	)

	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Compare live resources with the ledger, and with --propose make a plan that settles what differs",
		Long: `Reads live infrastructure and compares it with the ledger. With --type and --name it reads one
resource. With a stack alone (--stack, or the one that the ledger or the config names) it reads every resource the ledger
holds for it.

A scan only looks, unless you tell it to propose. It shows each resource that changed outside ubx, with
the values before and after, and saves no plan. --propose adopt makes a plan for each, by which the ledger
records what is there now. --propose revert makes one that puts back what the ledger has, and both makes
the two. The plans go to .ubx/plans, and "ubx ship <hash>" takes one from there.

A resource that the ledger doesn't hold can only be adopted. So --type and --name with a --lookup that
finds one, --discover and --all --tfstate make a proposal without --propose.

For a script, the exit code is the answer:

  0  no drift
  1  something changed outside ubx, or a resource was found that the ledger doesn't have
  2  an error, or a resource that couldn't be read, such as one that was deleted. This wins over 1

--json gives the same as one JSON document, in the form of the scan tool of "ubx mcp".

A resource is read with the version of its provider that the stack pins now. If the ledger recorded
another one, a scan of the stack says so with what it found, because the difference can come from that.

A scan never changes infrastructure, and adds nothing to the ledger. One that only looks can write one
file beside it: if the ledger's files hold the value of a sensitive attribute in clear, the names of such attributes
go to .ubx/sensitive.json, and every command hides the values from then on. Sensitive values are compared
by a fingerprint, which takes the ledger's salt. That is .ubx/salt, and it is not in version control. In a
checkout without it, a scan that only looks says that it doesn't know whether they changed.`,
		// Exit code is a CI contract (UBI-20, docs/exit-codes.mdx): 0 no
		// drift, 1 drift or a new resource was found (an actionable finding,
		// not a failure), 2 error. SilenceUsage/Errors
		// avoid cobra's own usage dump and "Error: ..." doubling ExitCodeError's
		// own message, not cobra's.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Without --propose, a scan of what the ledger holds only looks
			// (UBI-375). What finds new resources can only adopt them.
			looks := !cmd.Flags().Changed("propose")
			if looks {
				propose = "adopt"
			}
			switch propose {
			case "adopt", "revert", "both":
			default:
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan: --propose must be \"adopt\", \"revert\", or \"both\", got %q", propose)}
			}

			if jsonOut && all {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan: --json is only supported for a single-resource scan, not --all")}
			}

			file, err := LoadConfigResolved(cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan: %w", err)}
			}
			// Each kind of scan opens the ledger itself, later.
			imported := ""
			if tfstatePath != "" {
				imported = stackFromStateFilename(tfstatePath)
			}
			cfg, err := goesByIfNamed(cmd, ledgerDir, stack, imported, file)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan: %w", err)}
			}
			applyStackDefault(cmd, &stack, cfg)
			applyProviderDefaults(cmd, &providerPath, &source, &providerVersion, cfg)
			if err := applyProviderConfigDefault(cmd, &providerConfig, cfg); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan: %w", err)}
			}

			if all {
				if cmd.Flags().Changed("type") || cmd.Flags().Changed("name") || cmd.Flags().Changed("lookup") {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all: --type/--name/--lookup describe a single resource " +
						"and aren't relevant to bulk onboarding")}
				}
				if tfstatePath == "" {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --all requires --tfstate")}
				}
				if len(cfg.ThirdpartyProviders) > 0 {
					warnIfLegacyProviderFlagsGiven(cmd, cfg)
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				defer cancel()
				return runScanAll(ctx, cmd.OutOrStdout(), scanAllOptions{
					TFStatePath:     tfstatePath,
					Stack:           stack,
					Propose:         propose,
					OutDir:          outDir,
					LedgerDir:       ledgerDir,
					Config:          cfg,
					ProviderPath:    providerPath,
					Source:          source,
					ProviderVersion: providerVersion,
					ProviderConfig:  providerConfig,
					Providers:       cfg.ThirdpartyProviders,
					ProviderConfigs: cfg.ProviderConfigs,
					Timeout:         timeout,
				})
			}

			if discover {
				if cmd.Flags().Changed("type") || cmd.Flags().Changed("name") || cmd.Flags().Changed("lookup") ||
					all || tfstatePath != "" {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --discover: --type/--name/--lookup/--all/--tfstate describe a " +
						"single resource or tfstate-sourced bulk onboarding and aren't relevant to cloud-side discovery (ubiquex-knowledge/docs/engine/discovery.md)")}
				}
				tags, err := parseTagFlags(tagFlags)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --discover: %w", err)}
				}
				if len(cfg.ThirdpartyProviders) > 0 {
					warnIfLegacyProviderFlagsGiven(cmd, cfg)
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				defer cancel()
				opts := scanDiscoverOptions{
					Tags:            tags,
					Types:           discoverTypes,
					Region:          region,
					Limit:           limit,
					Yes:             yes,
					Stack:           stack,
					OutDir:          outDir,
					LedgerDir:       ledgerDir,
					Config:          cfg,
					ProviderPath:    providerPath,
					Source:          source,
					ProviderVersion: providerVersion,
					ProviderConfig:  providerConfig,
					Providers:       cfg.ThirdpartyProviders,
					ProviderConfigs: cfg.ProviderConfigs,
					Timeout:         timeout,
					NoAttribution:   noAttribution,
				}
				if suggestStacks {
					return runScanSuggestStacks(ctx, cmd.OutOrStdout(), opts, stackTag)
				}
				if stack == "" {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --discover requires --stack (or --suggest-stacks for a read-only grouping preview first)")}
				}
				return runScanDiscover(ctx, cmd.OutOrStdout(), opts)
			}

			if stack == "" {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan requires --stack (or --all --tfstate <path> for bulk onboarding, or --discover for cloud-side discovery) -- pass --stack or set stack=\"...\" in .ubx/config.hcl. A ledger that has the settings of its stack says it itself")}
			}

			look := func(one core.Address, lookup json.RawMessage) scanLook {
				return scanLook{stack: stack, cfg: withProviderFlags(cfg, providerPath, source, providerVersion), providerConfig: providerConfig,
					timeout: timeout, noAttribution: noAttribution, json: jsonOut, one: one, lookup: lookup}
			}

			// UBI-49 residual round 1's "fleet-scoped --propose": neither
			// --type nor --name given means "walk every address this
			// stack's own ledger already tracks" (core.Ledger.Fleet) --
			// not an error. Both
			// given still means the single-resource path below, unchanged;
			// only ONE of the two given is still ambiguous (which one was
			// meant to narrow what?) and stays a hard error.
			if resourceType == "" && resourceName == "" {
				if jsonOut && !looks {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --stack %s: --json with --propose is only supported for a single-resource scan -- pass --type and --name to narrow, or leave --propose out for a report on the whole stack", stack)}
				}
				if out != "" || outDir != "" {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --stack %s: --out/--out-dir are only supported for a single-resource scan (--type and --name) -- a scan of a whole stack saves its plans, if --propose asks for them, in .ubx/plans", stack)}
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				defer cancel()
				ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, stack, cfg)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --stack %s: %w", stack, err)}
				}
				defer closeLedger()
				if len(cfg.ThirdpartyProviders) > 0 {
					warnIfLegacyProviderFlagsGiven(cmd, cfg)
				}
				st := newStylerFull(cmd, fullHashes)
				if looks {
					return look(core.Address{}, nil).run(cmd, st, ledger)
				}
				defer warnRecordedInClear(cmd.ErrOrStderr(), ledger)
				return runScanFleet(ctx, cmd.OutOrStdout(), st, ledger, ledgerDir, stack, propose, noAttribution, cfg, providerPath, source, providerVersion, providerConfig)
			}
			if resourceType == "" || resourceName == "" {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan --stack %s: pass both --type and --name to scan one resource, or neither to scan every resource this stack's ledger already tracks", stack)}
			}
			addr := core.Address{Stack: stack, Type: resourceType, Name: resourceName}

			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()

			ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, stack, cfg)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
			}
			defer closeLedger()

			if looks {
				adopts, err := scanAdopts(ledger, addr, cmd.Flags().Changed("lookup"))
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				if !adopts {
					if out != "" || outDir != "" {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: --out is for a proposal, and without --propose this scan makes none", addr)}
					}
					if hasProviderTable(cfg) {
						warnIfLegacyProviderFlagsGiven(cmd, cfg)
					}
					var given json.RawMessage
					if cmd.Flags().Changed("lookup") {
						given = json.RawMessage(lookup)
					}
					return look(addr, given).run(cmd, newStylerFull(cmd, fullHashes), ledger)
				}
			}

			salt, err := ledger.Salt()
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
			}

			// UBI-49 finding #4: single-resource scan used to resolve a
			// provider ONLY through the legacy singular --provider/--source
			// flags/[provider] config, even on a stack whose real authority
			// is a provider table (the same table --all/--discover/ship/
			// status already honor) -- unreadable there without falling
			// back to flags the stack doesn't otherwise need. When a table
			// is declared, infer which provider owns resourceType instead of
			// taking the legacy path.
			//
			// That fix read [thirdparty_providers] only, and went on reading
			// only it after ccd8b8d3 split the table in two, so a stack
			// declaring nothing but [providers] was invisible to it: the
			// same unfinished migration that left `ubx ship` unable to use a
			// dynamic provider, in a differently-shaped place. ship's half
			// was one condition, because ship already built a pool. This one
			// was structural -- there was no pool here at all, just a single
			// acquire-and-launch, and a dynamic provider is not acquired
			// from a registry, so no condition could have reached it.
			//
			// It now goes through exactly the mechanism the five commands
			// swept by d2d235ac already use: a pool, declaredProvidersForInference
			// to launch each declared provider and read its schema, and
			// resolver.InferProvider to pick the owner. Both kinds of table
			// entry route through pool.Get, which dispatches on the key
			// itself, so neither is a special case here.
			var reader core.StateReader
			var through *core.ProviderRef
			var checksum string

			secrets := newStackSecrets(cfg, envSecrets{})
			if hasProviderTable(cfg) {
				warnIfLegacyProviderFlagsGiven(cmd, cfg)
				pool, perr := newProviderPool(salt, secrets, cfg.ThirdpartyProviders, cfg.Providers, cfg.ProviderConfigs)
				if perr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, perr)}
				}
				defer pool.Close()

				declared, derr := declaredProvidersForInference(ctx, pool, declaredProviders(cfg))
				if derr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, derr)}
				}
				winner, ierr := resolver.InferProvider(declared, resourceType, nil)
				if ierr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, ierr)}
				}

				app, poolConfig, gerr := pool.Get(ctx, winner.Source, winner.Version)
				if gerr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, gerr)}
				}
				// The pool hands back an executor.Applier, and the concrete
				// value behind it is stateReaderAdapter -- the identical
				// struct newStateReader builds, since it implements the read
				// and apply surfaces both. The assertion is the seam between
				// those two views of one object, not a conversion.
				sr, ok := app.(core.StateReader)
				if !ok {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: provider %q cannot read state", addr, winner.Source)}
				}
				reader = sr
				source, through = winner.Source, winner.Ref()
				providerVersion = winner.Version
				providerPath = ""
				if !cmd.Flags().Changed("provider-config") && len(poolConfig) > 0 {
					providerConfig = string(poolConfig)
				}
				// checksum stays empty, matching resolveProviderBinary's own
				// answer for a direct --provider path: nothing was acquired
				// from a registry, so there is no release digest to attribute.
				// Recording a made-up one would be worse than recording none.
			} else {
				path, ck, rerr := resolveProviderBinary(ctx, providerPath, source, providerVersion)
				if rerr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, rerr)}
				}
				client, lerr := provider.Launch(ctx, path, secrets)
				if lerr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, lerr)}
				}
				defer client.Close()
				reader = newStateReader(client.Provider, salt, source, secrets)
				checksum = ck
				through = namedProvider(source, providerVersion)
			}

			// UBI-49 finding #5: an already-tracked address's own recorded
			// lookup (the same source scanfleet.go's walk already reads,
			// core.Ledger.LastLookup) is consulted first -- --lookup only
			// wins if given explicitly. Fixes the asymmetry where
			// a scan of the stack could find a URL-identified resource's
			// drift but per-resource scan went blind on the exact same address.
			currentState := json.RawMessage(lookup)
			if !cmd.Flags().Changed("lookup") {
				if recorded, found, lerr := ledger.LastLookup(addr); lerr != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, lerr)}
				} else if found {
					currentState = recorded
				}
			}

			res, err := core.RunScan(ctx, reader, ledger, core.ScanRequest{
				Address:          addr,
				ProviderConfig:   json.RawMessage(providerConfig),
				CurrentState:     currentState,
				ProviderChecksum: checksum,
				ProviderSource:   source,
				Through:          through,
			})
			if err != nil {
				return &ExitCodeError{Code: 2, Err: err}
			}

			warnRecordedInClear(cmd.ErrOrStderr(), ledger)

			out2 := cmd.OutOrStdout()
			if !jsonOut && res.Outcome == core.ScanDrifted {
				noteNotKnown(out2, addr, res.NotKnown)
			}
			if res.Outcome == core.ScanUnchanged {
				if jsonOut {
					payload := scanJSON{
						Format:       jsonFormatVersion,
						Address:      addressToJSON(addr),
						Outcome:      "unchanged",
						ObservedHash: res.ObservedHash,
						NotKnown:     res.NotKnown,
					}
					if err := writeJSON(out2, payload); err != nil {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
					}
					return nil
				}
				fmt.Fprintf(out2, "no drift: %s matches the ledger (observed_hash %s)\n", addr, res.ObservedHash)
				noteNotKnown(out2, addr, res.NotKnown)
				return nil
			}

			var proposals []*core.Proposal
			switch {
			case res.Outcome == core.ScanNew:
				// --propose has no effect on a never-seen-before resource --
				// there's nothing recorded yet to revert to, so adoption is
				// the only valid resolution regardless of the flag's value.
				p, err := core.GenerateProposal(ledger, stack, res)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				proposals = []*core.Proposal{p}

			case propose == "adopt":
				p, err := core.GenerateProposal(ledger, stack, res)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				proposals = []*core.Proposal{p}

			case propose == "revert":
				p, err := core.GenerateRevertProposal(ledger, stack, res)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				proposals = []*core.Proposal{p}

			default: // both
				adopt, err := core.GenerateProposal(ledger, stack, res)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				proposals = []*core.Proposal{adopt}
				revert, err := core.GenerateRevertProposal(ledger, stack, res)
				switch {
				case cannotRevert(err):
					fmt.Fprintf(cmd.ErrOrStderr(), "scan %s: no revert was proposed: %v\n", addr, err)
				case err != nil:
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				default:
					proposals = append(proposals, revert)
				}
			}

			if out != "" && len(proposals) > 1 {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: --out only supports a single generated proposal -- "+
					"--propose both on a drifted resource generates two; omit --out to print both to stdout", addr)}
			}

			// CloudTrail attribution is drift_adopt-specific (ubiquex-knowledge/docs/engine/schema.md:
			// attribution sources attach to drift_adopt proposals only) --
			// apply it to whichever generated proposal is the drift_adopt,
			// if any.
			var adoptProposal *core.Proposal
			for _, p := range proposals {
				if p.Kind == core.KindDriftAdopt {
					adoptProposal = p
				}
			}
			if adoptProposal != nil && !noAttribution {
				attributeDrift(ctx, ledger, addr, res, adoptProposal, json.RawMessage(providerConfig), declaredSource(cfg, source), cfg.K8sAudit)
			}
			kindLabel := "new"
			if res.Outcome == core.ScanDrifted {
				kindLabel = "drifted"
			}

			if jsonOut {
				if out != "" {
					// The --out+len(proposals)>1 guard above already
					// guarantees exactly one proposal here.
					b, err := json.MarshalIndent(proposals[0], "", "  ")
					if err != nil {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: marshal proposal: %w", addr, err)}
					}
					if err := os.WriteFile(out, b, 0o644); err != nil {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
					}
				}
				payload := scanJSON{
					Format:       jsonFormatVersion,
					Address:      addressToJSON(addr),
					Outcome:      kindLabel,
					ObservedHash: res.ObservedHash,
					NotKnown:     res.NotKnown,
					Proposals:    proposals,
				}
				if err := writeJSON(out2, payload); err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				return &ExitCodeError{Code: 1, Err: fmt.Errorf("scan %s: %s, %q proposal(s) generated (see above)", addr, kindLabel, propose)}
			}

			// UBI-49 finding #6: scan --propose used to print the full
			// proposal JSON to the terminal and save nothing -- the only
			// hash visible (res.ObservedHash) wasn't even one `ubx accept`
			// could use, so acting on drift meant hand-copying JSON into a
			// file. Every generated proposal is now saved to the plan
			// store (the same .ubx/plans/ `ubx plan` already writes to)
			// and reported as a card naming its own real, ship-able hash --
			// `ubx ship`'s inline accept applies identically here as it
			// does to a plan's own hash.
			st := newStylerFull(cmd, fullHashes)
			header := st.Yellow("Drift found")
			if kindLabel == "new" {
				header = st.Green("New resource found")
			}
			fmt.Fprintf(out2, "%s  %s\n\n", header, addr)

			hashes := make([]string, 0, len(proposals))
			needsConfirm := false
			for _, p := range proposals {
				b, err := json.MarshalIndent(p, "", "  ")
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: marshal proposal: %w", addr, err)}
				}
				hash, err := core.Hash(p)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				if _, err := writePlanFile(ledgerDir, hash, b); err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
				}
				if out != "" {
					if err := os.WriteFile(out, b, 0o644); err != nil {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("scan %s: %w", addr, err)}
					}
				}
				hashes = append(hashes, hash)
				if p.BlastRadius.Destroys > 0 {
					needsConfirm = true
				}
				renderScanCard(out2, st, p, hash)
			}
			fmt.Fprintf(out2, "\n  saved to plan store            next: %s\n", nextShipHint(hashes, needsConfirm))
			// A proposal was generated -- new resource or drift -- an
			// actionable finding, not a failure (UBI-20 exit-code contract).
			return &ExitCodeError{Code: 1, Err: fmt.Errorf("scan %s: %s, %q proposal(s) generated (see above)", addr, kindLabel, propose)}
		},
	}

	cmd.Flags().StringVar(&providerPath, "provider", "", "path to the provider binary (mutually exclusive with --source)")
	cmd.Flags().StringVar(&source, "source", "", "provider source address, e.g. hashicorp/aws (mutually exclusive with --provider; requires --provider-version)")
	cmd.Flags().StringVar(&providerVersion, "provider-version", "", "explicit provider version to acquire, e.g. 6.54.0 (required with --source; no \"latest\" resolution)")
	cmd.Flags().StringVar(&stack, "stack", "", "stack name the resource(s) belong to (required unless --all, where it defaults to the state file's own basename; falls back to the stack that the ledger's settings, or else .ubx/config, name)")
	cmd.Flags().StringVar(&resourceType, "type", "", "resource type, e.g. aws_s3_bucket -- pass both --type and --name to scan one resource, or neither to walk every resource this stack's ledger already tracks")
	cmd.Flags().StringVar(&resourceName, "name", "", "resource name within the stack -- pass both --type and --name to scan one resource, or neither to walk every resource this stack's ledger already tracks")
	cmd.Flags().StringVar(&lookup, "lookup", "{}", "JSON object identifying the resource to the provider -- the attributes vary by resource type and are frequently not \"id\" (an aws_sqs_queue is identified by queue_url); if the shape is wrong, the error names what this provider expects")
	cmd.Flags().StringVar(&providerConfig, "provider-config", "{}", "JSON object configuring the provider (e.g. {\"region\":\"us-east-1\"})")
	cmd.Flags().StringVar(&ledgerDir, "ledger-dir", ".", "root directory containing ledger/ and .ubx/")
	cmd.Flags().StringVar(&out, "out", "", "write the generated proposal here too (a single resource only, with --propose or for one to adopt; use --out-dir with --all)")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "overall timeout for the scan (or the whole --all walk)")
	cmd.Flags().BoolVar(&noAttribution, "no-attribution", false, "skip audit-log attribution: who changed what drifted, or genesis attribution (who created it) for --discover's own adoption proposals")
	cmd.Flags().StringVar(&propose, "propose", "", "make a plan for each resource that drifted: \"adopt\" (drift_adopt, the ledger records what is there), \"revert\" (drift_revert, what the ledger has is put back), or \"both\". Without it a scan only looks. No effect on a resource that the ledger doesn't hold, which can only be adopted")
	cmd.Flags().BoolVar(&all, "all", false, "bulk onboarding: enumerate every resource in --tfstate and generate an adoption proposal for each, instead of scanning a single --type/--name resource")
	cmd.Flags().StringVar(&tfstatePath, "tfstate", "", "path to a Terraform state v4 JSON file, read once as a bulk-onboarding enumeration source (required with --all)")
	cmd.Flags().StringVar(&outDir, "out-dir", "", "write each proposal that --all generates to its own file in this directory, instead of printing all of them to stdout")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit one JSON document instead of human text (not with --all or --discover; with --propose, for a single resource only)")
	cmd.Flags().BoolVar(&discover, "discover", false, "cloud-side discovery: enumerate resources via the AWS Resource Groups Tagging API instead of a tfstate file, generating an adoption proposal for each -- requires --tag")
	cmd.Flags().StringArrayVar(&tagFlags, "tag", nil, "key=value tag filter for --discover (repeatable; multiple --tag with the same key OR-combine, different keys AND-combine)")
	cmd.Flags().StringArrayVar(&discoverTypes, "discover-type", nil, "Terraform resource type allowlist for --discover (repeatable, e.g. aws_sqs_queue) -- narrows client-side; omit to classify every tag-matched resource")
	cmd.Flags().StringVar(&region, "region", "", "AWS region to enumerate with --discover (the tagging API is itself regional)")
	cmd.Flags().IntVar(&limit, "limit", 0, fmt.Sprintf("refuse --discover without --yes past this many adoptable resources (default %d)", discovery.DefaultLimit))
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm proceeding past --discover's own --limit")
	cmd.Flags().BoolVar(&suggestStacks, "suggest-stacks", false, "with --discover, print a read-only stack-grouping preview instead of writing proposals -- writes nothing, assigns nothing")
	cmd.Flags().StringVar(&stackTag, "stack-tag", "", "with --discover --suggest-stacks, the tag key to group discovered resources by (omit to fall back to a naming-prefix heuristic)")
	cmd.Flags().BoolVar(&fullHashes, "full-hashes", false, "render every hash in full instead of the default 12-char short form")

	return cmd
}

// cannotRevert reports whether err says that the resource can only be adopted
// as it is, so that asking for both proposals gives that one.
func cannotRevert(err error) bool {
	return errors.Is(err, core.ErrNoSecretToUndo) || errors.Is(err, core.ErrOnlyProviderSets)
}

// scanJSON is `ubx scan --json`'s single-resource payload (UBI-20
// workstream 2, docs/exit-codes.mdx / ubiquex-knowledge/records/retired/architecture.md's --json
// section). Format is a schema version (see jsonFormatVersion), not the
// product version -- bumped only on an incompatible shape change.
// Proposals is empty for "unchanged"; one entry for "new" or a single
// --propose; two for --propose both.
type scanJSON struct {
	Format       int              `json:"format"`
	Address      addressJSON      `json:"address"`
	Outcome      string           `json:"outcome"` // "new" | "drifted" | "unchanged"
	ObservedHash string           `json:"observed_hash"`
	Proposals    []*core.Proposal `json:"proposals,omitempty"`
	NotKnown     []string         `json:"not_known,omitempty"` // sensitive attributes that Outcome says nothing about
}

// renderScanCard prints one generated proposal's own card entry --
// kind, ship-able hash, a short description, then content (UBI-49
// residual round 1's "scan cards regain content" polish,
// ubiquex-knowledge/records/retired/cli-output-spec.md's own worked example): a compact one-line diff
// summary (both drift_adopt and drift_revert carry a Delta.Modifies
// entry; an adoption's own Delta.Creates has no prior state to diff
// against, so nothing renders there), and, for drift_adopt specifically,
// its own attribution outcome -- attributed (who:) or the recorded
// reason it came back empty (attribution:, UBI-49 residual #5's
// correction: this used to be silently omitted either way).
//
// UBI-71 part 2 (founder finding): the diff is a compact one-line summary,
// not one line per changed path with the values before and after. scan's
// real news is the proposal and its attribution. `ubx ship` shows the values
// in the receipt it asks about.
func renderScanCard(out io.Writer, st *styler, p *core.Proposal, hash string) {
	var desc string
	switch p.Kind {
	case core.KindAdoption:
		desc = "record-only · adopts into the ledger"
	case core.KindDriftAdopt:
		desc = "record-only · records what is there now"
	case core.KindDriftRevert:
		desc = "restores the ledger's own recorded state"
	default:
		// UBI-88 vocabulary sweep: "change(s)"/"terminate(s)", matching
		// the delta line and op headers everywhere else, not "modify(ies)"/
		// "destroy(s)".
		desc = fmt.Sprintf("+%d create(s) ~%d change(s) -%d terminate(s)", p.BlastRadius.Creates, p.BlastRadius.Modifies, p.BlastRadius.Destroys)
	}
	fmt.Fprintf(out, "  %-14s%s     %s\n", p.Kind, st.Ref(hash), desc)
	for _, m := range p.Delta.Modifies {
		paths := sortedAttributePaths(m.Before, m.After)
		if len(paths) == 0 {
			continue
		}
		fmt.Fprintf(out, "      %s %d attribute(s) changed: %s\n", st.Yellow("~"), len(paths), strings.Join(paths, ", "))
	}
	if p.Kind == core.KindDriftAdopt {
		if line := attributionCardLine(st, p.Intent.Sources); line != "" {
			fmt.Fprintf(out, "      %s\n", line)
		}
	}
}

// nextShipHint renders scan --propose's own "next:" handoff (UBI-49
// finding #6, ubiquex-knowledge/records/retired/cli-output-spec.md principle 3): one hash names the
// obvious next step directly; two (--propose both) name the primary
// resolution first and the alternative parenthetically, since a human
// still has to pick one -- there's no "obvious" default between adopting
// drift and reverting it the way there is for a single generated
// proposal.
// nextShipHint builds the "next: ubx ship <hash>" handoff every command
// that saves a plan ends with. needsConfirm names whether any of hashes'
// own underlying proposal(s) carry blast_radius.destroys > 0 -- ubx ship
// refuses those without a confirm flag, so the hint is actively
// misleading (missing a flag it will demand) if that's left off (UBI-77).
func nextShipHint(hashes []string, needsConfirm bool) string {
	var base string
	switch len(hashes) {
	case 1:
		base = fmt.Sprintf("ubx ship %s", shortRef(hashes[0]))
	case 2:
		base = fmt.Sprintf("ubx ship %s  (or %s)", shortRef(hashes[0]), shortRef(hashes[1]))
	default:
		base = "ubx ship <hash>"
	}
	if needsConfirm {
		base += " --confirm-destroys"
	}
	return base
}
