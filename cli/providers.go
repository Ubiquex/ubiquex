package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/provider"
)

// newProvidersCmd is UBI-124's own first-class primitive: the "Dependabot,
// but for pinned Terraform provider versions" registry-check UBI-99
// already proved as hand-rolled curl+jq+sort -V, duplicated once per
// consuming GitHub Actions workflow. This ticket's own explicit design
// question -- "should this become a first-class ubx subcommand... or
// stay Actions-only boilerplate" -- is resolved here as a subcommand, for
// reasons recorded on `newProvidersCheckCmd`'s own doc comment, not
// deferred to a later session (several designs already sat unbuilt past
// their own ticket's closure -- UBI-128/129/130 all had to be recovered from a different,
// already-closed ticket's own comment thread).
func newProvidersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "providers",
		Short: "Check this stack's pinned Terraform providers for newer versions where ubx downloads them from",
	}
	cmd.AddCommand(newProvidersCheckCmd())
	return cmd
}

func newProvidersCheckCmd() *cobra.Command {
	var (
		ledgerFlag string
		timeout    time.Duration
	)

	cmd := &cobra.Command{
		Use:   "check",
		Short: "Ask for a newer version of every Terraform provider that the stack has",
		Long: `Takes the providers of the stack from the settings in its ledger, and asks the registry that ubx downloads
them from (registry.opentofu.org) for the newest release of each. A pre-release counts only if there is nothing else.
It changes nothing: a new version has to be approved, like any other change of the settings.

Exit code as for "ubx scan" (UBI-20): 0 if every pin is already current,
1 if a newer version is available for at least one provider (a real, actionable signal a CI workflow can branch
on -- never a hard failure on its own), 2 on a real error (registry unreachable, no provider declared, ...).`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, _, closeLedger, cfg, err := openStack(cmd.Context(), cmd, ledgerFlag, "")
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("providers check: %w", err)}
			}
			defer closeLedger()
			if len(cfg.ThirdpartyProviders) == 0 {
				return &ExitCodeError{Code: 2, Err: errors.New("providers check: the stack's settings have no Terraform provider, so there is none to check")}
			}

			var anyNewer bool
			for _, source := range sortedProviderSources(cfg.ThirdpartyProviders) {
				pinned := cfg.ThirdpartyProviders[source]

				parsed, err := provider.ParseSource(source)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("providers check: %w", err)}
				}

				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				latest, err := provider.LatestVersion(ctx, parsed, askForVersionsAt()...)
				cancel()
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("providers check: %s: %w", source, err)}
				}

				if latest == pinned {
					fmt.Fprintf(cmd.OutOrStdout(), "%s: %s is current\n", source, pinned)
					continue
				}

				anyNewer = true
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s -> %s available\n", source, pinned, latest)

			}

			if anyNewer {
				return &ExitCodeError{Code: 1, Err: fmt.Errorf("providers check: a newer version is available for at least one provider (see above)")}
			}
			return nil
		},
	}

	addLedgerFlag(cmd, &ledgerFlag)
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "timeout for querying the registry, applied per provider, not once for the whole command")

	return cmd
}

// askForVersionsAt is where a test has its own server for what versions there
// are. Neither variable changes where anything is downloaded from.
func askForVersionsAt() (opts []provider.VersionsOption) {
	if base := os.Getenv("UBX_REGISTRY_VERSIONS_API_BASE"); base != "" {
		opts = append(opts, provider.WithVersionsAPIBase(base))
	}
	if base := os.Getenv("UBX_SCHEMA_RELEASES_API_BASE"); base != "" {
		opts = append(opts, provider.WithReleasesAPIBase(base))
	}
	return opts
}
