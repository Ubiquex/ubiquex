package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// saidSetting is one --set of ubx init. No error has its value: it can be a secret
// that somebody wrote out.
type saidSetting struct {
	setting string
	value   string
	// provider is the recorded name of the one that it is for, or "" if only the
	// schemas can say which one that is.
	provider string
}

// flag is how it was said, without the value.
func (s saidSetting) flag() string { return "--set " + inProvider(s.provider, s.setting) }

func inProvider(name, setting string) string {
	if name == "" {
		return setting
	}
	return name + "." + setting
}

// saidSettings reads what --set has. of are the recorded names of the providers that
// --provider names. The setting itself has no dot in it, and the name of a provider
// can have some.
func saidSettings(flags []string, of []string) ([]saidSetting, error) {
	const takes = "It takes <setting>=<value>, such as region=eu-central-1, or <provider>.<setting>=<value>"
	var out []saidSetting
	for _, f := range flags {
		name, value, ok := strings.Cut(f, "=")
		if !ok || name == "" {
			return nil, errors.New("--set: there is one without a setting and a value. " + takes)
		}
		s := saidSetting{setting: name, value: value}
		if i := strings.LastIndex(name, "."); i >= 0 {
			// ubiquex/aws is what --provider calls the one that is recorded as aws.
			s.provider, s.setting = strings.TrimPrefix(name[:i], ownPublisher+"/"), name[i+1:]
			if !slices.Contains(of, s.provider) {
				return nil, fmt.Errorf("--set %s: --provider names no %q. The providers are %s. %s", oneLine(name, maxSettingDescription), oneLine(name[:i], maxSettingDescription), listed(of), takes)
			}
		}
		if s.setting == "" || value == "" {
			return nil, fmt.Errorf("%s has no %s. %s", s.flag(), map[bool]string{true: "setting", false: "value"}[s.setting == ""], takes)
		}
		if slices.ContainsFunc(out, func(o saidSetting) bool { return o.setting == s.setting && o.provider == s.provider }) {
			return nil, fmt.Errorf("%s is there twice", s.flag())
		}
		out = append(out, s)
	}
	return out, nil
}

// give puts what --set said into the config of providers. blocks has the settings
// that each of ubx's own takes, by its place. What it could not do, it returns in
// words.
func (o *ownSettings) give(providers []core.SettingsProvider, blocks map[int]provider.Block) (wrong []string) {
	for _, s := range o.said {
		var can []int
		for i, p := range providers {
			block, own := blocks[i]
			// Nobody knows yet what one of Terraform's takes.
			if s.provider == p.RecordedName() || s.provider == "" && (!own || takesSetting(block, s.setting)) {
				can = append(can, i)
			}
		}
		if len(can) == 0 {
			wrong = append(wrong, s.flag()+": none of the providers has a setting "+oneLine(s.setting, maxSettingDescription))
			continue
		}
		if len(can) > 1 {
			var each []string
			for _, i := range can {
				each = append(each, "--set "+inProvider(providers[i].RecordedName(), s.setting)+"=<value>")
			}
			wrong = append(wrong, fmt.Sprintf("%s: more than one of the providers can have it. Say which one is meant: %s", s.flag(), strings.Join(each, ", ")))
			continue
		}
		p := &providers[can[0]]
		value, err := settingValue(blocks[can[0]], s)
		if err != nil {
			wrong = append(wrong, err.Error())
			continue
		}
		if _, twice := p.Config[s.setting]; twice {
			wrong = append(wrong, fmt.Sprintf("%s: there is another --set for this setting of %s", s.flag(), p.RecordedName()))
			continue
		}
		if p.Config == nil {
			p.Config = core.ProviderSettings{}
		}
		p.Config[s.setting] = value
	}
	return wrong
}

// takesSetting reports whether block has a setting name that a stack can say.
func takesSetting(block provider.Block, name string) bool {
	return slices.ContainsFunc(block.Attributes, func(a provider.Attribute) bool {
		return a.Name == name && (a.Optional || a.Required || !a.Computed)
	}) || slices.ContainsFunc(block.NestedBlocks, func(b provider.NestedBlock) bool { return b.TypeName == name })
}

// settingValue is the value of s as block has it. What block doesn't have is text:
// nothing says what one of Terraform's takes, and a setting that one of ubx's own
// doesn't have is refused with the others (CheckSettings).
func settingValue(block provider.Block, s saidSetting) (any, error) {
	i := slices.IndexFunc(block.Attributes, func(a provider.Attribute) bool { return a.Name == s.setting })
	if i < 0 {
		if slices.ContainsFunc(block.NestedBlocks, func(b provider.NestedBlock) bool { return b.TypeName == s.setting }) {
			return nil, notOneValue(s, "")
		}
		return s.value, nil
	}
	a := block.Attributes[i]
	what := ""
	if d := oneLine(a.Description, maxSettingDescription); d != "" {
		what = fmt.Sprintf(" (the provider says what it is: %q)", d)
	}
	t, err := a.CtyType()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.flag(), err)
	}
	switch t {
	case cty.String, cty.DynamicPseudoType:
		return s.value, nil
	case cty.Number:
		var n core.ProviderSettings
		if json.Unmarshal([]byte(`{"n":`+s.value+`}`), &n) == nil && len(n) == 1 {
			if v, ok := n["n"].(json.Number); ok {
				return v, nil
			}
		}
		return nil, fmt.Errorf("%s has to be a number, such as 3%s", s.flag(), what)
	case cty.Bool:
		if s.value == "true" || s.value == "false" {
			return s.value == "true", nil
		}
		return nil, fmt.Errorf("%s has to be true or false%s", s.flag(), what)
	}
	return nil, notOneValue(s, what)
}

func notOneValue(s saidSetting, what string) error {
	return fmt.Errorf("%s: this setting is more than one value%s, and --set can say only text, a number, or true and false. %s", s.flag(), what, beginWithAnAgent)
}

// beginWithAnAgent is what somebody does whose settings the flags can't say.
const beginWithAnAgent = "Begin the stack with an agent instead, through the plan tool of `ubx mcp`"
