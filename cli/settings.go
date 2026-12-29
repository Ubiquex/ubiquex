package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// The settings of a stack come from its ledger, if that has any, and otherwise
// from .ubx/config (UBI-389, ubiquex-knowledge/decisions/0019-no-config-file.md).
// goBy decides it, and what it returns is a Config in both cases. So nothing
// after it has to know which it was, except for what a text says
// (Config.recorded).

// openStack opens the ledger of a command, and returns the Config that the
// command has to go by (goBy). stack is the one that the command is about,
// from a flag, a plan or a document, or empty for the config's.
func openStack(ctx context.Context, cmd *cobra.Command, ledgerDir, stack string, file *ResolvedConfig) (*core.Ledger, func() error, *Config, error) {
	return openStackAt(ctx, cmd, ledgerDir, stack, cmp.Or(stack, file.Config.Stack), file)
}

// openStackAt is openStack for a ledger that a remote store has under at.
func openStackAt(ctx context.Context, cmd *cobra.Command, ledgerDir, stack, at string, file *ResolvedConfig) (*core.Ledger, func() error, *Config, error) {
	ledger, closeLedger, err := openLedgerForStack(ctx, ledgerDir, at, file.Config)
	if err != nil {
		return nil, nil, nil, err
	}
	cfg, err := goBy(cmd, ledger, stack, file)
	if err != nil {
		closeLedger()
		return nil, nil, nil, err
	}
	return ledger, closeLedger, cfg, nil
}

// goesByIfNamed is what a command goes by (goBy) that opens the ledger later, or
// not at all. A remote store can't be opened without the name of a stack, and
// then it is the config. other is a name to try if nothing else says one.
func goesByIfNamed(cmd *cobra.Command, ledgerDir, stack, other string, file *ResolvedConfig) (*Config, error) {
	at := cmp.Or(stack, file.Config.Stack, other)
	if at == "" && file.Config.Ledger.remote() {
		return file.Config, nil
	}
	_, closeLedger, cfg, err := openStackAt(cmd.Context(), cmd, ledgerDir, stack, at, file)
	if err != nil {
		return nil, err
	}
	return cfg, closeLedger()
}

// goBy is what the commands take a stack's settings from: ledger's own if it
// has any, and otherwise file, as it is. Settings in a ledger count alone.
// Nothing in the file, no flag and no other name of the stack can say something
// else beside them.
func goBy(cmd *cobra.Command, ledger *core.Ledger, stack string, file *ResolvedConfig) (*Config, error) {
	return goByWith(ledger, stack, file, func(of string) (*ResolvedConfig, error) { return file, refuseProviderFlags(cmd, of) })
}

// goByWith is goBy without a command, for `ubx mcp`. beside is asked only if
// the ledger has settings, of the stack it is given. It returns the file that
// has to agree with them, or refuses what else is given beside them.
func goByWith(ledger *core.Ledger, stack string, file *ResolvedConfig, beside func(stack string) (*ResolvedConfig, error)) (*Config, error) {
	from, err := ledger.SettingsOfLedger()
	if err != nil {
		return nil, err
	}
	if from == nil {
		return file.Config, nil
	}
	of, settings := from.Stack, &from.Settings.After
	if stack != "" && stack != of {
		return nil, fmt.Errorf("this is the ledger of the stack %q, and no other stack can use it. The stack given is %q", of, stack)
	}
	if file, err = beside(of); err != nil {
		return nil, err
	}
	if says := differsFromSettings(of, settings, file); says != "" {
		return nil, fmt.Errorf("the ledger has the settings of the stack %q, and a config file says something else. The ledger is right. %s. "+
			"Remove from the file what is named here: ubx takes none of it from there any more. To change a setting, propose new settings, with the plan tool of ubx mcp, and have them approved", of, says)
	}
	cfg := settingsConfig(of, settings, file.Config)
	cfg.settingsFrom = from.ID
	return cfg, nil
}

