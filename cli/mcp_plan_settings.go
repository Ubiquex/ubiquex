package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// The kind of the plan tool that changes what a stack is (UBI-383). The agent
// says what should change, and the proposal has the complete settings before and
// after. Which versions there are is looked up. Nothing is downloaded or started
// for a provider before a person has approved it.

// settingsInputShape is the member settings in the words a refusal shows it.
const settingsInputShape = `{"providers": {"<publisher>/<name>": {"version": "1.2.3", "config": {...}}, "<name of one of ubx's own>": {"version": "1.2.3"}, "<one to take away>": null}, ` +
	`"secrets": {"add": ["<name>"], "remove": ["<name>"]}, "known_dependents": {"add": ["<ledger>"], "remove": ["<ledger>"]}, "k8s_audit": {"cluster": "...", "region": "...", "log_group": "..."}}`

type planSettingsInput struct {
	Providers       map[string]json.RawMessage `json:"providers"`
	Secrets         namesChange                `json:"secrets"`
	KnownDependents namesChange                `json:"known_dependents"`
	K8sAudit        json.RawMessage            `json:"k8s_audit"`
}

type namesChange struct {
	Add    []string `json:"add"`
	Remove []string `json:"remove"`
}

// settingsProviderJSON is a provider as plan takes it and state shows it.
type settingsProviderJSON struct {
	Source  string                `json:"source,omitempty"` // only of ubx's own
	Version string                `json:"version,omitempty"`
	Config  core.ProviderSettings `json:"config,omitempty"`
}

// ownPublisher has the schemas of ubx's own providers.
const ownPublisher = "ubiquex"

