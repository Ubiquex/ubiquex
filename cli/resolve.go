package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/goeval"
	"github.com/ubiquex/ubiquex/provider"
	"github.com/ubiquex/ubiquex/pyeval"
	"github.com/ubiquex/ubiquex/tseval"
)

// newResolveCmd is UBI-27's resolver CLI surface. It slots into the
// existing pipeline exactly like `ubx scan` already does: it reads some
// input (an intent file, not live drift) and produces a draft proposal,
// which `ubx accept` then takes unchanged.
//
// Unlike scan/status/ship, resolve never reads live provider state at all
// -- ubiquex-knowledge/docs/engine/resolver.md's own contract names "live state via
// core.StateReader" as an input, but the actual implementation (UBI-27
// session 2) never needed it: a change proposal's "before" comes from the
// ledger's own FoldState, not a fresh cloud read (that happens later, at
// ship time, the same way it already does for drift_revert). A provider
// is still launched here, for exactly one reason: its schema is what
// SchemaInspector answers Computed/Sensitive/HasType questions against.
func newResolveCmd() *cobra.Command {
	var (
		ledgerFlag      string
		out             string
		timeout         time.Duration
		knownDependents []string
		fromCode        string
	)

	cmd := &cobra.Command{
		Use:   "resolve <intent-file>",
		Short: "Resolve an ubx:intent/v1 file or a TypeScript/Go/Python SDK program into a draft change proposal",
		Long: `Resolves a hand-written, machine-shaped intent file (ubx:intent/v1) into a draft
kind:"change" proposal -- creates, modifies, and destroys (ubiquex-knowledge/docs/engine/resolver.md).
Intra-stack references are checked against the ledger's own dependency graph (with real cycle
detection) and emitted in dependency order; cross-stack references are pinned against a neighbor
ledger's current head, activating neighbor-advance staleness for real once the proposal is accepted
(see "ubx accept"'s own pin re-verification).

The file argument is dispatched by its own extension. .ts/.go/.py evaluate a real SDK program:
.ts through the hermetic Deno evaluator (tseval, @ubx/sdk), .go by compiling the program to a real
binary and running it under this platform's own OS-level sandbox (goeval, github.com/ubiquex/
ubx-sdk-go; sandbox-exec on macOS, bubblewrap on Linux), .py under WASI (pyeval, ubx_sdk; wasmtime
running a real CPython-WASI build -- see ubiquex-knowledge/records/retired/sdk.md's own "The Go evaluator" and "The Python
evaluator: decided empirically" sections for the full account of each). The resulting intent/v1
document, provenance-stamped with the entry file's own content hash (intent.sources:
{"kind":"document", "ref", "content_hash"}), is handed to the exact same, completely unmodified
pipeline below: an SDK program is just another intent/v1 producer, never a special case. A typed SDK
program has no ambiguity to review before resolving -- it says what it says -- so it resolves
directly, one command, no separate draft step.

A destroy is explicit intent only (the intent file's own top-level "destroys" list, addresses
never inferred from a resource's absence) and resolve-time orphan-protected: a destroy target
still referenced by another live resource this proposal doesn't also destroy or update is refused.
Intra-stack orphan checks are automatic, against this ledger's own history; cross-stack orphan
checks are best-effort and explicit -- pass --known-dependent (repeatable) for every neighbor
stack's ledger directory that might have pinned a cross-stack reference against a destroy target
in this stack. Omitting it doesn't mean "no dependents exist" -- it means none were checked, and
the resolved proposal records that gap honestly (resolution.inputs' own cross_stack_orphan_check
entry) rather than silently.

The result is a draft: it has no id or acceptance yet. Write it to a file with --out and give
that file to "ubx accept", exactly like a proposal ubx scan generates. To get the proposal's
hash, run "ubx plan --full-hashes" instead: it resolves the same input and prints it.`,
		Args: cobra.MaximumNArgs(1),
		// resolve has no "finding" concept, the same audit outcome as
		// plan/init/version (UBI-20 exit-code contract): it either
		// resolves or it doesn't. 0 or 2 only.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {

			// A positional SDK program needs no flag:
			// `ubx resolve stack.ts`. Promoted before the mutual-exclusion
			// check below, so passing both still errors.
			if fromCode == "" && len(args) == 1 && sdkEntryFile(args[0]) {
				fromCode = args[0]
				args = nil
			}

			if fromCode != "" && len(args) > 0 {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: --from-code and a positional intent-file argument are mutually exclusive")}
			}
			if fromCode == "" && len(args) == 0 {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: requires a file argument -- an ubx:intent/v1 file, or an SDK program (.ts, .go, .py)")}
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()

			var intent resolver.IntentFile
			// UBI-267: whether this document was GENERATED rather than
			// authored, which decides whether its op is a claim to check
			// or a value to derive. Set only by the branch that generates
			// one; a hand-written intent file leaves it false and keeps
			// today's strictness exactly.
			var generated bool
			switch {
			case fromCode != "":
				canon, err := evaluateSDKProgram(ctx, fromCode)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
				}
				if err := json.Unmarshal(canon, &intent); err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: parse evaluated intent: %w", err)}
				}
				generated = true
			default:
				data, err := os.ReadFile(args[0])
				if err != nil {
					return &ExitCodeError{Code: 2, Err: err}
				}
				written, err := resolver.ParseIntent(data)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: parse intent file %s: %w", args[0], err)}
				}
				intent = *written
			}

			// UBI-86 Part 2: before Resolve runs, so an override's own
			// value flows through normal $ref/$cross resolution like any
			// other config value -- see resolver.IntentFile.Overrides.
			if err := resolver.ApplyOverrides(&intent); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}

			_, ledger, closeLedger, cfg, err := openStack(ctx, cmd, ledgerFlag, intent.Stack)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}
			defer closeLedger()

			started := &startedProviders{secrets: newStackSecrets(cfg, envSecrets{})}
			defer started.Close()
			providers, err := loadResolveProviders(ctx, cfg, started)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}

			dependents, err := knownDependentsFor(cfg, knownDependents)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}
			p, err := resolver.Resolve(ledger, providers, &intent, dependents, append(inferOpIfGenerated(generated), resolver.WithLedgerScope(allowAllLedgers{ledger}), resolveSecrets(cfg))...)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", withReasons(ctx, err, providers))}
			}
			if err := checkPlanned(cfg, ledger, p); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}
			if err := askAhead(ctx, ledger, cfg, started, nil, p); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}
			sayNotLoaded(cmd.ErrOrStderr(), providers)
			if note := notAskedNote(p); note != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: %s\n", note)
			}

			out2 := cmd.OutOrStdout()
			// UBI-88 vocabulary sweep: "change(s)"/"terminate(s)", matching
			// the delta line and op headers everywhere else, not
			// "modify(ies)"/"destroy(s)".
			fmt.Fprintf(out2, "resolved: %s: %d create(s), %d change(s), %d terminate(s)\n",
				intent.Stack, len(p.Delta.Creates), len(p.Delta.Modifies), len(p.Delta.Destroys))

			b, err := json.MarshalIndent(p, "", "  ")
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: marshal proposal: %w", err)}
			}
			if out == "" {
				fmt.Fprintln(out2, string(b))
				return nil
			}
			if err := os.WriteFile(out, b, 0o644); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("resolve: %w", err)}
			}
			return nil
		},
	}

	addLedgerFlag(cmd, &ledgerFlag)
	cmd.Flags().StringVar(&out, "out", "", "write the resolved proposal here instead of stdout")
	cmd.Flags().DurationVar(&timeout, "timeout", 120*time.Second, "timeout for launching the provider and fetching its schema, and evaluating an SDK program -- one shared budget for the whole command, not per sub-operation")
	cmd.Flags().StringArrayVar(&knownDependents, "known-dependent", nil,
		knownDependentUsage)
	cmd.Flags().StringVar(&fromCode, "from-code", "", "evaluate a TypeScript (@ubx/sdk), Go (ubx-sdk-go), or Python (ubx_sdk) SDK program, dispatched by extension, instead of reading an intent file (mutually exclusive with the positional argument)")
	// --from-code is kept, hidden, as an alias for the positional form.
	// It distinguishes nothing since UBI-224 removed the other authoring
	// mediums, but it is spelled out across the tutorials, in `ubx
	// promote`'s own teaching errors, and in this command's own
	// multiple-candidate hint, so removing it outright would break
	// working invocations for no gain.
	_ = cmd.Flags().MarkHidden("from-code")

	return cmd
}