// settingsConfig is s as the Config that the rest of ubx works with. Where the
// ledger is, and other ledgers are, is no setting, and comes from file.
func settingsConfig(stack string, s *core.StackSettings, file *Config) *Config {
	cfg := &Config{
		recorded:            true,
		Stack:               stack,
		KnownDependents:     s.KnownDependents,
		Ledger:              file.Ledger,
		Providers:           map[string]map[string]any{},
		ThirdpartyProviders: map[string]string{},
		ProviderConfigs:     map[string]map[string]any{},
		Secrets:             map[string]SecretSource{},
	}
	for _, p := range s.Providers {
		if p.Kind == core.ProviderUbx {
			cfg.Providers[p.Name] = map[string]any{"source": p.Source, "version": p.Version}
			continue
		}
		cfg.ThirdpartyProviders[p.Source] = p.Version
		if len(p.Config) > 0 {
			cfg.ProviderConfigs[p.Source] = p.Config
		}
	}
	for _, name := range s.Secrets {
		cfg.Secrets[name] = SecretSource{Env: core.SecretVariable(name)}
	}
	if s.K8sAudit != nil {
		cfg.K8sAudit = K8sAuditConfig{Cluster: s.K8sAudit.Cluster, Region: s.K8sAudit.Region, LogGroup: s.K8sAudit.LogGroup}
	}
	return cfg
}

// providerFlags name a provider, or say how it is set up.
var providerFlags = []string{"provider", "source", "provider-version", "provider-config", "reverify-with", "reverify-source", "reverify-provider-version"}

func refuseProviderFlags(cmd *cobra.Command, stack string) error {
	var given []string
	for _, name := range providerFlags {
		if cmd.Flags().Changed(name) {
			given = append(given, "--"+name)
		}
	}
	if len(given) == 0 {
		return nil
	}
	return fmt.Errorf("%s can't be used here: the ledger of the stack %q has its settings, and they alone say which providers it has, at which version, and how each is set up. "+
		"To run a program of your own in the place of a release, for development or a test, put it in a mirror (UBX_PROVIDER_MIRROR, UBX_SCHEMA_MIRROR, UBX_DYNAMIC_PROVIDER_MIRROR)", strings.Join(given, ", "), stack)
}

// differsFromSettings says what file has about a stack that is not what its
// settings in the ledger say, with the file that has it, or "". A file can say
// the same or nothing. No value of a provider's setting is repeated, nor one
// from the secrets table: somebody may have put a secret there.
func differsFromSettings(stack string, s *core.StackSettings, file *ResolvedConfig) string {
	d := settingsDiff{file: file, says: map[string][]string{}}
	tree := file.tree
	providers := map[string]core.SettingsProvider{}
	for _, p := range s.Providers {
		providers[p.RecordedName()] = p
	}
	// terraform is the provider that a file means with a source.
	terraform := func(source string) (core.SettingsProvider, bool) {
		p, ok := providers[source]
		return p, ok && p.Kind == core.ProviderTerraform
	}

	d.text("stack", tree["stack"], stack)

	single, _ := tree["provider"].(genericTree)
	if path := single["path"]; path != nil && path != "" {
		d.add("provider.path", "it names a program on this computer, and that can't be a setting of a stack")
	}
	one, known := core.SettingsProvider{}, false
	if source, _ := single["source"].(string); source == "" {
		d.text("provider.version", single["version"], "")
	} else if one, known = terraform(source); known {
		d.text("provider.version", single["version"], one.Version)
	} else {
		d.add("provider.source", noSuchProvider)
	}
	if set, _ := tree["provider_config"].(genericTree); known {
		d.settings("provider_config", set, one.Config)
	} else if len(set) > 0 {
		d.add("provider_config", "no provider is named for it")
	}

	own, _ := tree["providers"].(genericTree)
	for _, name := range sortedKeys(own) {
		at := joinProvenancePath("providers", name)
		p, ok := providers[name]
		if !ok || p.Kind != core.ProviderUbx {
			d.add(at, noSuchProvider)
			continue
		}
		entry, _ := own[name].(genericTree)
		for _, k := range sortedKeys(entry) {
			key := joinProvenancePath(at, k)
			switch source, isText := entry[k].(string); {
			case k == "source" && isText:
				d.text(key, strings.TrimPrefix(source, "github.com/"), strings.TrimPrefix(p.Source, "github.com/"))
			case k == "version":
				d.text(key, entry[k], p.Version)
			default:
				d.add(key, "the settings have only a source and a version for a provider of ubx's own")
			}
		}
	}
	pins, _ := tree["thirdparty_providers"].(genericTree)
	for _, source := range sortedKeys(pins) {
		at := joinProvenancePath("thirdparty_providers", source)
		if p, ok := terraform(source); ok {
			d.text(at, pins[source], p.Version)
		} else {
			d.add(at, noSuchProvider)
		}
	}
	configs, _ := tree["provider_configs"].(genericTree)
	for _, source := range sortedKeys(configs) {
		at := joinProvenancePath("provider_configs", source)
		set, _ := configs[source].(genericTree)
		if p, ok := providers[source]; ok {
			d.settings(at, set, p.Config)
		} else {
			d.add(at, noSuchProvider)
		}
	}

	if dependents := file.Config.KnownDependents; len(dependents) > 0 {
		dependents = slices.Compact(slices.Sorted(slices.Values(dependents)))
		if !slices.Equal(dependents, s.KnownDependents) {
			d.add("known_dependents", "the settings have other ones")
		}
	}

	var audit core.K8sAudit
	if s.K8sAudit != nil {
		audit = *s.K8sAudit
	}
	table, _ := tree["k8s_audit"].(genericTree)
	d.text("k8s_audit.cluster", table["cluster"], audit.Cluster)
	d.text("k8s_audit.region", table["region"], audit.Region)
	d.text("k8s_audit.log_group", table["log_group"], audit.LogGroup)

	for _, name := range secretNames(file.Config) {
		at := joinProvenancePath("secrets", name)
		if slices.Contains(s.Secrets, name) {
			d.add(at, "its value comes from the environment variable "+core.SecretVariable(name)+" now, whatever the file says")
		} else {
			d.add(at, "the settings have no secret with this name")
		}
	}
	return d.String()
}