// decodeSettings reads raw strictly into v, which a member of settings is.
func decodeSettings(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// planSettings works out the settings that raw makes of those the stack has now.
func planSettings(ctx context.Context, l *core.Ledger, st *stackInCall, raw map[string]any, summary string) (*core.Proposal, string, error) {
	in, err := settingsFromTool(raw)
	if err != nil {
		return nil, "", err
	}
	from, err := l.SettingsOfLedger()
	if err != nil {
		return nil, "", err
	}
	if settingsID(from) != st.Cfg.settingsFrom {
		return nil, "", errSettingsChanged
	}
	before := core.StackSettings{}
	if from != nil {
		before = from.Settings.After
	}
	after, ask, err := in.applyTo(before)
	if err != nil {
		return nil, "", err
	}
	unchanged := &errNothingToPlan{"No plan was made: stack " + st.Name + " has these settings already, so there is nothing to approve. state shows them."}
	if from == nil && len(after.Providers)+len(after.Secrets)+len(after.KnownDependents) == 0 && after.K8sAudit == nil {
		return nil, "", errors.New("settings has nothing in it, and these would be the stack's first settings. They need at least a provider: " + settingsInputShape)
	}
	// All that can be refused without asking anybody is, with a version that
	// could be there in the place of one that has to be looked up.
	for _, a := range ask {
		after.Providers[a.i].Version = "0.0.0"
	}
	p, err := l.ProposeSettings(st.Name, after, summary)
	if errors.Is(err, core.ErrSettingsUnchanged) {
		return nil, "", unchanged
	}
	if err != nil || len(ask) == 0 {
		return p, "", err
	}
	note, err := chooseVersions(ctx, after.Providers, ask, st.set.askVersionsFor)
	if err != nil {
		return nil, "", err
	}
	p, err = l.ProposeSettings(st.Name, after, summary)
	if errors.Is(err, core.ErrSettingsUnchanged) {
		return nil, "", unchanged
	}
	return p, note, err
}

func settingsFromTool(raw map[string]any) (*planSettingsInput, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	var in planSettingsInput
	if err := decodeSettings(b, &in); err != nil {
		return nil, fmt.Errorf("settings: %w. It takes %s", err, settingsInputShape)
	}
	return &in, nil
}

// askedVersion is a provider whose version has to be looked up, by its place
// among the settings. want is the one that was given, or empty.
type askedVersion struct {
	i    int
	want string
}

// applyTo is before with what in changes, and the providers whose version has to
// be looked up: those that are new or get another one. What in does not name
// stays.
func (in *planSettingsInput) applyTo(before core.StackSettings) (after core.StackSettings, ask []askedVersion, err error) {
	providers := map[string]core.SettingsProvider{}
	for _, p := range before.Providers {
		providers[p.RecordedName()] = p
	}
	wanted, named := map[string]string{}, map[string]string{}
	for _, given := range slices.Sorted(maps.Keys(in.Providers)) {
		name := recordedNameOf(given, providers)
		if other, twice := named[name]; twice {
			return after, nil, fmt.Errorf("settings.providers has %s twice, as %q and %q", name, other, given)
		}
		named[name] = given
		was, there := providers[name]
		if string(in.Providers[given]) == "null" {
			if !there {
				return after, nil, fmt.Errorf("settings.providers takes %q away, and the stack does not have it. It has %s", given, listed(slices.Sorted(maps.Keys(providers))))
			}
			delete(providers, name)
			continue
		}
		p, want, err := changedProvider(name, was, there, in.Providers[given])
		if err != nil {
			return after, nil, err
		}
		if !there || p.Source != was.Source || want != "" && want != was.Version {
			wanted[name] = want
		}
		providers[name] = p
	}
	for i, name := range slices.Sorted(maps.Keys(providers)) {
		after.Providers = append(after.Providers, providers[name])
		if want, ok := wanted[name]; ok {
			ask = append(ask, askedVersion{i, want})
		}
	}
	if after.Secrets, err = in.Secrets.applyTo("secrets", before.Secrets); err != nil {
		return after, nil, err
	}
	for _, ref := range in.KnownDependents.Add {
		if !strings.Contains(ref, "://") && !filepath.IsAbs(ref) {
			return after, nil, fmt.Errorf("settings.known_dependents has %q. It has to be the whole address of a ledger, as stacks returns it: a directory from the root on, or the address of a remote store", ref)
		}
	}
	if after.KnownDependents, err = in.KnownDependents.applyTo("known_dependents", before.KnownDependents); err != nil {
		return after, nil, err
	}
	after.K8sAudit = before.K8sAudit
	switch raw := string(in.K8sAudit); raw {
	case "":
	case "null":
		after.K8sAudit = nil
	default:
		audit := core.K8sAudit{}
		if before.K8sAudit != nil {
			audit = *before.K8sAudit
		}
		if err := decodeSettings(in.K8sAudit, &audit); err != nil {
			return after, nil, fmt.Errorf("settings.k8s_audit: %w. It takes {\"cluster\": \"...\", \"region\": \"...\", \"log_group\": \"...\"}, or null to take it away", err)
		}
		after.K8sAudit = &audit
	}
	return after, ask, nil
}

// recordedNameOf is what the settings call the provider that an agent calls
// given. One of Terraform's can be written with the registry in front, and is
// the same one.
func recordedNameOf(given string, providers map[string]core.SettingsProvider) string {
	if _, there := providers[given]; there {
		return given
	}
	for _, host := range []string{"registry.terraform.io/", core.ProviderRegistry + "/"} {
		if name, ok := strings.CutPrefix(given, host); ok {
			return name
		}
	}
	return given
}

// changedProvider is the provider called name with what raw says about it. want
// is the version that raw has. A name with a / in it is the source of one of
// Terraform's, and one without is the name of one of ubx's own.
func changedProvider(name string, was core.SettingsProvider, there bool, raw json.RawMessage) (p core.SettingsProvider, want string, err error) {
	const takes = `It takes {"version": "...", "config": {...}}, or null to take the provider away`
	var given struct {
		Source  string          `json:"source"`
		Version *string         `json:"version"`
		Config  json.RawMessage `json:"config"`
	}
	if err := decodeSettings(raw, &given); err != nil {
		return p, "", fmt.Errorf("settings.providers, %q: %w. %s. A program on this computer can't be named", name, err, takes)
	}
	p = was
	if !there {
		p = core.SettingsProvider{Kind: core.ProviderUbx, Name: name, Source: ownPublisher + "/" + name}
		if strings.Contains(name, "/") {
			p = core.SettingsProvider{Kind: core.ProviderTerraform, Source: name}
		}
	}
	switch {
	case given.Source == "" || given.Source == p.Source:
	case p.Kind == core.ProviderTerraform:
		return p, "", fmt.Errorf("settings.providers, %q: it has the source %q. Terraform's provider is called by its source, so leave source out, or use the other one in the place of %q", name, given.Source, name)
	default:
		p.Source = given.Source
	}
	if given.Version != nil {
		want = strings.TrimPrefix(strings.TrimSpace(*given.Version), "v")
	}
	if len(given.Config) > 0 {
		p.Config = nil
		if err := json.Unmarshal(given.Config, &p.Config); err != nil {
			return p, "", fmt.Errorf("settings.providers, %q: config is not an object. %s", name, takes)
		}
	}
	return p, want, nil
}

// applyTo is names with what c adds and without what it removes.
func (c namesChange) applyTo(what string, names []string) ([]string, error) {
	for _, name := range c.Remove {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("settings.%s removes %q, and the settings do not have it. They have %s", what, name, listed(names))
		}
		if slices.Contains(c.Add, name) {
			return nil, fmt.Errorf("settings.%s both adds and removes %q", what, name)
		}
	}
	out := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(c.Remove, n) })
	out = append(out, c.Add...)
	slices.Sort(out)
	return slices.Compact(out), nil
}