// evaluateSDKProgram dispatches --from-code to the language-specific
// evaluator named by entryFile's own extension -- .ts to tseval (the
// hermetic Deno evaluator), .go to goeval (compile + run under this
// platform's own OS-level sandbox), .py to pyeval (run under WASI via
// wasmtime). All three return the identical canonical, provenance-stamped
// intent/v1 shape; nothing downstream of this function needs to know
// which language produced it.
func evaluateSDKProgram(ctx context.Context, entryFile string) ([]byte, error) {
	switch strings.ToLower(filepath.Ext(entryFile)) {
	case ".go":
		return goeval.Evaluate(ctx, entryFile)
	case ".py":
		return pyeval.Evaluate(ctx, entryFile)
	case ".ts":
		return tseval.Evaluate(ctx, entryFile)
	default:
		return nil, fmt.Errorf("--from-code: unrecognized entry file extension %q (%s) -- expected .ts, .go, or .py", filepath.Ext(entryFile), entryFile)
	}
}

// fetchThirdpartySchema/fetchDynamicSchema are loadResolveProviders' own
// two real, swappable per-entry schema fetchers -- package-level seams
// (the same convention scandiscover.go's own newDiscoveryTaggingAPI
// already establishes) so a hermetic test can
// prove the real precedence rule (one of ubx's own providers never
// even calls fetchThirdpartySchema for the same real key) without
// launching a real provider binary or a real ubx-provider-dynamic
// checkout. Production always uses the real Acquire/Launch/Schema/Close
// sequence and the real loadDynamicProviderSchema, respectively.
var fetchThirdpartySchema = func(ctx context.Context, source, version string, secrets *stackSecrets, kept *schemaCache, started *startedProviders) (*provider.Schemas, error) {
	parsed, err := provider.ParseSource(source)
	if err != nil {
		return nil, err
	}
	result, err := provider.Acquire(ctx, parsed, version)
	if err != nil {
		return nil, fmt.Errorf("acquire provider %s@%s: %w", source, version, err)
	}
	return kept.ofRegistry(ctx, source, version, result.Path, func(ctx context.Context) (*provider.Schemas, error) {
		client, err := provider.Launch(ctx, result.Path, secrets)
		if err != nil {
			return nil, fmt.Errorf("launch provider %s@%s: %w", source, version, err)
		}
		schemas, err := client.Provider.Schema(ctx)
		if err == nil && started.keep("", source, client, schemas) {
			return schemas, nil
		}
		closeErr := client.Close()
		if err != nil {
			return nil, fmt.Errorf("fetch schema for %s@%s: %w", source, version, err)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close provider %s@%s: %w", source, version, closeErr)
		}
		return schemas, nil
	})
}

