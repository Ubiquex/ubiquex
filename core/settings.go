package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// What a stack is, its ledger says: its settings (UBI-382,
// ubiquex-knowledge/decisions/0019-no-config-file.md). They change with a
// proposal of kind settings, which records them and has nothing to apply.
//
// The name of the stack is the proposal's own Stack, so it is not in here a
// second time. It can't change after the first one (checkOneStack).

// SettingsChange is what a settings proposal holds: the complete settings
// before and after it.
//
// The current settings are the After of the last one, so nothing is folded.
// Before is there for the person who approves. What they are shown is worked
// out from the proposal alone (RenderProposal), so what was there has to be in
// it. VerifyPlan and VerifyChain hold it to the ledger.
type SettingsChange struct {
	// Before is nil in a stack's first settings.
	Before *StackSettings `json:"before,omitempty"`
	After  StackSettings  `json:"after"`
}

// StackSettings are the settings of a stack. There is one way to write them:
// each list is sorted and names nothing twice.
type StackSettings struct {
	Providers []SettingsProvider `json:"providers,omitempty"`
	// Secrets are the names of the secrets that a change can refer to.
	Secrets []string `json:"secrets,omitempty"`
	// KnownDependents are the ledgers of the stacks that depend on this one,
	// as a $cross names a ledger.
	KnownDependents []string  `json:"known_dependents,omitempty"`
	K8sAudit        *K8sAudit `json:"k8s_audit,omitempty"`
}

// K8sAudit is where to look for who changed something in a Kubernetes cluster.
type K8sAudit struct {
	Cluster  string `json:"cluster"`
	Region   string `json:"region,omitempty"`
	LogGroup string `json:"log_group,omitempty"`
}

// The kinds of a provider in a stack's settings.
const (
	// ProviderUbx is one of ubx's own: DynamicProviderRepo, run on the schema
	// that Source and Version name.
	ProviderUbx = "ubx"
	// ProviderTerraform is a provider from ProviderRegistry.
	ProviderTerraform = "terraform"
)

// Where the programs come from that ubx runs as providers, as an approver reads
// it. The provider package holds these to what it does.
const (
	ProviderRegistry     = "registry.opentofu.org"
	ProviderSchemaRepo   = "ubx-schema-"
	DynamicProviderRepo  = "github.com/Ubiquex/ubx-provider-dynamic"
	terraformIdentity    = "registry.terraform.io"
	ubxSchemaHost        = "github.com"
	terraformProgramName = "terraform-provider-"
)

// SettingsProvider is one provider of a stack.
type SettingsProvider struct {
	Kind string `json:"kind"`
	// Name is what the ledger calls one of ubx's own, and only that has one.
	// The ledger calls one from Terraform by its source.
	Name    string           `json:"name,omitempty"`
	Source  string           `json:"source"`
	Version string           `json:"version"`
	Config  ProviderSettings `json:"config,omitempty"`
}

// ProviderSettings is what a provider is set up with, such as a region.
type ProviderSettings map[string]any

// UnmarshalJSON keeps a number as it is written.
func (s *ProviderSettings) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return err
	}
	*s = m
	return nil
}

// RecordedName is how the ledger names p as the provider of a resource
// (ProviderRef.Source).
func (p SettingsProvider) RecordedName() string {
	if p.Kind == ProviderUbx {
		return p.Name
	}
	return p.Source
}

// shortName is what a stack can have only one of. Of two providers with one
// short name ubx would use one and leave the other out without a word.
func shortName(recorded string) string {
	return recorded[strings.LastIndex(recorded, "/")+1:]
}

var (
	sourcePart      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	sourceHost      = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
	exactVersion    = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)){2}(-[0-9A-Za-z.-]+)?$`)
	settingsSecret  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	notInAVariable  = regexp.MustCompile(`[^A-Z0-9]`)
	loginInURL      = regexp.MustCompile(`://[^/?#\s]*:[^/?#\s]*@`)
	privateKeyBlock = "PRIVATE KEY-----"
)

// FirstSettings reports whether p is how a stack begins: it has its settings, and
// nothing was in its ledger before.
func (p *Proposal) FirstSettings() bool { return p.Kind == KindSettings && p.Parent == "" }

// ExactVersion reports whether version is one that a provider can have in the
// settings of a stack.
func ExactVersion(version string) bool { return exactVersion.MatchString(version) }

