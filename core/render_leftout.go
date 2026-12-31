package core

import (
	"maps"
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
			what := renderValue(b[j])
			if m, ok := plainObject(b[j]); ok {
				for _, attr := range elements.Identities {
					if id, ok := m[attr].(string); ok && id != "" {
						what = "the whole element with " + attr + " " + renderValue(id)
						break
					}
				}
			}
			out = append(out, renderKeys(at)+" = "+what)
		}
		return out
	}
	return nil
}
