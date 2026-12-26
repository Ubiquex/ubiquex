package provider

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
)

// Sensitivity is what ubx treats as sensitive in an object of one resource
// type: what the provider's schema flags, at the top level, in a nested
// block or in a nested attribute, and what SensitiveOverrides adds. Nothing
// else in ubx decides it (UBI-355).
type Sensitivity struct{ level }

// SensitivityOf is what is sensitive in typeName of the provider source,
// whose schema for it is block.
func SensitivityOf(source, typeName string, block Block) Sensitivity {
	l := level{attrs: block.Attributes, blocks: block.NestedBlocks}
	for _, path := range OverridePathsFor(source, typeName) {
		l.overrides = append(l.overrides, strings.Split(path, "."))
	}
	return Sensitivity{l}
}

// level is what is known of one object, at any depth.
type level struct {
	attrs     []Attribute
	blocks    []NestedBlock
	overrides [][]string
}

// at is what is known of the value under name. If keyed, that value is a map
// whose own keys no schema names, and in is about what each of them holds.
func (l level) at(name string) (in level, sensitive, keyed bool) {
	for _, a := range l.attrs {
		if a.Name == name {
			sensitive = a.Sensitive
			in.attrs = a.NestedAttributes
			// The nesting mode is only in the type.
			keyed = len(a.NestedAttributes) > 0 && bytes.HasPrefix(bytes.TrimSpace(a.Type), []byte(`["map"`))
		}
	}
	for _, nb := range l.blocks {
		if nb.TypeName == name {
			in.attrs, in.blocks = nb.Block.Attributes, nb.Block.NestedBlocks
			keyed = nb.Nesting == NestingMap
		}
	}
	for _, path := range l.overrides {
		switch {
		case path[0] != name:
		case len(path) == 1:
			sensitive = true
		default:
			in.overrides = append(in.overrides, path[1:])
		}
	}
	return in, sensitive, keyed
}

// At reports whether what is at path is sensitive, or is in something that
// is. path is dotted, and the index of a list element may be in it or not. A
// map's key can have a dot in it, and then every reading of path counts.
func (s Sensitivity) At(path string) bool { return s.level.holds(path) }

func (l level) holds(path string) bool {
	name, rest, more := strings.Cut(path, ".")
	in, sensitive, keyed := l.at(name)
	if sensitive || !more {
		return sensitive
	}
	if keyed {
		for i, c := range rest {
			if c == '.' && in.holds(rest[i+1:]) {
				return true
			}
		}
		return false
	}
	if seg, after, ok := strings.Cut(rest, "."); ok {
		if _, err := strconv.Atoi(seg); err == nil && in.holds(after) {
			return true
		}
	}
	return in.holds(rest)
}

// In is what is sensitive in the value of the attribute or nested block name,
// or in each element of it, for something that shows a schema. sensitive says
// that the whole value is. only lists the parts that no schema has a flag
// for, by their paths in the value.
func (s Sensitivity) In(name string) (in Sensitivity, sensitive bool, only []string) {
	l, sensitive, _ := s.level.at(name)
	if !sensitive && len(l.attrs) == 0 && len(l.blocks) == 0 {
		for _, path := range l.overrides {
			only = append(only, strings.Join(path, "."))
		}
	}
	return Sensitivity{l}, sensitive, only
}

// Places lists everything that is sensitive, by dot-path, with * for the key
// of a map. A list has no segment.
func (s Sensitivity) Places() []string {
	var out []string
	s.level.places("", &out)
	slices.Sort(out)
	return slices.Compact(out)
}

func (l level) places(prefix string, out *[]string) {
	var names []string
	for _, a := range l.attrs {
		names = append(names, a.Name)
	}
	for _, nb := range l.blocks {
		names = append(names, nb.TypeName)
	}
	for _, path := range l.overrides {
		names = append(names, path[0])
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		in, sensitive, keyed := l.at(name)
		if sensitive {
			*out = append(*out, prefix+name)
			continue
		}
		if keyed {
			name += ".*"
		}
		in.places(prefix+name+".", out)
	}
}

// Each calls visit for every sensitive value in m, an object of the type.
// holder[name] is the value, and path is its dot-path in m, with a list
// element's index or a map's key as a segment. An object is looked into
// whatever the nesting mode says it should be: a value with an unexpected
// shape is no less sensitive.
func (s Sensitivity) Each(m map[string]any, visit func(holder map[string]any, name, path string) error) error {
	return s.level.each(m, "", visit)
}

func (l level) each(m map[string]any, prefix string, visit func(holder map[string]any, name, path string) error) error {
	for name, v := range m {
		if v == nil {
			continue
		}
		in, sensitive, keyed := l.at(name)
		var err error
		if sensitive {
			err = visit(m, name, prefix+name)
		} else {
			err = in.into(v, keyed, prefix+name, visit)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (l level) into(v any, keyed bool, path string, visit func(holder map[string]any, name, path string) error) error {
	if len(l.attrs) == 0 && len(l.blocks) == 0 && len(l.overrides) == 0 {
		return nil
	}
	switch t := v.(type) {
	case []any:
		for i, el := range t {
			if err := l.into(el, false, path+"."+strconv.Itoa(i), visit); err != nil {
				return err
			}
		}
	case map[string]any:
		if !keyed {
			return l.each(t, path+".", visit)
		}
		for k, el := range t {
			if err := l.into(el, false, path+"."+k, visit); err != nil {
				return err
			}
		}
	}
	return nil
}