// SecretVariable is the environment variable that has the value of the secret
// name of a stack whose ledger has its settings.
func SecretVariable(name string) string {
	return "UBX_SECRET_" + notInAVariable.ReplaceAllString(strings.ToUpper(name), "_")
}

// check refuses settings that nobody should be asked to approve. It goes by the
// settings alone: no provider is asked, because none may be downloaded or
// started before the approval.
func (s *StackSettings) check() error {
	names, short := []string{}, map[string]string{}
	for i := range s.Providers {
		p := &s.Providers[i]
		if err := p.check(s.Secrets); err != nil {
			return err
		}
		name := p.RecordedName()
		names = append(names, name)
		if other, taken := short[shortName(name)]; taken && other != name {
			return fmt.Errorf("providers %s and %s are both called %s, and a stack can have only one with that name", other, name, shortName(name))
		}
		short[shortName(name)] = name
	}
	if err := checkSortedSet("providers", names); err != nil {
		return err
	}
	if err := checkSortedSet("secrets", s.Secrets); err != nil {
		return err
	}
	variable := map[string]string{}
	for _, name := range s.Secrets {
		if !settingsSecret.MatchString(name) {
			return fmt.Errorf("secrets: %q can't be the name of a secret, which has only letters, digits, _, - and .", name)
		}
		as := SecretVariable(name)
		if other, taken := variable[as]; taken {
			return fmt.Errorf("secrets %s and %s would get their value from the same environment variable, %s. Give one of them another name", other, name, as)
		}
		variable[as] = name
	}
	if err := checkSortedSet("known_dependents", s.KnownDependents); err != nil {
		return err
	}
	for _, ref := range s.KnownDependents {
		if !strings.Contains(ref, "://") && !filepath.IsAbs(ref) {
			return fmt.Errorf("known_dependents has %q. It has to be the whole address of a ledger, as stacks returns it: a directory from the root on, or the address of a remote store", ref)
		}
	}
	if s.K8sAudit != nil && s.K8sAudit.Cluster == "" {
		return errors.New("k8s_audit has no cluster")
	}
	return nil
}

func checkSortedSet(what string, names []string) error {
	for i, name := range names {
		switch {
		case name == "":
			return fmt.Errorf("%s has an empty entry", what)
		case i > 0 && names[i-1] == name:
			return fmt.Errorf("%s has %q twice", what, name)
		case i > 0 && names[i-1] > name:
			return fmt.Errorf("%s has to be sorted, and %q comes before %q", what, name, names[i-1])
		}
	}
	return nil
}

func (p *SettingsProvider) check(secrets []string) error {
	parts := strings.Split(p.Source, "/")
	host := ""
	if len(parts) == 3 {
		host, parts = parts[0], parts[1:]
	}
	if len(parts) != 2 || host != "" && !sourceHost.MatchString(host) || !sourcePart.MatchString(parts[0]) || !sourcePart.MatchString(parts[1]) {
		return fmt.Errorf("provider source %q is not <namespace>/<name>, in lower case. A program on this computer can't be a setting of a stack", p.Source)
	}
	switch p.Kind {
	case ProviderTerraform:
		// ubx asks one registry, whatever host a source names.
		if host != "" && host != terraformIdentity {
			return fmt.Errorf("provider source %q names the registry %s, and ubx downloads only from %s. Write %s/%s if it is there", p.Source, host, ProviderRegistry, parts[0], parts[1])
		}
		if p.Name != "" {
			return fmt.Errorf("provider %s has the name %q, and only one of kind %s has a name", p.Source, p.Name, ProviderUbx)
		}
	case ProviderUbx:
		if host != "" && host != ubxSchemaHost {
			return fmt.Errorf("provider source %q is on %s, and ubx downloads the schema of its own providers only from %s", p.Source, host, ubxSchemaHost)
		}
		if !sourcePart.MatchString(p.Name) {
			return fmt.Errorf("provider %s has the name %q. One of kind %s needs a name of lower case letters, digits, _ and -", p.Source, p.Name, ProviderUbx)
		}
		if len(p.Config) > 0 {
			return fmt.Errorf("provider %s has settings of its own, and one of kind %s takes none: its region and its login are fixed by the schema that its version names. Terraform's provider takes settings such as a region. Its source has the publisher in it, as in hashicorp/aws", p.Name, ProviderUbx)
		}
	default:
		return fmt.Errorf("provider %s is of kind %q, which has to be %s or %s", p.Source, p.Kind, ProviderUbx, ProviderTerraform)
	}
	if !ExactVersion(p.Version) {
		return fmt.Errorf("provider %s has the version %q, which has to be an exact one, such as 1.2.3", p.RecordedName(), p.Version)
	}
	if wrong := writtenOutSecrets(map[string]any(p.Config), "", false, secrets); len(wrong) > 0 {
		sort.Strings(wrong)
		return fmt.Errorf("provider %s: %s. The ledger would keep it for good, so a secret is only named here, as {\"$secret\": {\"name\": \"...\"}}, with a name that is in secrets. "+
			"No value is repeated here. If a real one was written there, replace it at the provider", p.RecordedName(), strings.Join(wrong, "; "))
	}
	return nil
}

