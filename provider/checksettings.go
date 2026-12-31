package provider

import (
	"maps"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// SettingIssue is what is wrong with one of a provider's own settings.
type SettingIssue struct {
	Path string
	// Wants is the type that it has to have, if it has another one.
	Wants string
	// Missing is that it has to be said and isn't.
	Missing bool
	// Closest is a setting that there is, for one that there isn't, or "".
	Closest string
	// Description is what the provider says that it is, in its own words.
	Description string
}

// Unknown reports whether the provider has no such setting.
func (i SettingIssue) Unknown() bool { return !i.Missing && i.Wants == "" }

// CheckSettings lists what the provider whose settings have the schema block would
// not take of config, by path. A null is a setting that isn't said, and a reference
// to a secret stands for its value, which is text. No value is in what it returns.
//
// It says all at once what Configure would refuse one after the other, and also a
// key in an attribute with attributes that the provider doesn't have, which
// Configure leaves out without a word.
func CheckSettings(block Block, config map[string]any) []SettingIssue {
	out := checkSettingsAt(block.Attributes, block.NestedBlocks, config, "")
	slices.SortStableFunc(out, func(a, b SettingIssue) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func checkSettingsAt(attrs []Attribute, blocks []NestedBlock, m map[string]any, prefix string) []SettingIssue {
	var out []SettingIssue
	known := knownKeyNames(Block{Attributes: attrs, NestedBlocks: blocks})
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(known, k) {
			out = append(out, SettingIssue{Path: attrpath.Join(prefix, k), Closest: closestKey(k, known)})
		}
	}
	for _, a := range attrs {
		at := attrpath.Join(prefix, a.Name)
		v := m[a.Name]
		if v == nil {
			if a.Required {
				out = append(out, SettingIssue{Path: at, Missing: true, Description: a.Description})
			}
			continue
		}
		if a.Nesting != NestingInvalid {
			out = append(out, checkNestedAt(a.Nesting, false, v, at, a.Description, func(m map[string]any, at string) []SettingIssue {
				return checkSettingsAt(a.NestedAttributes, nil, m, at)
			})...)
			continue
		}
		t, err := a.CtyType()
		if err == nil {
			_, err = encodeGenericValue(t, withoutSecrets(v))
		}
		if err != nil {
			out = append(out, SettingIssue{Path: at, Wants: friendly(t), Description: a.Description})
		}
	}
	for _, b := range blocks {
		if v := m[b.TypeName]; v != nil {
			out = append(out, checkNestedAt(b.Nesting, true, v, attrpath.Join(prefix, b.TypeName), b.Block.Description, func(m map[string]any, at string) []SettingIssue {
				return checkSettingsAt(b.Block.Attributes, b.Block.NestedBlocks, m, at)
			})...)
		}
	}
	return out
}

func friendly(t cty.Type) string {
	if t == cty.NilType {
		return "of a type that ubx can read"
	}
	return t.FriendlyName()
}

// checkNestedAt has each object in v checked. single is that one object can stand
// for a list of one, as it can for a block.
func checkNestedAt(nesting NestingMode, single bool, v any, at, description string, each func(m map[string]any, at string) []SettingIssue) []SettingIssue {
	wants := func(what string) []SettingIssue {
		return []SettingIssue{{Path: at, Wants: what, Description: description}}
	}
	m, isObject := v.(map[string]any)
	switch nesting {
	case NestingList, NestingSet:
		list, isList := v.([]any)
		if !isList && single && isObject {
			list, isList = []any{v}, true
		}
		if !isList {
			return wants("list of objects")
		}
		var out []SettingIssue
		for _, el := range list {
			m, ok := el.(map[string]any)
			if !ok {
				return wants("list of objects")
			}
			out = append(out, each(m, at)...)
		}
		return out
	case NestingMap:
		if !isObject {
			return wants("map of objects")
		}
		var out []SettingIssue
		for _, k := range slices.Sorted(maps.Keys(m)) {
			el, ok := m[k].(map[string]any)
			if !ok {
				return wants("map of objects")
			}
			out = append(out, each(el, attrpath.Join(at, k))...)
		}
		return out
	}
	if !isObject {
		return wants("object")
	}
	return each(m, at)
}

// withoutSecrets is v with text in the place of each reference to a secret.
func withoutSecrets(v any) any {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := secretName(t); ok {
			return ""
		}
		out := make(map[string]any, len(t))
		for k, el := range t {
			out[k] = withoutSecrets(el)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = withoutSecrets(el)
		}
		return out
	}
	return v
}