var fetchDynamicSchema = loadDynamicProviderSchema

// loadResolveProviders is what `ubx plan`, `ubx resolve` and `ubx promote` resolve
// a document with: every provider in the stack's settings
// (resolveProviderPrecedence), each started once for its full schema.
//
// Real, deliberate choice, not declaredProvidersForInference (the
// mechanism status/scanall/scanfleet/drift already share for their own
// adopted-Fleet-entry inference), flagged here rather than
// silently reused: that function's own resourceTypeSchemaInspector
// wraps StateReader.Schema's opaque map[string]any, a real, deliberate
// stub whose own doc comment says IsComputed/IsSensitive are "always-
// false stubs" because InferProvider (that function's only real caller)
// never calls either -- confirmed live, not assumed, this session: a
// real required-attribute-missing resolve test regressed to silently
// succeeding when this function was first routed through that shared
// helper, because ubx resolve's own downstream validation DOES read
// richer schema data past mere type ownership. Each real provider here
// keeps fetching a real, full *provider.Schemas via the two swappable
// fetchThirdpartySchema/fetchDynamicSchema seams below (the identical
// real package-level-var convention scandiscover.go's own
// newDiscoveryTaggingAPI already establishes for
// hermetic testability) -- production always resolves a real provider;
// cli/resolve_test.go's own hermetic tests swap in fakes to prove the
// real precedence rule without launching anything real. The pool
// declaredProvidersForInference itself uses is not needed here at all.
func loadResolveProviders(ctx context.Context, cfg *Config, started *startedProviders) ([]resolver.DeclaredProvider, error) {
	loaded, err := loadStackSchemas(ctx, cfg, newStackSecrets(cfg, envSecrets{}), nil, started)
	if err != nil {
		return nil, err
	}
	providers := make([]resolver.DeclaredProvider, 0, len(loaded))
	for _, l := range loaded {
		providers = append(providers, l.declared())
	}
	return providers, nil
}