func listed(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// askVersionsFor is how long the places that have providers may take to say
// which versions there are.
const askVersionsFor = 20 * time.Second

// chooseVersions looks up the versions of those of providers that ask has, all
// at once, and writes them in. note is for the agent, on what was found.
func chooseVersions(ctx context.Context, providers []core.SettingsProvider, ask []askedVersion, within time.Duration) (note string, err error) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	notes, wrong := make([]string, len(ask)), make([]error, len(ask))
	var all sync.WaitGroup
	for n, a := range ask {
		all.Go(func() {
			p := &providers[a.i]
			p.Version, notes[n], wrong[n] = chooseVersion(ctx, *p, a.want)
		})
	}
	all.Wait()
	var refused []string
	for _, err := range wrong {
		if err != nil {
			refused = append(refused, err.Error())
		}
	}
	if len(refused) > 0 {
		return "", errors.New(strings.Join(refused, ". "))
	}
	return strings.Join(notes, ""), nil
}

// chooseVersion is the version of p to write into the plan: want if that is
// there, and the newest if nobody wants one.
func chooseVersion(ctx context.Context, p core.SettingsProvider, want string) (version, note string, err error) {
	name, at := p.RecordedName(), core.ProviderRegistry
	var versions []string
	if p.Kind == core.ProviderUbx {
		src, err := provider.ParseSchemaSource(p.Source)
		if err != nil {
			return "", "", err
		}
		at = "github.com/" + src.Namespace + "/" + core.ProviderSchemaRepo + src.Type
		asked := want
		if !core.ExactVersion(want) {
			asked = "" // it becomes part of an address
		}
		if versions, err = provider.SchemaVersions(ctx, src, asked, askForVersionsAt()...); errors.Is(err, provider.ErrNotPublished) && len(versions) == 0 {
			hint := ""
			if src.Namespace == ownPublisher {
				hint = fmt.Sprintf(". A name without a / in it is a provider of ubx's own. For one of Terraform's, put the publisher in front, as in hashicorp/%s", name)
			}
			return "", "", fmt.Errorf("there is no provider %s of ubx's own: %s has no schema for it%s", name, at, hint)
		} else if err != nil {
			return unasked(name, at, want, versions, err)
		}
	} else {
		src, err := provider.ParseSource(p.Source)
		if err != nil {
			return "", "", err
		}
		if versions, err = provider.Versions(ctx, src, askForVersionsAt()...); errors.Is(err, provider.ErrNotPublished) && len(versions) == 0 {
			return "", "", fmt.Errorf("there is no provider %s at %s, where ubx downloads Terraform's. Look at how its publisher and its name are written", name, at)
		} else if err != nil && !errors.Is(err, provider.ErrNotPublished) {
			return unasked(name, at, want, versions, err)
		}
	}
	return pickVersion(name, at, want, versions)
}

// pickVersion is chooseVersion once versions are all that there are.
func pickVersion(name, at, want string, versions []string) (version, note string, err error) {
	if want == "" {
		version = provider.Newest(versions)
		return version, fmt.Sprintf("You gave no version of %s, and the plan has the newest one, %s. ", name, version), nil
	}
	if !slices.Contains(versions, want) {
		return "", "", fmt.Errorf("there is no version %q of %s. The newest ones at %s are %s", want, name, at, strings.Join(newestOf(versions), ", "))
	}
	return want, "", nil
}

