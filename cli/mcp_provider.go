package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// stackReaders is how ubx reads live resources: through the providers that the
// stack's settings have, each with its own config, and nothing else. No tool and
// no flag names a program or a provider
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md,
// 2026-12-20 amendment, and 0019-no-config-file.md). A resource is read through
// the provider that the ledger recorded for it, or else the one whose schema has
// its type.
type stackReaders struct {
	cfg     *Config
	salt    []byte
	secrets *stackSecrets

	// noSalt is that salt isn't the one the ledger's fingerprints were made
	// with, so none of them can be compared with a live one.
	noSalt bool

	pool     *providerPool
	declared []resolver.DeclaredProvider // see learnTypes
}

// stackProvider is the provider one resource is read through.
type stackProvider struct {
	Reader core.StateReader
	Config json.RawMessage
	Source string

	// Through is what a proposal made from the read records.
	Through *core.ProviderRef

	// RecordedVersion is the version that the ledger recorded, if it is
	// another one than Through has. What differs can come from that.
	RecordedVersion string
}

func newStackReaders(cfg *Config, salt []byte, secrets *stackSecrets) (*stackReaders, error) {
	if err := cfg.checkHasProvider(); err != nil {
		return nil, err
	}
	pool, err := newProviderPool(salt, secrets, cfg)
	if err != nil {
		return nil, err
	}
	return &stackReaders{cfg: cfg, salt: salt, secrets: secrets, pool: pool}, nil
}

// learnTypes starts every provider of the stack and reads which types it has,
// unless that is done already.
func (r *stackReaders) learnTypes(ctx context.Context) error {
	if r.declared != nil {
		return nil
	}
	declared, err := declaredProvidersForInference(ctx, r.pool, declaredProviders(r.cfg))
	if err != nil {
		return err
	}
	r.declared = declared
	return nil
}

// forRecorded returns the provider that addr is read through, given the one the
// ledger recorded for it, at the version the stack has now (atPinnedVersion).
func (r *stackReaders) forRecorded(ctx context.Context, addr core.Address, recorded *core.ProviderRef) (*stackProvider, error) {
	if recorded != nil && recorded.Source == "" {
		// An older ubx made it with a program that it was given by path,
		// which has no name: the same as nothing recorded.
		recorded = nil
	}
	through, err := r.atPinnedVersion(recorded)
	if err != nil {
		return nil, err
	}
	prov, err := r.forResource(ctx, addr, through)
	if err != nil {
		return nil, err
	}
	if through != nil && through.Version != recorded.Version {
		prov.RecordedVersion = recorded.Version
	}
	return prov, nil
}

// forResource returns the provider addr is read through. recorded is the
// provider the ledger recorded for it, if any; otherwise the owner of
// addr's type is inferred among the declared providers, as `ubx scan`
// does.
func (r *stackReaders) forResource(ctx context.Context, addr core.Address, recorded *core.ProviderRef) (*stackProvider, error) {
	source, version := "", ""
	if recorded != nil {
		source, version = recorded.Source, recorded.Version
	} else {
		if err := r.learnTypes(ctx); err != nil {
			return nil, err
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
	now, _ := declaredNow(r.cfg, source)
	return &stackProvider{Reader: reader, Config: config, Source: source, Through: &now}, nil
}

func (r *stackReaders) Close() error { return r.pool.Close() }
