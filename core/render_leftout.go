package core

import (
	"maps"
	"reflect"
	"slices"
	"strconv"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/elements"
)

// renderLeftOut says, under a modify of the resource at, what stays although the
// change leaves it out.
func renderLeftOut(r *renderBuf, doc map[string]interface{}, at string) {
	for _, stays := range []struct{ kind, why string }{
		{inputKindLeftOutKept, WhyLeftOutKept},
		{inputKindLeftOutKey, WhyLeftOutKey},
	} {
		paths := inputsFrom(doc, stays.kind)[at]
		if len(paths) == 0 {
			continue
		}
		slices.Sort(paths)
		r.line("    " + stays.why + ":")
		for _, path := range paths {
			r.line("      " + renderKeys(path))
		}
	}
}

// renderLeftOutElsewhere says the same of the resources that have nothing in the
// plan. Only a value that a change had set is recorded for those.
func renderLeftOutElsewhere(r *renderBuf, doc map[string]interface{}, modifies []interface{}) {
	kept := inputsFrom(doc, inputKindLeftOutKept)
	for _, el := range modifies {
		delete(kept, modifyTarget(el))
	}
	if len(kept) == 0 {
		return
	}
	r.blank()
	r.line(WhyLeftOutKept + ":")
	for _, at := range slices.Sorted(maps.Keys(kept)) {
		slices.Sort(kept[at])
		for _, path := range kept[at] {
			r.line("    " + renderHeaderValue(at) + ": " + renderKeys(path))
		}
	}
}

// InList is what the approval page says of a change of the list at path, which is
// shown as a whole: what changes in it, and what was in it and is taken out. Both
// are empty for anything but a list of objects that stays one.
func InList(m Modification, path string) (changed, gone []string) {
	before, after := decodeSide(m.Before, path), decodeSide(m.After, path)
	changed = changedInList(path, before, after)
	if list, ok := before.([]interface{}); ok && after != nil {
		gone = goneFromList(path, list, after)
	}
	return changed, gone
}

// changedInList is a line for each attribute that after has another value for than
// before, and for each element that is new, if the two are lists of objects. One
// attribute of one element makes a change of the whole list, and it is hard to find
// in two long lines. goneFromList has what after lacks.
func changedInList(path string, before, after interface{}) []string {
	b, _ := before.([]interface{})
	a, _ := after.([]interface{})
	isObject := func(v interface{}) bool { _, ok := plainObject(v); return ok }
	if len(a) == 0 || !slices.ContainsFunc(b, isObject) {
		return nil
	}
	var out []string
	var walk func(at string, before, after interface{})
	walk = func(at string, before, after interface{}) {
		if after == nil || reflect.DeepEqual(before, after) {
			return
		}
		b, wasObject := plainObject(before)
		a, isObject := plainObject(after)
		if wasObject && isObject {
			for _, k := range sortedKeys(a) {
				walk(attrpath.Join(at, k), b[k], a[k])
			}
			return
		}
		was, wasList := before.([]interface{})
		now, isList := after.([]interface{})
		if wasList && isList {
			for i, j := range elements.Same(now, was) {
				el := attrpath.Join(at, strconv.Itoa(i))
				if j >= 0 {
					walk(el, was[j], now[i])
					continue
				}
				out = append(out, renderKeys(el)+" is new: "+wholeElement(now[i]))
			}
			return
		}
		from := "(not set)"
		if before != nil {
			from = renderValue(before)
		}
		out = append(out, renderKeys(at)+": "+from+" -> "+renderValue(after))
	}
	walk(path, b, a)
	return out
}

// wholeElement is an element of a list, by its name if it has one.
func wholeElement(el interface{}) string {
	if m, ok := plainObject(el); ok {
		for _, attr := range elements.Identities {
			if id, ok := m[attr].(string); ok && id != "" {
				return "the whole element with " + attr + " " + renderValue(id)
			}
		}
	}
	return renderValue(el)
}

// goneFromList is a line for each element of the lists in before that after
// doesn't have, and for each attribute that an element lost. A list is one value on
// the page, and what is missing in a long one is hard to see.
func goneFromList(path string, before, after interface{}) []string {
	switch b := before.(type) {
	case map[string]interface{}:
		a, ok := plainObject(after)
		if !ok || isValueMarker(b) {
			return nil
		}
		var out []string
		for _, k := range sortedKeys(b) {
			at := attrpath.Join(path, k)
			if now := a[k]; now != nil {
				out = append(out, goneFromList(at, b[k], now)...)
			} else if b[k] != nil {
				out = append(out, renderKeys(at)+" = "+renderValue(b[k]))
			}
		}
		return out
	case []interface{}:
		a, _ := after.([]interface{})
		is := make([]int, len(b))
		for j := range is {
			is[j] = -1
		}
		for i, j := range elements.Same(a, b) {
			if j >= 0 {
				is[j] = i
			}
		}
		var out []string
		for j, i := range is {
			at := attrpath.Join(path, strconv.Itoa(j))
			if i >= 0 {
				out = append(out, goneFromList(at, b[j], a[i])...)
				continue
			}
			out = append(out, renderKeys(at)+" = "+wholeElement(b[j]))
		}
		return out
	}
	return nil
}