// writtenOutSecrets says where v, a provider's setting at path, has something
// that can be a secret and is no reference to one of secrets. in is set if
// v is in a setting whose name says that it is one.
func writtenOutSecrets(v any, path string, in bool, secrets []string) (wrong []string) {
	at := path
	if at == "" {
		at = "config"
	}
	switch t := v.(type) {
	case ProviderSettings:
		return writtenOutSecrets(map[string]any(t), path, in, secrets)
	case map[string]any:
		if name, ok := SecretName(t); ok {
			if !slices.Contains(secrets, name) {
				return []string{fmt.Sprintf("%s refers to the secret %q, which is not in secrets", at, name)}
			}
			return nil
		}
		for k, el := range t {
			if strings.HasPrefix(k, "$") {
				return []string{at + " has the key " + quoteForDisplay(k) + ", and the only reference a setting can hold is to a secret"}
			}
			wrong = append(wrong, writtenOutSecrets(el, attrpath.Join(path, k), in || namesASecret(k), secrets)...)
		}
	case []any:
		for i, el := range t {
			wrong = append(wrong, writtenOutSecrets(el, attrpath.Join(path, fmt.Sprint(i)), in, secrets)...)
		}
	case nil, bool:
	case string:
		if t == "" {
			return nil
		}
		if in {
			return []string{at + " is written out, and its name says that it is a secret"}
		}
		if loginInURL.MatchString(t) {
			return []string{at + " has a password in an address"}
		}
		if strings.Contains(t, privateKeyBlock) {
			return []string{at + " has a private key in it"}
		}
		if inner, err := DecodeEmbedded(t); err == nil {
			switch inner.(type) {
			case map[string]any, []any:
				if strings.Contains(t, SecretMarkerKey) {
					return []string{at + " refers to a secret in a string of JSON, where nothing reads it"}
				}
				return writtenOutSecrets(inner, path, in, secrets)
			}
		}
	default:
		if in {
			return []string{at + " is written out, and its name says that it is a secret"}
		}
	}
	return wrong
}

// validateSettings refuses a settings proposal that is not one, and settings
// in any other.
func validateSettings(p *Proposal) error {
	if p.Kind != KindSettings {
		if p.Settings != nil {
			return fmt.Errorf("a proposal of kind %s has settings, and only one of kind %s can", p.Kind, KindSettings)
		}
		return nil
	}
	if p.Settings == nil {
		// Without the field an older ubx would take the entry for one that it
		// understands.
		return errors.New("a settings proposal has to have settings")
	}
	if err := requireZeroBlastRadius(p); err != nil {
		return err
	}
	if len(p.Delta.Creates)+len(p.Delta.Modifies)+len(p.Delta.Destroys)+len(p.Resolution.Inputs) > 0 {
		return errors.New("a settings proposal changes no resource, so it can't have a delta or resolution.inputs")
	}
	if p.Stack == "" {
		return errors.New("a settings proposal has to name the stack")
	}
	if strings.Contains(p.Stack, ".") {
		return fmt.Errorf("%q can't be the name of a stack: no address could begin with it", p.Stack)
	}
	if err := p.Settings.After.check(); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	if same, err := sameSettings(p.Settings.Before, &p.Settings.After); err != nil {
		return fmt.Errorf("settings: %w", err)
	} else if same {
		return errors.New("a settings proposal has to change something, and these are the settings that it says were there before")
	}
	return nil
}

// sameSettings compares as the ledger keeps them.
func sameSettings(a, b *StackSettings) (bool, error) {
	if a == nil || b == nil {
		return a == b, nil
	}
	x, err := canonicalSettings(a)
	if err != nil {
		return false, err
	}
	y, err := canonicalSettings(b)
	return bytes.Equal(x, y), err
}

func canonicalSettings(s *StackSettings) ([]byte, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return CanonicalJSONBytes(raw)
}

