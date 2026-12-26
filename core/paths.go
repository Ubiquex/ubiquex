package core

import (
	"slices"
	"strconv"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// The path of an attribute, as Modification.Before and After, an apply record
// and a $ref have it, is what the attrpath package writes: a key with a dot
// in it is quoted, so there is one way to read it (UBI-357). What ubx wrote
// before that is read by oldpaths.go and by nothing else.

// valueAt is the value at path in v. A key is a list index where v has a
// list.
func valueAt(v any, path string) (any, bool) {
	keys, err := attrpath.Split(path)
	if err != nil {
		return nil, false
	}
	return valueAtKeys(v, keys)
}

func valueAtKeys(v any, keys []string) (any, bool) {
	for _, k := range keys {
		switch t := v.(type) {
		case map[string]any:
			el, ok := t[k]
			if !ok {
				return nil, false
			}
			v = el
		case []any:
			i, ok := indexIn(t, k)
			if !ok {
				return nil, false
			}
			v = t[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func indexIn(list []any, key string) (int, bool) {
	i, err := strconv.Atoi(key)
	return i, err == nil && i >= 0 && i < len(list)
}

// setValueAt sets what is at path in v, if there is something, or if only
// the last key is missing.
func setValueAt(v any, path string, to any) bool {
	keys, err := attrpath.Split(path)
	if err != nil {
		return false
	}
	last := len(keys) - 1
	in, ok := valueAtKeys(v, keys[:last])
	if !ok {
		return false
	}
	switch t := in.(type) {
	case map[string]any:
		t[keys[last]] = to
		return true
	case []any:
		i, ok := indexIn(t, keys[last])
		if ok {
			t[i] = to
		}
		return ok
	}
	return false
}

// putAt sets what is at keys in m, and makes the objects it is in where there
// are none.
func putAt(m map[string]any, keys []string, v any) {
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

// removeAt takes away what is at keys in m, if anything is.
func removeAt(m map[string]any, keys []string) {
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, keys[len(keys)-1])
}

// oneIn is the key of side, a modify's before or after, that path is at or in.
func oneIn[V any](side map[string]V, path string) (key string, ok bool) {
	for k := range side {
		if attrpath.Within(path, k) {
			return k, true
		}
	}
	return "", false
}

// QuotesKeys sets QuotedKeys on each of p's modifies that needs it. Whatever
// makes a proposal calls it.
func (p *Proposal) QuotesKeys() {
	for i := range p.Delta.Modifies {
		p.Delta.Modifies[i].QuotedKeys = p.Delta.Modifies[i].quotesKeys()
	}
}

func (mod *Modification) quotesKeys() bool {
	return slices.ContainsFunc(mod.paths(), attrpath.Quoted)
}

// paths is every path that mod has as a key.
func (mod *Modification) paths() []string {
	var out []string
	for path := range changedPaths(*mod) {
		out = append(out, path)
	}
	for path := range mod.BeforeSecrets {
		out = append(out, path)
	}
	for path := range mod.UnchangedSecrets {
		out = append(out, path)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, el := range t {
			out[k] = cloneValue(el)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = cloneValue(el)
		}
		return out
	}
	return v
}
