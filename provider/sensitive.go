package provider

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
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
			keyed = a.Nesting == NestingMap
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
// is. The index of a list element may be in path or not.
func (s Sensitivity) At(path string) bool {
	keys, err := attrpath.Split(path)
	return err == nil && s.level.holds(keys)
}

func (l level) holds(keys []string) bool {
	in, sensitive, keyed := l.at(keys[0])
	rest := keys[1:]
	if sensitive || len(rest) == 0 {
		return sensitive
	}
	if _, err := strconv.Atoi(rest[0]); (keyed || err == nil) && len(rest) > 1 && in.holds(rest[1:]) {
		return true // rest[0] is a map's key, or an index
	}
	return !keyed && in.holds(rest)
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
	for _, name := range l.names() {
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

func (l level) each(m map[string]any, path string, visit func(holder map[string]any, name, path string) error) error {
	for name, v := range m {
		if v == nil {
			continue
		}
		in, sensitive, keyed := l.at(name)
		var err error
		if sensitive {
			err = visit(m, name, attrpath.Join(path, name))
		} else {
			err = in.into(v, keyed, attrpath.Join(path, name), visit)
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
			if err := l.into(el, false, attrpath.Join(path, strconv.Itoa(i)), visit); err != nil {
				return err
			}
		}
	case map[string]any:
		if !keyed {
			return l.each(t, path, visit)
		}
		for k, el := range t {
			if err := l.into(el, false, attrpath.Join(path, k), visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// Overridden reports whether something is sensitive here that no flag in the schema
// says.
func (s Sensitivity) Overridden() bool { return len(s.overrides) > 0 }

// Parts lists what is sensitive in here, at any depth, by the names that lead to
// it: at most limit of them, and total is how many there are. An object that is
// inside itself counts once.
func (s Sensitivity) Parts(limit int) (paths []string, total int) {
	c := partCounter{}
	total = c.count(s.level)
	c.list(s.level, "", limit, map[*Attribute]bool{}, &paths)
	return paths, total
}

// partCounter is how much is sensitive in the attributes that begin at each one.
// The same attributes can be in a schema thousands of times.
type partCounter map[*Attribute]int

// same is what l is known by, nil if it has something of its own.
func (l level) same() *Attribute {
	if len(l.attrs) == 0 || len(l.blocks) > 0 || len(l.overrides) > 0 {
		return nil
	}
	return &l.attrs[0]
}

func (l level) names() []string {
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
	return slices.Compact(names)
}

func (c partCounter) count(l level) int {
	key := l.same()
	if n, ok := c[key]; ok && key != nil {
		return n
	}
	if key != nil {
		c[key] = 0 // while it is being counted
	}
	n := 0
	for _, name := range l.names() {
		if in, sensitive, _ := l.at(name); sensitive {
			n++
		} else {
			n += c.count(in)
		}
	}
	if key != nil {
		c[key] = n
	}
	return n
}

func (c partCounter) list(l level, prefix string, limit int, around map[*Attribute]bool, out *[]string) {
	key := l.same()
	if key != nil && around[key] || c.count(l) == 0 {
		return
	}
	if key != nil {
		around[key] = true
		defer delete(around, key)
	}
	for _, name := range l.names() {
		if len(*out) == limit {
			return
		}
		in, sensitive, _ := l.at(name)
		if sensitive {
			*out = append(*out, attrpath.Join(prefix, name))
		} else {
			c.list(in, attrpath.Join(prefix, name), limit, around, out)
		}
	}
}