// Settings are the current settings of stack, and the proposal that made them.
// Both are nil if the ledger has none.
func (l *Ledger) Settings(stack string) (*StackSettings, *Proposal, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, nil, fmt.Errorf("settings: %w", err)
	}
	s, from := settingsIn(chain, stack)
	return s, from, nil
}

// SettingsOfLedger is Settings for whoever does not know yet whose ledger this
// is: one with settings is one stack's (checkSettings). It is the proposal that
// made the current ones, or nil if there are none.
func (l *Ledger) SettingsOfLedger() (*Proposal, error) {
	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	return l.SettingsAt(head)
}

// SettingsAt is SettingsOfLedger as it was when head was the ledger's.
func (l *Ledger) SettingsAt(head string) (*Proposal, error) {
	chain, err := l.ChainFrom(head)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	for _, p := range slices.Backward(chain) {
		if p.Kind == KindSettings && p.Settings != nil {
			return p, nil
		}
	}
	return nil, nil
}

func settingsIn(chain []*Proposal, stack string) (*StackSettings, *Proposal) {
	for _, p := range slices.Backward(chain) {
		// One without settings is from an older ubx, which was given one as a
		// file and dropped the field (settingsMismatch).
		if p.Kind == KindSettings && p.Stack == stack && p.Settings != nil {
			return &p.Settings.After, p
		}
	}
	return nil, nil
}

// ErrSettingsUnchanged is ProposeSettings's answer if a stack has the settings
// already.
var ErrSettingsUnchanged = errors.New("the stack has these settings already")

// ProposeSettings is the draft that gives stack the settings after, checked as
// far as that can be before somebody approves it. summary is the author's
// account of it. No provider is downloaded or started.
func (l *Ledger) ProposeSettings(stack string, after StackSettings, summary string) (*Proposal, error) {
	// A copy, with every value as it is read back from the ledger.
	raw, err := json.Marshal(after)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	after = StackSettings{}
	if err := json.Unmarshal(raw, &after); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	slices.SortFunc(after.Providers, func(a, b SettingsProvider) int { return strings.Compare(a.RecordedName(), b.RecordedName()) })
	sort.Strings(after.Secrets)
	sort.Strings(after.KnownDependents)

	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	chain, err := l.ChainFrom(head)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	before, _ := settingsIn(chain, stack)
	if same, err := sameSettings(before, &after); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	} else if same {
		return nil, ErrSettingsUnchanged
	}
	p := &Proposal{
		SchemaVersion: SchemaVersion,
		Stack:         stack,
		Parent:        head,
		Kind:          KindSettings,
		Intent:        Intent{Summary: summary},
		Settings:      &SettingsChange{Before: before, After: after},
		Resolution:    Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339)},
		CostDelta:     CostDelta{MonthlyUSD: json.RawMessage("0")},
		Status:        StatusDraft,
	}
	if err := Validate(p); err != nil {
		return nil, err
	}
	if err := p.CheckNoCredentials(); err != nil {
		return nil, err
	}
	return p, l.VerifyPlan(p, nil)
}

// checkSettings is VerifyPlan's part about settings. A ledger that has some is
// one stack's, and p has to say of the settings before it what the ledger says.
// It may not take a provider away that resources still need.
func (l *Ledger) checkSettings(p *Proposal) error {
	chain, err := l.Chain()
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	for _, q := range chain {
		if q.Stack == p.Stack {
			continue
		}
		if q.Kind == KindSettings {
			return fmt.Errorf("%w: its settings say that it is the ledger of another stack, and that can't change", ErrDisagreesWithLedger)
		}
		if p.Kind == KindSettings {
			return fmt.Errorf("%w: it holds proposals of another stack, and a stack with settings needs a ledger of its own", ErrDisagreesWithLedger)
		}
	}
	if p.Kind != KindSettings || p.Settings == nil {
		return nil
	}
	planned, err := l.chainUpTo(p.Parent)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	if says, err := settingsMismatch(planned, p); err != nil {
		return fmt.Errorf("verify plan: %w", err)
	} else if says != "" {
		return fmt.Errorf("%w: %s. Propose the settings again", ErrDisagreesWithLedger, says)
	}
	return l.checkProvidersNeeded(p)
}

