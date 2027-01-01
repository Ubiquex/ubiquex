package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// providerPool is the concrete, cli-side implementation of
// executor.ApplierPool (ubiquex-knowledge/docs/engine/executor.md's own "Amendment (2026-07-18,
// UBI-43): multi-provider stacks" client pool) -- the one place that
// bridges core/executor's provider-import-free ApplierPool interface and
// the real provider.Acquire/provider.Launch machinery, driven by
// the stack's settings (Config). Launches lazily, on the first Get for a given
// source@version, and never
// more than once per invocation; hands back that provider's own resolved
// config alongside its Applier every time (ubiquex-knowledge/records/retired/architecture.md
// §Multi-provider stacks' own per-provider configuration, this session's
// amendment) -- never a single global blob assumed correct for every
// provider.
type providerPool struct {
	mu            sync.Mutex
	versions      map[string]string          // Config.ThirdpartyProviders
	dynamic       map[string]map[string]any  // Config.Providers
	configs       map[string]json.RawMessage // by source, Config.ProviderConfigs
	settings      map[string]map[string]any  // the same, as the stack has it
	launch        launchFunc                 // real provider.Acquire/Launch in production, swappable in tests
	dynamicLaunch launchFunc                 // real ubx-provider-dynamic launch, swappable in tests
	launched      map[string]executor.Applier
	closers       []io.Closer
}

// launchFunc acquires and launches source@version, returning a ready
// Applier plus something to Close() when the pool itself is done -- the
// one seam providerPool's own hermetic tests use to prove its caching/
// config-routing/version-mismatch logic without a real provider binary or
// network access; newRealLaunchFunc is the only production implementation.
type launchFunc func(ctx context.Context, source, version string) (executor.Applier, io.Closer, error)

// newDynamicLaunch builds the dynamic-provider launch func a pool uses,
// and is a package-level var purely so tests can swap it.
//
// providerpool_test.go reaches a pool's own dynamicLaunch field directly,
// which works when the test constructs the pool. A command that builds
// its own pool internally (cli/scan.go's single-resource path) leaves no
// such handle, and the real func acquires a pinned snapshot and launches
// a real ubx-provider-dynamic, neither of which belongs in this suite.
// Same shape and same reason as resolve.go's own fetchThirdpartySchema/
// fetchDynamicSchema seams.
var newDynamicLaunch = newDynamicProviderLaunchFunc

// newProviderPool is the pool of the providers in stack. Nothing is downloaded
// or started before Get. salt is the ledger's, for what is redacted, and secrets
// are the stack's. kept is the schemas that a running server has.
func newProviderPool(salt []byte, secrets *stackSecrets, stack *Config, kept *schemaCache) (*providerPool, error) {
	if err := secrets.readyFor(stack.ProviderConfigs); err != nil {
		return nil, err
	}
	resolvedConfigs := make(map[string]json.RawMessage, len(stack.ProviderConfigs))
	for source, config := range stack.ProviderConfigs {
		b, err := json.Marshal(config)
		if err != nil {
			return nil, fmt.Errorf("the settings of the provider %s: %w", source, err)
		}
		resolvedConfigs[source] = b
	}
	return &providerPool{
		versions:      stack.ThirdpartyProviders,
		dynamic:       stack.Providers,
		configs:       resolvedConfigs,
		settings:      stack.ProviderConfigs,
		launch:        newRealLaunchFunc(salt, secrets, kept),
		dynamicLaunch: newDynamicLaunch(salt, secrets, stack.Providers, kept),
		launched:      map[string]executor.Applier{},
	}, nil
}

