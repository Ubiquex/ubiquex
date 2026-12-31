package core

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/internal/elements"
)

// What the changes of a stack have given a resource, beside what the resource has
// (ADR 0023). It is folded together with the state, and has the same shape: the
// elements of a list are where they are in the state. What isn't in it, no change
// has set. A null says that a change took it out, so that what is there since then
// is the provider's own choice.

// tookOut stands in what was given for something that the change being folded took
// out, until it is known what the provider answered.
type tookOut struct {
	was   any
	given bool // a change had set it
}

// hasGiven reports whether a change has set something in given.
func hasGiven(given any) bool {
	switch g := given.(type) {
	case nil, tookOut:
		return false
	case map[string]any:
		if isValueMarker(g) || len(g) == 0 {
			return true
		}
		for _, el := range g {
			if hasGiven(el) {
				return true
			}
		}
		return false
	case []any:
		if len(g) == 0 {
			return true
		}
		return slices.ContainsFunc(g, hasGiven)
	}
	return true
}

// inObject is what v, an object or something else, has at k.
func inObject(v any, k string) (any, bool) {
	m, _ := v.(map[string]any)
	el, ok := m[k]
	return el, ok
}

func inList(v any, i int) any {
	if l, _ := v.([]any); i >= 0 && i < len(l) {
		return l[i]
	}
	return nil
}

// plainObject is v if it is an object with attributes or keys, and not something
// that stands for a value.
func plainObject(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && !isValueMarker(m)
}

// givenAfter is what was given for a value that a change makes now of was. A value
// that is as it was is there because the whole list was sent, and says nothing new.
func givenAfter(now, was, given any) (any, bool) {
	switch n := now.(type) {
	case nil:
		return tookOut{was: was, given: hasGiven(given)}, true
	case map[string]any:
		o, ok := plainObject(was)
		if isValueMarker(n) || !ok {
			break
		}
		out := map[string]any{}
		for k, el := range n {
			g, had := inObject(given, k)
			w, there := o[k]
			if !there {
				w = nil
			}
			if g, is := givenAfter(el, w, g); is && (el != nil || w != nil || had) {
				out[k] = g
			}
		}
		for k, w := range o {
			g, had := inObject(given, k)
			if _, stays := n[k]; !stays && (w != nil || had) {
				out[k] = tookOut{was: w, given: hasGiven(g)}
			}
		}
		if len(out) == 0 && len(n) > 0 {
			return nil, false
		}
		return out, true
	case []any:
		o, ok := was.([]any)
		if !ok {
			break
		}
		if reflect.DeepEqual(now, was) {
			return given, given != nil
		}
		out := make([]any, len(n))
		for i, j := range elements.Same(n, o) {
			if j < 0 {
				out[i] = cloneValue(n[i])
				continue
			}
			if g, is := givenAfter(n[i], o[j], inList(given, j)); is {
				out[i] = g
			}
		}
		return out, true
	}
	if was != nil && reflect.DeepEqual(now, was) {
		return given, given != nil
	}
	return cloneValue(now), true
}

// giveInto puts what mod, a change, gives into given. was is the state before it.
func (mod *Modification) giveInto(given, was map[string]any) error {
	for path, raw := range mod.After {
		keys, err := attrpath.Split(path)
		if err != nil {
			return err
		}
		v, err := decodePlain(raw)
		if err != nil {
			return fmt.Errorf("bad after[%q]: %w", path, err)
		}
		w, _ := valueAtKeys(was, keys)
		g, _ := valueAtKeys(given, keys)
		if g, is := givenAfter(v, w, g); is {
			putAt(given, keys, g)
		}
	}
	for _, path := range mod.takesAway() {
		keys, err := attrpath.Split(path)
		if err != nil {
			return err
		}
		w, _ := valueAtKeys(was, keys)
		g, _ := valueAtKeys(given, keys)
		putAt(given, keys, tookOut{was: cloneValue(w), given: hasGiven(g)})
	}
	return nil
}