// stackSchema is one declared provider of a stack together with its full
// schema, as loadStackSchemas fetched it.
type stackSchema struct {
	Source       string // the name that the ledger has for it
	Version      string
	SchemaSource string // core.ProviderRef.Schema
	Schemas      *provider.Schemas

	whyNotOffered func(ctx context.Context, typeName string) string // resolver.DeclaredProvider.WhyNotOffered

	// notLoaded is why the provider couldn't be loaded. There is no schema then.
	notLoaded error
}

func (l stackSchema) declared() resolver.DeclaredProvider {
	if l.notLoaded != nil {
		return resolver.DeclaredProvider{Source: l.Source, Version: l.Version, SchemaSource: l.SchemaSource, NotLoaded: l.notLoaded}
	}
	return resolver.DeclaredProvider{Source: l.Source, Version: l.Version, SchemaSource: l.SchemaSource, Schema: newSchemaInspector(l.Source, l.Schemas), WhyNotOffered: l.whyNotOffered}
}

// loadStackSchemas fetches the full schema of every provider that the settings
// of a stack have, or takes it from kept. loadResolveProviders wraps it for the
// commands. The plan and schema tools of `ubx mcp` call it directly.
//
// started keeps the providers that had to be started for it.
//
// One that can't be loaded is in the answer too, with the reason as notLoaded, and
// doesn't stop the others (UBI-423). It is an error if none can be, if ctx ends, and if
// the settings have a secret written out, whichever provider that is for.
//
// Order is the declared keys sorted, so two calls over the same settings always
// agree.
func loadStackSchemas(ctx context.Context, cfg *Config, secrets *stackSecrets, kept *schemaCache, started *startedProviders) ([]stackSchema, error) {
	if err := cfg.checkHasProvider(); err != nil {
		return nil, err
	}
	resolved := resolveProviderPrecedence(cfg)
	var out []stackSchema
	var failed []error
	for _, key := range slices.Sorted(maps.Keys(resolved)) {
		r := resolved[key]
		l := stackSchema{Source: r.Source, Version: r.Version}
		at := r.Source // what refuseWrittenOut calls it
		var err error
		if r.Dynamic {
			l.Source, at = r.Key, ownSourcePrefix+r.Key
			l.SchemaSource, l.Version = pinnedSchema(r.Params)
			l.Schemas, err = fetchDynamicSchema(ctx, r.Key, r.Params, secrets, kept, started)
			l.whyNotOffered = func(ctx context.Context, typeName string) string {
				return askWhyNotOffered(ctx, r.Key, r.Params, secrets, kept, l.Schemas, typeName)
			}
		} else {
			l.Schemas, err = fetchThirdpartySchema(ctx, r.Source, r.Version, secrets, kept, started)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("provider %s: %w", l.Source, err)
			}
			failed = append(failed, err)
			out = append(out, stackSchema{Source: l.Source, Version: l.Version, SchemaSource: l.SchemaSource, notLoaded: err})
			continue
		}
		if l.Schemas.Provider != nil {
			if err := refuseWrittenOut(at, l.Schemas.Provider.Block, cfg.ProviderConfigs[l.Source]); err != nil {
				return nil, err
			}
		}
		out = append(out, l)
	}
	if len(failed) == len(out) {
		return nil, errors.Join(failed...)
	}
	return out, nil
}

// inferOpIfGenerated turns the generated/authored distinction into the
// resolver option that expresses it, or nothing at all.
//
// A slice rather than a bool parameter on Resolve, so the resolver's own
// default stays "check the declared op" and a caller has to say
// otherwise. The callers that say otherwise are the SDK-program branches
// of plan and resolve, which are the only places a document is produced
// rather than read (UBI-267).
func inferOpIfGenerated(generated bool) []resolver.ResolveOption {
	if !generated {
		return nil
	}
	return []resolver.ResolveOption{resolver.WithInferredOp()}
}
