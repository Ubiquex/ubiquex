package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
)

// Config is the settings of a stack as the rest of ubx works with them. They are
// in its ledger, and nowhere else
// (ubiquex-knowledge/decisions/0019-no-config-file.md). Without any it has the
// name of the stack at most, and its ledger has nothing in it.
type Config struct {
	Stack           string
	KnownDependents []string // the ledgers of stacks that may need a resource of this one
	Secrets         []string // the names of the secrets that a change can refer to
	K8sAudit        core.K8sAudit

	// Providers are ubx's own, by their names, each with its source and its
	// version. ThirdpartyProviders has the version of each from a Terraform
	// registry, by its source. ProviderConfigs has how each of both is set up, by
	// the name that the ledger has for it.
	Providers           map[string]map[string]any
	ThirdpartyProviders map[string]string
	ProviderConfigs     map[string]map[string]any

	// settingsFrom is the proposal that has these settings, or "" if the ledger
	// has nothing in it.
	settingsFrom string
}

// goBy is what everything takes a stack's settings from: ledger, which can have
// nothing in it. stack is the name that something else gives the stack, or "".
func goBy(ledger *core.Ledger, stack string) (*Config, error) {
	from, err := ledger.Settings()
	if err != nil {
		return nil, err
	}
	if from == nil {
		return &Config{Stack: stack}, nil
	}
	if stack != "" && stack != from.Stack {
		return nil, fmt.Errorf("this is the ledger of the stack %q, and no other stack can use it. The stack given is %q", from.Stack, stack)
	}
	cfg := settingsConfig(from.Stack, &from.Settings.After)
	cfg.settingsFrom = from.ID
	return cfg, nil
}

// settingsConfig is s as the Config that the rest of ubx works with.
func settingsConfig(stack string, s *core.StackSettings) *Config {
	cfg := &Config{
		Stack:               stack,
		KnownDependents:     s.KnownDependents,
		Secrets:             append([]string{}, s.Secrets...),
		Providers:           map[string]map[string]any{},
		ThirdpartyProviders: map[string]string{},
		ProviderConfigs:     map[string]map[string]any{},
	}
	for _, p := range s.Providers {
		if p.Kind == core.ProviderUbx {
			cfg.Providers[p.Name] = ownParams(p)
		} else {
			cfg.ThirdpartyProviders[p.Source] = p.Version
		}
		if len(p.Config) > 0 {
			cfg.ProviderConfigs[p.RecordedName()] = p.Config
		}
	}
	if s.K8sAudit != nil {
		cfg.K8sAudit = *s.K8sAudit
	}
	return cfg
}

// settingsUsed is what a person is told once settings are recorded.
const settingsUsed = "The settings are in effect: ubx goes by them from now on, and a server that runs (ubx mcp) does from its next call."

// noteNewSettings says so if p has settings.
func noteNewSettings(out io.Writer, p *core.Proposal) {
	if p.Kind == core.KindSettings {
		fmt.Fprintln(out, settingsUsed)
	}
}

// errNoProviderInSettings is that nothing can be read or changed yet.
var errNoProviderInSettings = errors.New("the stack's settings have no provider. Propose settings with one, with the plan tool of ubx mcp, and have them approved")

// checkHasProvider refuses a stack without a provider, before anything is
// downloaded or started.
func (cfg *Config) checkHasProvider() error {
	switch {
	case cfg.settingsFrom == "":
		return fmt.Errorf("stack %s has no provider: its ledger has nothing in it. Call plan with settings first, and have the human approve it: %s", cmp.Or(cfg.Stack, "<name>"), settingsInputShape)
	case len(cfg.ThirdpartyProviders)+len(cfg.Providers) == 0:
		return errNoProviderInSettings
	}
	return nil
}

// noSettingsError refuses a ledger with nothing in it.
type noSettingsError struct {
	at    ledgerPlace
	stack string // or "" if nothing says
}

func (e *noSettingsError) Error() string {
	at := e.at.arg()
	return fmt.Sprintf("the ledger at %s has nothing in it. It begins with the settings of the stack, which say which providers it has, and nothing is downloaded or started before they are approved. "+
		"To propose them, run `ubx init --ledger %s --name %s --provider <source>`, for example with ubiquex/aws, or connect an AI agent to `ubx mcp --serve %s` and have it plan them", e.at, at, cmp.Or(e.stack, "<name>"), at)
}

// writeSettings writes what the approval page says about the settings that p
// changes, if it changes any.
func writeSettings(out io.Writer, p *core.Proposal) error {
	if p.Settings == nil {
		return nil
	}
	lines, err := core.SettingsText(p.Settings, p.Stack)
	if err != nil {
		return err
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
	return nil
}