// settingsMismatch says how what p has as the settings before it is not what
// chain, the ledger up to p, has.
func settingsMismatch(chain []*Proposal, p *Proposal) (string, error) {
	if p.Settings == nil {
		return "it has no settings in it, so an ubx that does not know settings recorded it. It changed none", nil
	}
	was, from := settingsIn(chain, p.Stack)
	same, err := sameSettings(was, p.Settings.Before)
	switch {
	case err != nil || same:
		return "", err
	case was == nil:
		return "it says what the settings were before, and there were none", nil
	case p.Settings.Before == nil:
		return "it says that these are the first settings, and proposal " + from.ID + " made some before", nil
	}
	return "what it says the settings were before is not what proposal " + from.ID + " made them", nil
}

// checkProvidersNeeded refuses to take a provider away that a live resource was
// made with, since nothing could read, change or destroy it any more. Another
// one with the same short name can take its place, as a fork does.
func (l *Ledger) checkProvidersNeeded(p *Proposal) error {
	names := func(s *StackSettings) map[string]bool {
		out := map[string]bool{}
		if s != nil {
			for _, q := range s.Providers {
				out[shortName(q.RecordedName())] = true
			}
		}
		return out
	}
	before, after := names(p.Settings.Before), names(&p.Settings.After)
	removes := false
	for name := range before {
		removes = removes || !after[name]
	}
	fleet, err := l.Fleet(p.Stack)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	needed, unknown := map[string][]string{}, []string{}
	for _, r := range fleet {
		if r.Provider == nil || r.Provider.Source == "" {
			unknown = append(unknown, r.Address.String())
			continue
		}
		name := shortName(r.Provider.Source)
		if !after[name] && (before[name] || p.Settings.Before == nil) {
			needed[r.Provider.Source] = append(needed[r.Provider.Source], r.Address.String())
		}
	}
	var wrong []string
	for source, addrs := range needed {
		wrong = append(wrong, fmt.Sprintf("the settings leave out the provider %s, and %s", source, needIt(addrs)))
	}
	sort.Strings(wrong)
	if len(wrong) > 0 {
		return fmt.Errorf("%w: %s. Destroy what it made first, or leave it in", ErrDisagreesWithLedger, strings.Join(wrong, "; "))
	}
	if removes && len(unknown) > 0 {
		return fmt.Errorf("%w: the settings take a provider away, and the ledger does not say which provider %s has, as for any resource that was only adopted. "+
			"Leave the provider in, or make a change to that resource first, which records it", ErrDisagreesWithLedger, someOf(unknown))
	}
	return nil
}

func needIt(addrs []string) string {
	if len(addrs) == 1 {
		return addrs[0] + " still needs it"
	}
	return someOf(addrs) + " still need it"
}

func someOf(addrs []string) string {
	const most = 5
	sort.Strings(addrs)
	if len(addrs) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(addrs[:most], ", "), len(addrs)-most)
	}
	return strings.Join(addrs, ", ")
}

// SettingDiff is one setting as it was and as it will be. One that is not there
// has nil.
type SettingDiff struct {
	Setting string          `json:"setting"`
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
}

// Unchanged reports whether the setting stays as it is.
func (d SettingDiff) Unchanged() bool { return reflect.DeepEqual(d.Before, d.After) }

// Diffs is every setting of c, sorted, whether it changes or not.
func (c *SettingsChange) Diffs() ([]SettingDiff, error) {
	before, err := c.Before.flat()
	if err != nil {
		return nil, err
	}
	after, err := c.After.flat()
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, side := range []map[string]json.RawMessage{before, after} {
		for name := range side {
			names[name] = true
		}
	}
	out := make([]SettingDiff, 0, len(names))
	for name := range names {
		out = append(out, SettingDiff{Setting: name, Before: before[name], After: after[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Setting < out[j].Setting })
	return out, nil
}

// flat is each setting of s by its name. A list is one setting.
func (s *StackSettings) flat() (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if s == nil {
		return out, nil
	}
	raw, err := canonicalSettings(s)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	byName := map[string]any{}
	providers, _ := doc["providers"].([]any)
	for i, p := range providers {
		byName[s.Providers[i].RecordedName()] = p
	}
	if len(byName) > 0 && len(byName) == len(providers) {
		doc["providers"] = byName
	}
	var add func(name string, v any) error
	add = func(name string, v any) error {
		if m, ok := v.(map[string]any); ok && len(m) > 0 && !isValueMarker(m) {
			for k, el := range m {
				if err := add(pathSegment(name, k), el); err != nil {
					return err
				}
			}
			return nil
		}
		raw, err := CanonicalJSON(v)
		out[name] = raw
		return err
	}
	for k, v := range doc {
		if err := add(k, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}
