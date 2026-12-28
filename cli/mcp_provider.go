package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// stackReaders is how scan reaches a provider: from the served stack's
// own .ubx/config and nothing else.
//
// An agent never names an executable
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md,
// 2026-12-20 amendment). The first tools that read live state took
// provider_path, source, provider_version and provider_config per call,
// so the model chose which binary ran on the operator's machine and what
// configuration it got. Now the choice is the stack's, made the way apply
// makes it (newShipPool): a [thirdparty_providers] or [providers] table
// goes through a provider pool, with the resource's recorded provider or
// the one inferred for its type; otherwise the single [provider] entry
// and [provider_config]. The CLI's `ubx scan` keeps its
// flags: a person typing a path is not the model choosing one.
type stackReaders struct {
	cfg     *Config
	salt    []byte
	secrets *stackSecrets

	// noSalt is that salt isn't the one the ledger's fingerprints were made
	// with, so none of them can be compared with a live one.
	noSalt bool

	pool     *providerPool
	declared []resolver.DeclaredProvider

	single       core.StateReader
	singleSource string
	singleConfig json.RawMessage
	singleClose  func() error
}

// stackProvider is the provider one resource is read through.
type stackProvider struct {
	Reader core.StateReader
	Config json.RawMessage
	Source string
}

// errStackHasNoProvider is the refusal for a stack whose config names no
// provider. It tells the agent who can fix it, since the agent cannot.
func errStackHasNoProvider(stack string) error {
	return fmt.Errorf("stack %s configures no provider, and the provider is never chosen by the tool call. "+
		"Ask the person who runs this server to set [provider] (path, or source and version), or [thirdparty_providers] or [providers], in the stack's .ubx/config", stack)
}

// requireStackProvider refuses a stack whose config names no provider,
// without launching or acquiring anything.
func requireStackProvider(cfg *Config) error {
	if hasProviderTable(cfg) || cfg.Provider.Path != "" || cfg.Provider.Source != "" {
		return nil
	}
	return errStackHasNoProvider(cfg.Stack)
}

func newStackReaders(cfg *Config, salt []byte, secrets *stackSecrets) (*stackReaders, error) {
	if err := requireStackProvider(cfg); err != nil {
		return nil, err
	}
	r := &stackReaders{cfg: cfg, salt: salt, secrets: secrets}
	if hasProviderTable(cfg) {
		pool, err := newProviderPool(salt, secrets, cfg.ThirdpartyProviders, cfg.Providers, cfg.ProviderConfigs)
		if err != nil {
			return nil, err
		}
		r.pool = pool
		return r, nil
	}
	r.singleConfig = json.RawMessage("{}")
	if len(cfg.ProviderConfig) > 0 {
		b, err := providerConfigJSON(cfg.ProviderConfig)
		if err != nil {
			return nil, err
		}
		r.singleConfig = json.RawMessage(b)
	}
	return r, nil
}

// forResource returns the provider addr is read through. recorded is the
// provider the ledger recorded for it, if any; otherwise the owner of
// addr's type is inferred among the declared providers, as `ubx scan`
// does.
func (r *stackReaders) forResource(ctx context.Context, addr core.Address, recorded *core.ProviderRef) (*stackProvider, error) {
	if r.pool == nil {
		if err := r.launchSingle(ctx); err != nil {
			return nil, err
		}
		return &stackProvider{Reader: r.single, Config: r.singleConfig, Source: r.singleSource}, nil
	}

	source, version := "", ""
	if recorded != nil {
		source, version = recorded.Source, recorded.Version
	} else {
		if r.declared == nil {
			declared, err := declaredProvidersForInference(ctx, r.pool, resolvedProviderVersions(r.cfg))
			if err != nil {
				return nil, err
			}
			r.declared = declared
		}
		winner, err := resolver.InferProvider(r.declared, addr.Type, nil)
		if err != nil {
			return nil, err
		}
		source, version = winner.Source, winner.Version
	}
	app, config, err := r.pool.Get(ctx, source, version)
	if err != nil {
		return nil, err
	}
	reader, ok := app.(core.StateReader)
	if !ok {
		return nil, fmt.Errorf("provider %q cannot read state", source)
	}
	if len(config) == 0 {
		config = json.RawMessage("{}")
	}
	return &stackProvider{Reader: reader, Config: config, Source: source}, nil
}

// launchSingle starts the one provider of a stack that has no table of them,
// if it isn't running yet.
func (r *stackReaders) launchSingle(ctx context.Context) error {
	if r.single != nil {
		return nil
	}
	path, source, version := "", "", ""
	switch {
	case r.cfg.Provider.Path != "":
		path = r.cfg.Provider.Path
	default:
		source, version = r.cfg.Provider.Source, r.cfg.Provider.Version
	}
	bin, _, err := resolveProviderBinary(ctx, path, source, version)
	if err != nil {
		return err
	}
	client, err := provider.Launch(ctx, bin, r.secrets)
	if err != nil {
		return err
	}
	r.single = newStateReader(client.Provider, r.salt, source, r.secrets)
	r.singleSource, r.singleClose = source, client.Close
	return nil
}

func (r *stackReaders) Close() error {
	var errs []error
	if r.pool != nil {
		errs = append(errs, r.pool.Close())
	}
	if r.singleClose != nil {
		errs = append(errs, r.singleClose())
	}
	return errors.Join(errs...)
}
