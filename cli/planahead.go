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
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/provider"
)

// A provider is asked about each modify of a plan before anybody can approve it
// (ADR 0024). The apply asks again (executor.Ship).

// aheadPlanner is an executor.Applier that can be asked while a change is planned,
// see stateReaderAdapter.PlanAhead.
type aheadPlanner interface {
	PlanAhead(ctx context.Context, resourceSchema any, typeName string, prior, planned json.RawMessage) (replace []string, err error)
}

// offers is the part of an executor.Applier that says what it offers.
type offers interface {
	Schema(ctx context.Context) (providerSchema any, resourceSchemas map[string]any, err error)
}

// errRefusedAhead is for a change that the provider refuses while it is planned.
var errRefusedAhead = errors.New("nothing was planned")

// startedProviders has the providers that one command or one call to plan started
// for their schema, so that none is started again to be asked about the change. A
// nil one keeps none, and each is stopped as soon as it gave its schema.
type startedProviders struct {
	secrets *stackSecrets
	running map[string]executor.Applier // by the name that the ledger has
	closers []io.Closer
}

// keep takes over client, which gave schemas, and reports whether it did. prefix is
// ownSourcePrefix for one of ubx's own.
func (s *startedProviders) keep(prefix, name string, client *provider.Client, schemas *provider.Schemas) bool {
	if s == nil {
		return false
	}
	if s.running == nil {
		s.running = map[string]executor.Applier{}
	}
	s.running[name] = newApplier(&askedOnce{Provider: client.Provider, said: schemas}, nil, prefix+name, s.secrets)
	s.closers = append(s.closers, client)
	return true
}

func (s *startedProviders) Close() {
	for _, c := range s.closers {
		_ = c.Close()
	}
}

// askAhead asks the providers of p, a plan made for l, about each of its modifies.
// It refuses p if one of them can't be made. p says of each that no provider could
// be asked about.
func askAhead(ctx context.Context, l *core.Ledger, cfg *Config, started *startedProviders, kept *schemaCache, p *core.Proposal) error {
	if p.Kind != core.KindChange || len(p.Delta.Modifies) == 0 {
		return nil // what undoes a change is asked about where it was read
	}
	// A provider that is slow must not take all the time that the rest of the plan
	// needs.
	asking, cancel := ctx, func() {}
	if end, ok := ctx.Deadline(); ok {
		asking, cancel = context.WithTimeout(ctx, time.Until(end)*3/4)
	}
	defer cancel()

	bySource := map[string][]core.Modification{}
	for _, m := range p.Delta.Modifies {
		if m.Provider != nil && len(m.Before)+len(m.After) > 0 {
			bySource[m.Provider.Source] = append(bySource[m.Provider.Source], m)
		}
	}
	var refused []string
	for _, source := range slices.Sorted(maps.Keys(bySource)) {
		app, done, err := askable(asking, cfg, started, kept, bySource[source][0].Provider)
		for _, m := range bySource[source] {
			var asked bool
			if err == nil {
				state, _, err := l.FoldState(m.Target)
				if err != nil {
					done()
					return err
				}
				asked, err = modifyAhead(asking, app, state, m)
				if err != nil {
					refused = append(refused, err.Error())
				}
			}
			if !asked {
				p.Resolution.Inputs = append(p.Resolution.Inputs, core.NotAsked(m.Target, source))
			}
		}
		if err == nil {
			done()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(refused) > 0 {
		return fmt.Errorf("%w: %s", errRefusedAhead, strings.Join(refused, "; "))
	}
	return nil
}

// askable is the provider ref, running and ready to be asked. ubx's own need no
// login for that, only their settings if they have any. done stops it if it was
// started here.
func askable(ctx context.Context, cfg *Config, started *startedProviders, kept *schemaCache, ref *core.ProviderRef) (app executor.Applier, done func(), err error) {
	_, own := cfg.Providers[ref.Source]
	done = func() {}
	// Only this one, so that a secret that another one needs is not looked for.
	only := *cfg
	only.ProviderConfigs = map[string]map[string]any{}
	if config, ok := cfg.ProviderConfigs[ref.Source]; ok {
		only.ProviderConfigs[ref.Source] = config
	}
	pool, err := newProviderPool(nil, started.secrets, &only, kept)
	if err != nil {
		return nil, nil, err
	}
	app = started.running[ref.Source]
	config := pool.configs[ref.Source]
	if app == nil {
		done = func() { _ = pool.Close() }
		if app, config, err = pool.Get(ctx, ref.Source, ref.Version); err != nil {
			done()
			return nil, nil, err
		}
	}
	if own && config == nil {
		return app, done, nil
	}
	if config == nil {
		config = json.RawMessage("{}")
	}
	schema, _, err := app.Schema(ctx)
	if err == nil {
		err = app.Configure(ctx, schema, config)
	}
	if err != nil {
		done()
		return nil, nil, err
	}
	return app, done, nil
}

// modifyAhead asks app about m, a modify of a resource whose state is state. err is
// for a change that can't be made. asked is false if app gave no answer.
func modifyAhead(ctx context.Context, app offers, state json.RawMessage, m core.Modification) (asked bool, err error) {
	planner, ok := app.(aheadPlanner)
	if !ok {
		return false, nil
	}
	_, schemas, err := app.Schema(ctx)
	if err != nil {
		return false, nil
	}
	planned, err := core.ApplyAfter(state, m)
	if err != nil {
		return false, nil
	}
	replace, err := planner.PlanAhead(ctx, schemas[m.Target.Type], m.Target.Type, state, planned)
	var refused *executor.TerminalError
	switch {
	case errors.As(err, &refused):
		return true, fmt.Errorf("the provider refuses the change of %s: %w", m.Target, err)
	case err != nil:
		return false, nil
	case len(replace) > 0:
		return true, errors.New(core.NeedsNewResource(m.Target, replace))
	}
	return true, nil
}

// undoAhead is askAhead for p, a drift_revert that was made from observed, what a
// read through reader gave.
func undoAhead(ctx context.Context, reader core.StateReader, source string, observed json.RawMessage, p *core.Proposal) error {
	for _, m := range p.Delta.Modifies {
		asked, err := modifyAhead(ctx, reader, observed, m)
		if err != nil {
			return fmt.Errorf("%w: %w", errRefusedAhead, err)
		}
		if !asked {
			p.Resolution.Inputs = append(p.Resolution.Inputs, core.NotAsked(m.Target, source))
		}
	}
	return ctx.Err()
}

// notAskedNext tells the agent about the providers that were not asked.
func notAskedNext(inputs []core.ResolutionInput) string {
	each := notAsked(inputs)
	if len(each) == 0 {
		return ""
	}
	return "The provider of each of these " + core.WhyNotAsked + ": " + shortList(each, ", ", "the approval page has") + ". Tell the human. "
}

func notAskedNote(p *core.Proposal) string {
	each := notAsked(p.Resolution.Inputs)
	if len(each) == 0 {
		return ""
	}
	return "the provider of each of these " + core.WhyNotAsked + ": " + strings.Join(each, ", ")
}

func notAsked(inputs []core.ResolutionInput) []string {
	var each []string
	for _, in := range inputs {
		if in.WasNotAsked() {
			each = append(each, in.Resource+" ("+in.From+")")
		}
	}
	return each
}
