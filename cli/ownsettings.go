package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/provider"
)

// The settings of one of ubx's own providers are checked when they are planned
// (UBI-402). Its snapshot, which is only data, is downloaded for that, and ubx's own
// program is started on it to say what the settings are. No program of anybody
// else's runs, and it has no login.

// ownSettings checks the settings of ubx's own providers in a plan.
type ownSettings struct {
	secrets *stackSecrets
	kept    *schemaCache
	// flags is set for `ubx init`, which has flags for the settings, and said is what
	// they say.
	flags bool
	said  []saidSetting
}

// maxSettingDescription is how much is shown of what a provider says of one of its
// settings, in characters.
const maxSettingDescription = 200

// check completes those of providers that named has, and refuses them if their
// provider would not take their settings. What the flags say it gives to the provider
// that it is for, also to one of Terraform's.
func (o *ownSettings) check(ctx context.Context, providers []core.SettingsProvider, named []int) error {
	blocks := map[int]provider.Block{}
	for _, i := range named {
		p := &providers[i]
		// Nobody has approved what it declares, so it gets none of that.
		snapshot, err := openPinnedSnapshot(ctx, p.Name, ownParams(*p))
		var schemas *provider.Schemas
		if err == nil {
			schemas, err = snapshot.schema(ctx, o.secrets, o.kept, nil)
		}
		if err != nil {
			return fmt.Errorf("nothing was planned: the settings of the provider %s can't be checked, because its schema can't be read: %w", p.Name, err)
		}
		p.Needs = snapshot.needs
		blocks[i] = provider.Block{}
		if schemas.Provider != nil {
			blocks[i] = schemas.Provider.Block
		}
	}
	wrong := o.give(providers, blocks)
	for _, i := range named {
		if says, err := o.wrongSettings(providers[i], blocks[i], len(providers) > 1); err != nil {
			return err
		} else if says != "" {
			wrong = append(wrong, says)
		}
	}
	if len(wrong) > 0 {
		return fmt.Errorf("nothing was planned: %s", strings.Join(wrong, ". "))
	}
	return nil
}

// ownParams is p as Config.Providers has it.
func ownParams(p core.SettingsProvider) map[string]any {
	params := map[string]any{"source": p.Source, "version": p.Version}
	if p.Needs != nil {
		params["needs"] = p.Needs
	}
	return params
}

// otherNeeds says in what way a snapshot that declares now is not the one that
// approved was, or "".
func otherNeeds(approved, now *core.ProviderNeeds) string {
	if approved == nil {
		approved = &core.ProviderNeeds{}
	}
	if now == nil {
		now = &core.ProviderNeeds{}
	}
	var each []string
	for _, list := range []struct {
		what     string
		was, now []string
	}{
		{"variables", approved.Environment, now.Environment},
		{"hosts", approved.TalksTo, now.TalksTo},
		{"settings that stay", approved.Stays, now.Stays},
	} {
		if slices.Equal(list.was, list.now) {
			continue
		}
		each = append(each, fmt.Sprintf("%s %s, and approved is %s", list.what, listed(list.now), listed(list.was)))
	}
	return strings.Join(each, "; ")
}

// wrongSettings says what the provider p, whose settings have the schema block,
// would not take of what it is given, or "". others is that the stack has more
// providers.
func (o *ownSettings) wrongSettings(p core.SettingsProvider, block provider.Block, others bool) (string, error) {
	raw, err := json.Marshal(p.Config)
	if err != nil {
		return "", err
	}
	config := map[string]any{}
	if err := decimal.Unmarshal(raw, &config); err != nil {
		return "", err
	}
	var each []string
	for _, issue := range provider.CheckSettings(block, config) {
		says := settingIssue(issue)
		if o.flags && issue.Missing {
			name := ""
			if others {
				name = p.RecordedName()
			}
			says += ". Say it with --set " + inProvider(name, oneLine(issue.Path, maxSettingDescription)) + "=<value>"
		}
		each = append(each, says)
	}
	written, err := provider.WrittenOut(ownSourcePrefix+p.Name, block, raw)
	if err != nil {
		return "", err
	}
	for _, path := range written {
		says := oneLine(path, maxSettingDescription) + ` is written out, and the provider's schema says that it is sensitive. The ledger would keep it for good, so name a secret of the stack there, as {"$secret": {"name": "..."}}`
		if o.flags {
			says += ". --set can't name one. " + beginWithAnAgent
		}
		each = append(each, says)
	}
	if len(each) == 0 {
		return "", nil
	}
	return fmt.Sprintf("the provider %s %s does not take these settings: %s. %s", p.Name, p.Version, strings.Join(each, "; "), settingsItTakes(p.Name, block)), nil
}

// settingIssue is issue in words. The provider's own are in quotes.
func settingIssue(issue provider.SettingIssue) string {
	at := oneLine(issue.Path, maxSettingDescription)
	says := at + " has to be said, and is not there"
	switch {
	case issue.Unknown() && issue.Closest != "":
		return at + " is not one of its settings. Closest is " + oneLine(issue.Closest, maxSettingDescription)
	case issue.Unknown():
		return at + " is not one of its settings"
	case issue.Wants != "":
		says = at + " has to be " + withArticle(issue.Wants)
	}
	if what := oneLine(issue.Description, maxSettingDescription); what != "" {
		says += fmt.Sprintf(" (the provider says what it is: %q)", what)
	}
	return says
}

func withArticle(what string) string {
	if strings.HasPrefix(what, "of ") {
		return what
	}
	if strings.ContainsRune("aeiou", rune(what[0])) {
		return "an " + what
	}
	return "a " + what
}

// settingsItTakes lists the settings that the provider called name has.
func settingsItTakes(name string, block provider.Block) string {
	var each []string
	for _, a := range block.Attributes {
		if a.Computed && !a.Optional && !a.Required {
			continue
		}
		setting := oneLine(a.Name, maxSettingDescription)
		if a.Required {
			setting += " (has to be said)"
		}
		each = append(each, setting)
	}
	for _, b := range block.NestedBlocks {
		each = append(each, oneLine(b.TypeName, maxSettingDescription))
	}
	if len(each) == 0 {
		return name + " has no settings"
	}
	slices.Sort(each)
	return "The settings of " + name + " are " + shortList(each, ", ", "its schema has")
}