// withAnswer is state, what the ledger makes of an apply, with what the provider
// says of the rest. result is its answer. What a change has set stays as it was
// set, and so a value that the provider turned into another one is found by a scan.
// Everything else was the provider's to decide, and the answer has what it decided.
//
// What a change took out and is still there as it was, is not taken from the
// answer: the scan has to say that it didn't go. If it has another value, that is
// what the provider makes of it when nobody sets it.
//
// The two lists have to have the same elements. reorder allows the order of the
// answer. The one of a set can be any.
func withAnswer(state, result, given any, reorder bool) (any, any) {
	if state == nil && !hasGiven(given) {
		if t, ok := given.(tookOut); ok && t.given && (reflect.DeepEqual(t.was, result) || holdsFingerprint(result)) {
			return state, given
		}
		return result, given
	}
	switch s := state.(type) {
	case map[string]any:
		r, ok := plainObject(result)
		if isValueMarker(s) || !ok {
			break
		}
		for k, el := range r {
			g, had := inObject(given, k)
			v, there := s[k]
			if !there && el == nil {
				continue
			}
			if v, g = withAnswer(v, el, g, reorder); v == nil && !there {
				continue
			}
			s[k] = v
			if had {
				given.(map[string]any)[k] = g
			}
		}
		return s, given
	case []any:
		r, ok := result.([]any)
		if !ok {
			break
		}
		g, isList := given.([]any)
		if !isList {
			break
		}
		same := elements.Same(s, r)
		if len(g) != len(s) || slices.Contains(same, -1) {
			for i, j := range same {
				if j >= 0 && len(g) == len(s) {
					s[i], g[i] = withAnswer(withNulls(s[i], r[j]), r[j], g[i], reorder)
				}
			}
			return s, given
		}
		order := reorder && len(r) == len(s)
		outS, outG := make([]any, len(s)), make([]any, len(s))
		for i, j := range same {
			at := i
			if order {
				at = j
			}
			outS[at], outG[at] = withAnswer(withNulls(s[i], r[j]), r[j], g[i], reorder)
		}
		return outS, outG
	}
	if hasGiven(given) || result == nil || holdsFingerprint(state) || holdsFingerprint(result) {
		return state, given
	}
	return result, given
}

// withNulls is v, an element of a list, with a null for every attribute that the
// answer has one for. A list is compared as a whole, and so one without them would
// be another one.
func withNulls(v, answer any) any {
	s, ok := plainObject(v)
	r, isObject := plainObject(answer)
	if !ok || !isObject {
		return v
	}
	for k, el := range r {
		if w, there := s[k]; !there && el == nil {
			s[k] = nil
		} else if there {
			s[k] = withNulls(w, el)
		}
	}
	return s
}

// settled is given with a null for everything that was taken out.
func settled(given any) any {
	switch g := given.(type) {
	case tookOut:
		return nil
	case map[string]any:
		for k, el := range g {
			g[k] = settled(el)
		}
	case []any:
		for i, el := range g {
			g[i] = settled(el)
		}
	}
	return given
}