// newRealLaunchFunc is launchFunc's own production implementation --
// provider.ParseSource/Acquire/Launch, then wrapped into an
// executor.Applier via newApplier, exactly the single-provider flow
// cli/ship.go already used before this session, just parameterized by
// (source, version) instead of hardcoded to the one CLI-flag pair.
func newRealLaunchFunc(salt []byte, secrets *stackSecrets, kept *schemaCache) launchFunc {
	return func(ctx context.Context, source, version string) (executor.Applier, io.Closer, error) {
		src, err := provider.ParseSource(source)
		if err != nil {
			return nil, nil, err
		}
		result, err := provider.Acquire(ctx, src, version)
		if err != nil {
			return nil, nil, fmt.Errorf("acquire provider %s@%s: %w", source, version, err)
		}
		client, err := provider.Launch(ctx, result.Path, secrets)
		if err != nil {
			return nil, nil, fmt.Errorf("launch provider %s@%s: %w", source, version, err)
		}
		prov := &askedOnce{Provider: client.Provider, read: func(ctx context.Context) (*provider.Schemas, error) {
			return kept.ofRegistry(ctx, source, version, result.Path, func(ctx context.Context) (*provider.Schemas, error) { return client.Provider.Schema(ctx) })
		}}
		return newApplier(prov, salt, source, secrets), client, nil
	}
}

// Get satisfies executor.ApplierPool. version is what the proposal recorded for
// source. Another one than the stack has now is refused and not replaced
// without a word: the proposal was approved for that version. executor.Ship has
// refused it before that (core.Ledger.VerifyPlan), so this is the second check.
func (p *providerPool) Get(ctx context.Context, source, version string) (executor.Applier, json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now, declared := declaredNow(p.tables(), source)
	if !declared {
		return nil, nil, fmt.Errorf("provider %q is not in the stack's settings", source)
	}
	if err := (core.StackProviders{source: now}).Check(&core.ProviderRef{Source: source, Version: version, Schema: now.Schema}); err != nil {
		return nil, nil, err
	}

	config := p.configs[source]
	if config == nil {
		config = json.RawMessage("{}")
	}
	key := source + "@" + now.Version
	if app, ok := p.launched[key]; ok {
		return app, config, nil
	}
	launch := p.launch
	if _, own := p.dynamic[source]; own {
		launch = p.dynamicLaunch
	}
	app, closer, err := launch(ctx, source, now.Version)
	if err != nil {
		return nil, nil, err
	}
	p.launched[key] = app
	p.closers = append(p.closers, closer)
	return app, config, nil
}

// tables is the settings that p was made from, as far as they name providers.
func (p *providerPool) tables() *Config {
	return &Config{ThirdpartyProviders: p.versions, Providers: p.dynamic, ProviderConfigs: p.settings}
}

// Providers is what the stack declares, for core.Ledger.VerifyPlan.
func (p *providerPool) Providers() core.StackProviders { return declaredProviders(p.tables()) }

// declaredNow is the provider that cfg has under the name that the ledger has for
// it. One from a registry is found even if one of ubx's own replaces it for new
// plans.
func declaredNow(cfg *Config, name string) (core.StackProvider, bool) {
	at := core.StackProvider{Source: name, Config: cfg.ProviderConfigs[name]}
	if params, ok := cfg.Providers[name]; ok {
		at.Schema, at.Version = pinnedSchema(params)
		return at, true
	}
	version, ok := cfg.ThirdpartyProviders[name]
	at.Version = version
	return at, ok
}

// pinnedSchema is what the ledger records of one of ubx's own providers beside its
// name. An entry that is not pinned says nothing here, and cannot be started either
// (acquirePinnedSchemaAndBinary).
func pinnedSchema(params map[string]any) (schema, version string) {
	source, version, _, err := pinnedSchemaFields(params)
	if err != nil {
		return "", ""
	}
	return strings.TrimPrefix(source, "github.com/"), version
}

// Close closes every provider client this pool actually launched (never
// more than one per declared source, per Get's own caching) -- called
// once, by the CLI command, after executor.Ship/whatever else used this
// pool returns. Errors are collected, not swallowed, but never stop
// closing the rest -- one misbehaving provider subprocess shouldn't leak
// every other one's own handle.
func (p *providerPool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for _, c := range p.closers {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("close provider pool: %v", errs)
	}
	return nil
}