const noSuchProvider = "the settings have no such provider"

// settingsDiff collects what differs, by the file that has it.
type settingsDiff struct {
	file *ResolvedConfig
	says map[string][]string
}

func (d *settingsDiff) add(key, why string) {
	from := d.file.Provenance[key]
	for _, k := range sortedProvenance(d.file.Provenance) {
		if from == "" && strings.HasPrefix(k, key+".") {
			from = d.file.Provenance[k]
		}
	}
	if from == "" { // an empty table, which has no key to say it
		from = "the config file"
	}
	d.says[from] = append(d.says[from], key+" ("+why+")")
}

func sortedProvenance(p Provenance) []string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// text compares what ubx reads as a string. An empty one says nothing.
func (d *settingsDiff) text(key string, has any, want string) {
	if has == nil || has == "" || has == want {
		return
	}
	if want == "" {
		d.add(key, "the settings have none")
		return
	}
	d.add(key, "the settings have "+strconv.Quote(want))
}

// settings compares the settings of a provider, down to each value. Tables in
// it can say less than the ledger does.
func (d *settingsDiff) settings(at string, has genericTree, want map[string]any) {
	for _, k := range sortedKeys(has) {
		key := joinProvenancePath(at, k)
		inner, isTable := has[k].(genericTree)
		wanted, present := want[k]
		wantInner, wantTable := wanted.(map[string]any)
		switch {
		case !present:
			d.add(key, "the settings have none")
		case isTable && wantTable:
			d.settings(key, inner, wantInner)
		case !sameValue(has[k], wanted):
			d.add(key, "the settings have another value")
		}
	}
}

func sameValue(a, b any) bool {
	canonical := func(v any) string {
		raw, err := json.Marshal(v)
		if err == nil {
			raw, err = core.CanonicalJSONBytes(raw)
		}
		if err != nil {
			return ""
		}
		return string(raw)
	}
	x := canonical(a)
	return x != "" && x == canonical(b)
}

func (d *settingsDiff) String() string {
	var files []string
	for file := range d.says {
		files = append(files, file)
	}
	sort.Strings(files)
	for i, file := range files {
		files[i] = file + " differs in " + strings.Join(d.says[file], ", ")
	}
	return strings.Join(files, ". ")
}

// settingsUsed is what a person is told once settings are recorded.
const settingsUsed = "The settings are in effect: ubx goes by them from now on, and a server that runs (ubx mcp) does from its next call."

// fileInTheWay is what a person is told if a config file says something else
// than the settings of p, which are recorded, or "".
func fileInTheWay(p *core.Proposal, file *ResolvedConfig) string {
	says := differsFromSettings(p.Stack, &p.Settings.After, file)
	if says == "" {
		return ""
	}
	return "A config file says something else, and nothing that needs the settings runs until that is gone. " + says + ". Remove from the file what is named here."
}

// noteNewSettings says so if p has settings, and which config file is in the
// way of the next command.
func noteNewSettings(out io.Writer, p *core.Proposal, file *ResolvedConfig) {
	if p.Kind != core.KindSettings || p.Settings == nil {
		return
	}
	fmt.Fprintln(out, settingsUsed)
	if says := fileInTheWay(p, file); says != "" {
		fmt.Fprintln(out, says)
	}
}

// errNoProviderInSettings is that nothing can be read or changed yet.
var errNoProviderInSettings = errors.New("the stack's settings have no provider. Propose settings with one, with the plan tool of ubx mcp, and have them approved")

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