// createGiven is what the create p of addr, that made state, gave it.
func (l *Ledger) createGiven(p *Proposal, addr Address, config any, state map[string]any) (map[string]any, error) {
	value, err := l.appliedValues(p.ID)
	if err != nil {
		return nil, err
	}
	if filled, ok := FillComputed(config, value); ok {
		config = filled
	}
	config = cloneValue(config)
	uses, _, err := l.secretUsesOf(p.ID, addr)
	if err != nil {
		return nil, err
	}
	for path, use := range uses {
		setValueAt(config, path, redactedAs(use.SHA256))
	}
	out, _ := lineUp(config, state).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// lineUp is config with the elements of its lists where state has them.
func lineUp(config, state any) any {
	switch c := config.(type) {
	case map[string]any:
		if isValueMarker(c) {
			return c
		}
		s, isList := state.([]any)
		if isList && len(s) == 1 { // one block without the list around it
			return []any{lineUp(c, s[0])}
		}
		for k, el := range c {
			in, _ := inObject(state, k)
			c[k] = lineUp(el, in)
		}
	case []any:
		s, ok := state.([]any)
		if !ok {
			return c
		}
		same := elements.Same(c, s)
		if len(c) == len(s) && slices.Contains(same, -1) {
			for i := range same { // the answer to this very list
				same[i] = i
			}
		}
		out := make([]any, len(s))
		for i, j := range same {
			if j >= 0 {
				out[j] = lineUp(c[i], s[j])
			}
		}
		return out
	}
	return config
}

// foldAnswer finishes the fold of mod, which p applied and which state has already:
// with what the provider answered, and with what was given to the resource by now.
func (l *Ledger) foldAnswer(p *Proposal, mod *Modification, state, was, given map[string]any) (map[string]any, map[string]any, error) {
	if p.Kind == KindDriftAdopt {
		// Somebody else did it. What changes had set is still what they had set.
		for path := range changedPaths(*mod) {
			keys, err := attrpath.Split(path)
			if err != nil {
				return nil, nil, err
			}
			g, had := valueAtKeys(given, keys)
			now, there := valueAtKeys(state, keys)
			switch {
			case !had:
			case !there:
				removeAt(given, keys)
			default:
				old, _ := valueAtKeys(was, keys)
				putAt(given, keys, followed(g, old, now))
			}
		}
		return state, given, nil
	}
	if !p.Kind.NeedsApply() {
		return state, given, nil
	}
	_, raw, err := l.secretUsesOf(p.ID, mod.Target)
	if err != nil {
		return nil, nil, err
	}
	planned := given
	if p.Kind == KindChange {
		if err := mod.giveInto(given, was); err != nil {
			return nil, nil, err
		}
	} else {
		// A revert puts back what was there. If the provider answers with
		// something else, a scan has to say so.
		planned = cloneValue(given).(map[string]any)
		for path := range mod.After {
			keys, err := attrpath.Split(path)
			if err != nil {
				return nil, nil, err
			}
			v, _ := valueAtKeys(state, keys)
			putAt(planned, keys, cloneValue(v))
		}
		for _, path := range mod.takesAway() {
			keys, err := attrpath.Split(path)
			if err != nil {
				return nil, nil, err
			}
			w, _ := valueAtKeys(was, keys)
			putAt(planned, keys, tookOut{was: w, given: true})
		}
	}
	var result map[string]any
	if len(raw) > 0 {
		if err := decimal.Unmarshal(raw, &result); err != nil {
			return nil, nil, fmt.Errorf("bad provider_result: %w", err)
		}
	}
	if result != nil {
		s, g := withAnswer(state, result, planned, p.Kind == KindChange && !mod.standsForValues())
		state = s.(map[string]any)
		if p.Kind == KindChange {
			given = g.(map[string]any)
		}
	}
	settled(given)
	return state, given, nil
}

// followed is given, for the list or the value was, where now has it.
func followed(given, was, now any) any {
	switch n := now.(type) {
	case map[string]any:
		g, ok := given.(map[string]any)
		if !ok || isValueMarker(g) || isValueMarker(n) {
			return given
		}
		for k, el := range g {
			w, _ := inObject(was, k)
			if v, there := n[k]; there {
				g[k] = followed(el, w, v)
			}
		}
	case []any:
		o, ok := was.([]any)
		g, isList := given.([]any)
		if !ok || !isList {
			return given
		}
		out := make([]any, len(n))
		for i, j := range elements.Same(n, o) {
			if j >= 0 {
				out[i] = followed(inList(g, j), o[j], n[i])
			}
		}
		return out
	}
	return given
}

// standsForValues reports whether mod has something in it that stands for a value
// at a path that has to stay the same: a secret, or what a create made.
func (mod *Modification) standsForValues() bool {
	return slices.ContainsFunc(sortedPaths(mod.After), func(path string) bool {
		raw := string(mod.After[path])
		return strings.Contains(raw, SecretMarkerKey) || strings.Contains(raw, ComputedMarkerKey)
	})
}

// givenAt is a resource's state as of headID, with what the changes until then have
// given it.
func (l *Ledger) givenAt(headID string, addr Address) (state map[string]any, given any, fold foldResult, err error) {
	chain, err := l.ChainFrom(headID)
	if err != nil {
		return nil, nil, fold, err
	}
	if fold, err = l.foldStateOverChain(chain, addr); err != nil || !fold.Found {
		return nil, nil, fold, err
	}
	err = decimal.Unmarshal(fold.State, &state)
	return state, fold.given, fold, err
}