// declaredProvidersForInference launches every provider in stack via pool
// (its own Get-level caching means a source already launched for an
// explicitly-provider-tagged Fleet entry is never launched twice) and
// wraps each into a resolver.DeclaredProvider backed by
// resourceTypeSchemaInspector -- the set resolver.InferProvider needs to
// answer "which declared provider owns this type" for an adopted
// Fleet entry with no recorded provider of its own (cli/scanfleet.go,
// cli/scanall.go, UBI-43 session 5). Called lazily -- only once the walk
// actually hits its first such entry -- so a stack where every resource
// already carries its own recorded provider never pays for this at all.
// One that can't be started or asked is among them as not loaded, as in
// loadStackSchemas. Sorted names keep the result (and therefore any ErrAmbiguousType's own
// "checked:" listing) in reproducible order.
func declaredProvidersForInference(ctx context.Context, pool *providerPool, stack core.StackProviders) ([]resolver.DeclaredProvider, error) {
	if len(stack) == 0 {
		return nil, errNoProviderInSettings
	}
	declared := make([]resolver.DeclaredProvider, 0, len(stack))
	var failed []error
	for _, name := range slices.Sorted(maps.Keys(stack)) {
		ref := stack[name]
		app, resourceSchemas, err := typesOf(ctx, pool, name, ref.Version)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("declared providers: %w", err)
			}
			failed = append(failed, err)
			declared = append(declared, resolver.DeclaredProvider{Source: name, Version: ref.Version, SchemaSource: ref.Schema, NotLoaded: err})
			continue
		}
		var why func(ctx context.Context, typeName string) string
		if e, ok := app.(core.NotOfferedExplainer); ok {
			why = e.WhyNotOffered
		}
		declared = append(declared, resolver.DeclaredProvider{
			WhyNotOffered: why,
			Source:        name,
			Version:       ref.Version,
			SchemaSource:  ref.Schema,
			Schema:        resourceTypeSchemaInspector{resourceSchemas: resourceSchemas},
		})
	}
	if len(failed) == len(declared) {
		return nil, fmt.Errorf("declared providers: %w", errors.Join(failed...))
	}
	return declared, nil
}

// typesOf starts a provider, unless it runs, and asks it for its schema.
func typesOf(ctx context.Context, pool *providerPool, name, version string) (executor.Applier, map[string]any, error) {
	app, _, err := pool.Get(ctx, name, version)
	if err != nil {
		return nil, nil, err
	}
	_, resourceSchemas, err := app.Schema(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: schema: %w", name, err)
	}
	return app, resourceSchemas, nil
}

// resolvedProviderSource is one real, precedence-resolved entry for a
// given short key -- either ubx's own dynamic-provider-backed source
// (Dynamic=true, Params from Config.Providers) or a real
// Terraform-registry thirdparty source (Dynamic=false, Source/Version
// from Config.ThirdpartyProviders).
type resolvedProviderSource struct {
	Key     string
	Dynamic bool
	Params  map[string]any // set when Dynamic
	Source  string         // set when !Dynamic
	Version string         // set when !Dynamic
}

// resolveProviderPrecedence is the providers of cfg by their short names: the
// name of one of ubx's own, and the last part of the source of one from a
// registry (providerShortName). If both have one, ubx's own is used.
func resolveProviderPrecedence(cfg *Config) map[string]resolvedProviderSource {
	out := make(map[string]resolvedProviderSource, len(cfg.ThirdpartyProviders)+len(cfg.Providers))
	for source, version := range cfg.ThirdpartyProviders {
		key := providerShortName(source)
		out[key] = resolvedProviderSource{Key: key, Source: source, Version: version}
	}
	for key, params := range cfg.Providers {
		out[key] = resolvedProviderSource{Key: key, Dynamic: true, Params: params}
	}
	return out
}

// declaredProviders is every provider that a new plan of a stack can use, by the
// name that the ledger has for it: the name of one of ubx's own, and the source of
// one from a registry (resolveProviderPrecedence).
func declaredProviders(cfg *Config) core.StackProviders {
	stack := core.StackProviders{}
	for _, r := range resolveProviderPrecedence(cfg) {
		name := r.Source
		if r.Dynamic {
			name = r.Key
		}
		stack[name], _ = declaredNow(cfg, name)
	}
	return stack
}