// newestOf is the newest few of versions, releases if there are any.
func newestOf(versions []string) []string {
	const few = 5
	releases := slices.DeleteFunc(slices.Clone(versions), func(v string) bool { return strings.Contains(v, "-") })
	if len(releases) == 0 {
		releases = versions
	}
	return releases[:min(few, len(releases))]
}

// unasked is chooseVersion if at could not be asked. mirrored are the versions
// that are on this machine.
func unasked(name, at, want string, mirrored []string, why error) (version, note string, err error) {
	if errors.Is(why, context.DeadlineExceeded) {
		why = errors.New("it did not answer in time")
	}
	switch {
	case slices.Contains(mirrored, want):
		return want, "", nil
	case want == "" && len(mirrored) > 0:
		version = provider.Newest(mirrored)
		return version, fmt.Sprintf("You gave no version of %s, and %s could not be asked for the newest one (%v). The plan has %s, the newest in the mirror on this machine. Tell the human. ", name, at, why, version), nil
	case want == "":
		return "", "", fmt.Errorf("%s could not be asked which versions there are of %s (%w). Give an exact version: then the plan is made without asking", at, name, why)
	case !core.ExactVersion(want):
		return "", "", fmt.Errorf("%q is not an exact version of %s, such as 1.2.3, and %s could not be asked which ones there are (%w)", want, name, at, why)
	}
	return want, fmt.Sprintf("Tell the human before they approve: nobody checked that %s has a version %s, because %s could not be asked (%v). If there is none, nothing that needs this provider works until the settings are changed again. ", name, want, at, why), nil
}

// settingsNext is what next says of a plan that changes the stack's settings, on
// what follows from them: the secrets that have no value here, the approved
// changes that nothing applies then, and the config file that is in the way.
func (st *servedStack) settingsNext(p *core.Proposal, stopped []core.UnappliedChange, notSet []string) string {
	next := ""
	if p.FirstSettings() {
		next += fmt.Sprintf("Tell the human: this starts a new stack, called %s, at %s. It keeps that name for good. If they want another one, plan it again with that. ", p.Stack, st.Root)
	}
	if len(notSet) > 0 {
		next += "Tell the human: the settings have " + withoutValue(notSet, true) + ". What needs it is refused until this server has been restarted with it. A restart loses a plan that is still waiting, so do that after the approval. "
	}
	if len(stopped) > 0 {
		var each []string
		for _, u := range stopped {
			each = append(each, fmt.Sprintf("proposal %s is to %s %s", u.ProposalID, u.Op, u.Address))
		}
		next += "Tell the human before they approve: these approved changes have not been applied yet, and apply refuses them once these settings are approved, because the stack then has another version of their provider or does not have it: " +
			strings.Join(each, "; ") + ". Apply them first, or plan them again afterwards. "
	}
	if file, err := st.fileNow(); err == nil {
		if says := fileInTheWay(p, file); says != "" {
			next += "Tell the human what they have to do after the approval: " + strings.TrimSuffix(says, ".") + ". "
		}
	}
	return next
}

// settingsJSON is what state says of the settings. The providers and their
// members are as plan takes them.
type settingsJSON struct {
	// ProposalID made them.
	ProposalID      string                          `json:"proposal_id"`
	Providers       map[string]settingsProviderJSON `json:"providers"`
	Secrets         []string                        `json:"secrets"`
	KnownDependents []string                        `json:"known_dependents,omitempty"`
	K8sAudit        *core.K8sAudit                  `json:"k8s_audit,omitempty"`
}

// settingsOf is the settings that p made, or nil if it is nil.
func settingsOf(p *core.Proposal) *settingsJSON {
	if p == nil {
		return nil
	}
	s := p.Settings.After
	out := &settingsJSON{ProposalID: p.ID, Providers: map[string]settingsProviderJSON{}, Secrets: append([]string{}, s.Secrets...), KnownDependents: s.KnownDependents, K8sAudit: s.K8sAudit}
	for _, q := range s.Providers {
		shown := settingsProviderJSON{Version: q.Version, Config: q.Config}
		if q.Kind == core.ProviderUbx {
			shown.Source = q.Source
		}
		out.Providers[q.RecordedName()] = shown
	}
	return out
}
