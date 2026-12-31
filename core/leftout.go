package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/attrplace"
	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/internal/elements"
)

// What becomes of an attribute that a change leaves out (ADR 0023). This is the
// one place that decides it, for a change that is written out, for a program and
// for a restore. What only the provider can set, and what a scan and an undo make
// of that, is here too.

// ErrCannotTakeOut means that a change has null for something that the resource
// can't be without.
var ErrCannotTakeOut = errors.New("null takes an attribute out, and the resource can't be without this one")

// Resolution inputs about what a change left out. They are ubx's own statements,
// for the page and for whoever asked for the plan.
const (
	// inputKindLeftOutKept has an attribute of the resource in From that a change
	// had set, that this one leaves out, and that stays.
	inputKindLeftOutKept = "left_out_kept"

	// inputKindLeftOutKey has a key of a map in From that no change had set, that
	// this one leaves out, and that stays.
	inputKindLeftOutKey = "left_out_key"
)

// WhyLeftOutKept is what a person reads above what stays although it was left out.
const WhyLeftOutKept = "An earlier change set these. This one leaves them out, and they stay as they are, because the provider can decide them too, or because the program says nothing about them. null in place of the value takes one out"

// WhyLeftOutKey is what a person reads above the keys that no change had set.
const WhyLeftOutKey = "No change has set these keys. They stay, because the provider may have made them. null in place of the value takes one out"

// IsLeftOutKept reports whether in names an attribute that a change had set, that
// p leaves out, and that stays.
func (in ResolutionInput) IsLeftOutKept() bool { return in.Kind == inputKindLeftOutKept }

// Filled is what a change makes of a resource.
type Filled struct {
	// Config is what the change says, with what it leaves out and what stays. What
	// it takes out isn't in it.
	Config map[string]any

	// Left is what a person has to know about what was left out.
	Left []ResolutionInput

	given map[string]any
	// made is where Config has a fingerprint that was filled in, of a value that
	// the provider made. Nobody has the value to send it.
	made []string
}

// FillIn is config, what a change says of the resource at addr, with what it
// leaves out and what stays. everything is set for a program: it keeps all that it
// leaves out at the top, and one that is written out only what the provider can
// decide.
func (l *Ledger) FillIn(addr Address, schema attrplace.Placer, config map[string]any, everything bool) (*Filled, error) {
	head, err := l.Head()
	if err != nil {
		return nil, err
	}
	state, given, fold, err := l.givenAt(head, addr)
	if err != nil {
		return nil, err
	}
	g, _ := given.(map[string]any)
	f := filler{schema: schema, everything: everything, refs: map[string]any{}, out: &Filled{given: g}}
	for path, ref := range referencesOf(fold.Secrets) {
		if completeReference(ref) {
			if f.refs[path], err = decodePlain(ref); err != nil {
				return nil, err
			}
		}
	}
	f.out.Config = f.object("", "", config, state, given)
	if len(f.needed) > 0 {
		slices.Sort(f.needed)
		return nil, fmt.Errorf("%w: %s", ErrCannotTakeOut, strings.Join(f.needed, ", "))
	}
	for _, kept := range []struct {
		kind  string
		paths []string
	}{{inputKindLeftOutKept, f.kept}, {inputKindLeftOutKey, f.keys}} {
		slices.Sort(kept.paths)
		for _, path := range kept.paths {
			f.out.Left = append(f.out.Left, ResolutionInput{Kind: kept.kind, Resource: addr.String(), From: path})
		}
	}
	return f.out, nil
}

// WithoutNullKeys is config, of a resource that isn't there yet, without the keys
// of a map that have null: such a key isn't there.
func WithoutNullKeys(schema attrplace.Placer, config map[string]any) map[string]any {
	f := filler{schema: schema, out: &Filled{}}
	return f.object("", "", config, nil, nil)
}

type filler struct {
	schema     attrplace.Placer
	everything bool
	refs       map[string]any // the declared secrets, by their path in the state
	out        *Filled
	inList     bool

	kept, keys, needed []string
}

// object is config, an object at path, with what it leaves out of state, which is
// at was in the ledger. The two differ in the index of a list element.
func (f *filler) object(path, was string, config, state map[string]any, given any) map[string]any {
	out := make(map[string]any, len(config))
	for k, v := range config {
		p, w := attrpath.Join(path, k), attrpath.Join(was, k)
		is, there := state[k]
		g, had := inObject(given, k)
		if v != nil {
			out[k] = f.value(p, w, v, is, g)
			continue
		}
		at := f.schema.Place(p)
		switch {
		case is == nil:
			if at.Named || there {
				out[k] = nil
			}
		case at.Owned:
			out[k] = is // nobody but the provider can take it out
		case !hasGiven(g) && (at.Computed && had || !at.Computed && elements.IsZero(is)):
			// It was taken out before, and this is what the provider makes of that.
			out[k] = is
			f.filledIn(p, is, nil)
		case at.Named && at.Required:
			f.needed = append(f.needed, p)
		}
	}
	for k, is := range state {
		if _, written := config[k]; written {
			continue
		}
		p := attrpath.Join(path, k)
		g, _ := inObject(given, k)
		at, set := f.schema.Place(p), hasGiven(g)
		stays := at.Computed && (at.Named || !set) || f.everything && path == ""
		if !stays && (is != nil && !elements.IsZero(is) || set) {
			continue
		}
		out[k] = is
		f.filledIn(p, is, g)
		switch {
		case !stays || at.Owned:
		case set:
			f.kept = append(f.kept, p)
		case !at.Named && is != nil:
			f.keys = append(f.keys, p)
		}
	}
	return out
}

// value is v, what a change has at path, with what it leaves out of is.
func (f *filler) value(path, was string, v, is, given any) any {
	switch v := v.(type) {
	case map[string]any:
		if isValueMarker(v) {
			return v
		}
		if list, ok := is.([]any); ok && f.schema.Place(path).Many {
			return f.list(path, was, []any{v}, list, given) // a block without the list around it
		}
		state, _ := plainObject(is)
		return f.object(path, was, v, state, given)
	case []any:
		list, _ := is.([]any)
		return f.list(path, was, v, list, given)
	}
	return v
}

// list is now, a list at path, with what its elements leave out of was, the one
// that the ledger has at at. It is sent as a whole if anything in it changes, so a
// secret in it has its name and not its fingerprint.
func (f *filler) list(path, at string, now, was []any, given any) []any {
	defer func(before bool) { f.inList = before }(f.inList)
	f.inList = true
	named, _ := cloneValue(was).([]any)
	for p, ref := range f.refs {
		if attrpath.Within(p, at) && p != at {
			setValueAt(named, attrpath.Rel(p, at), ref)
		}
	}
	same := elements.Same(now, named)
	order := make([]int, len(now))
	for i := range order {
		order[i] = i
	}
	if f.schema.Place(path).Set {
		slices.SortStableFunc(order, func(a, b int) int {
			x, y := same[a], same[b]
			switch {
			case x >= 0 && y >= 0:
				return x - y
			case x >= 0:
				return -1
			case y >= 0:
				return 1
			}
			return 0
		})
	}
	out := make([]any, len(now))
	for to, i := range order {
		p := attrpath.Join(path, strconv.Itoa(to))
		var is, g any
		w := attrpath.Join(at, "none") // where the ledger has nothing
		if j := same[i]; j >= 0 {
			is, g, w = named[j], inList(given, j), attrpath.Join(at, strconv.Itoa(j))
		}
		out[to] = f.value(p, w, now[i], is, g)
	}
	return out
}

// filledIn notes the fingerprints in is, which was put at path. If a change had set
// it, and the ledger has no name for it, a change that would send it is refused.
func (f *filler) filledIn(path string, is, given any) {
	if !f.inList || !holdsFingerprint(is) {
		return
	}
	eachValue(is, "", func(in string, v any) bool {
		m, ok := v.(map[string]any)
		if !ok || !isRedactedMarker(m) {
			return true
		}
		p := path
		if in != "" {
			keys, _ := attrpath.Split(path)
			inner, _ := attrpath.Split(in)
			p = attrpath.Of(append(keys, inner...)...)
		}
		if g, _ := valueAt(given, in); in == "" && !hasGiven(given) || in != "" && !hasGiven(g) {
			f.out.made = append(f.out.made, p)
		}
		return false
	})
}

// Changes are before and after, the difference between the ledger and Config,
// without what is no difference. It is one if a change had set what is gone, even
// if that was a zero value.
func (f *Filled) Changes(before, after map[string]json.RawMessage, schema attrplace.Placer) (map[string]json.RawMessage, map[string]json.RawMessage) {
	realBefore, realAfter := FilterNormalizationNoise(before, after, schema)
	for path := range before {
		g, _ := valueAt(f.given, path)
		if !losesGiven(decodeSide(before, path), decodeSide(after, path), g) {
			continue
		}
		realBefore[path] = before[path]
		if raw, stays := after[path]; stays {
			realAfter[path] = raw
		}
	}
	return realBefore, realAfter
}

// losesGiven reports whether now has nothing where was has something that a change
// had set. Two lists that have as many elements are compared by their place: if
// more than that is different, it is a change anyway.
func losesGiven(was, now, given any) bool {
	if was == nil || !hasGiven(given) {
		return false
	}
	if now == nil {
		return true
	}
	if m, ok := plainObject(was); ok {
		for k, el := range m {
			n, _ := inObject(now, k)
			g, _ := inObject(given, k)
			if losesGiven(el, n, g) {
				return true
			}
		}
	}
	if l, ok := was.([]any); ok {
		for i, el := range l {
			if n := inList(now, i); n != nil && losesGiven(el, n, inList(given, i)) {
				return true
			}
		}
	}
	return false
}

// WithoutMade takes the values that the provider made, and that nobody has, out of
// the lists of f that after sends. It reports whether there were any.
func (f *Filled) WithoutMade(after map[string]json.RawMessage) bool {
	found := false
	for _, path := range RedactedPathsIn(after) {
		if i := slices.Index(f.made, path); i >= 0 {
			RemoveValueAt(f.Config, path)
			f.made = slices.Delete(f.made, i, i+1)
			found = true
		}
	}
	return found
}

// ownedOnly reports whether nobody but the provider can have set what is in v, at
// path.
func ownedOnly(schema attrplace.Placer, path string, v any) bool {
	if v == nil || schema.Place(path).Owned {
		return true
	}
	switch v := v.(type) {
	case map[string]any:
		if isValueMarker(v) || len(v) == 0 {
			return false
		}
		for k, el := range v {
			if !ownedOnly(schema, attrpath.Join(path, k), el) {
				return false
			}
		}
		return true
	case []any:
		for i, el := range v {
			if !ownedOnly(schema, attrpath.Join(path, strconv.Itoa(i)), el) {
				return false
			}
		}
		return len(v) > 0
	}
	return false
}

// differsOnlyIn reports whether all that is different between a and b, at path, is
// what explained says. A list has to have as many elements as the other one, and
// they are compared by their place, because the two are the same list at two times.
// The elements of a set have no place.
func differsOnlyIn(schema attrplace.Placer, path string, a, b any, explained func(path string, a, b any) bool) bool {
	if reflect.DeepEqual(a, b) || explained(path, a, b) {
		return true
	}
	x, xOK := plainObject(a)
	y, yOK := plainObject(b)
	if xOK && yOK {
		for k := range x {
			if !differsOnlyIn(schema, attrpath.Join(path, k), x[k], y[k], explained) {
				return false
			}
		}
		for k := range y {
			if _, seen := x[k]; !seen && !differsOnlyIn(schema, attrpath.Join(path, k), nil, y[k], explained) {
				return false
			}
		}
		return true
	}
	p, pOK := a.([]any)
	q, qOK := b.([]any)
	if !pOK || !qOK || len(p) != len(q) {
		return false
	}
	at := make([]int, len(p))
	for i := range at {
		at[i] = i
	}
	if schema != nil && schema.Place(path).Set {
		if at = elements.Same(p, q); slices.Contains(at, -1) {
			return false
		}
	}
	for i, j := range at {
		if !differsOnlyIn(schema, attrpath.Join(path, strconv.Itoa(i)), p[i], q[j], explained) {
			return false
		}
	}
	return true
}

// Then is what changes had set of a resource at an earlier proposal, for a
// restore.
type Then struct {
	Config map[string]any
	// Left is where the provider had decided something then that Config doesn't
	// have, so it stays as it is now.
	Left []string
}

// SetThen is the state of the resource at addr as of headID without what the
// provider decided then. A value that it decided, and that a change has set since,
// is in it: it is known. If there was none then and a change has set one since,
// Config has null, which takes it out.
func (l *Ledger) SetThen(headID string, addr Address, schema attrplace.Placer) (*Then, error) {
	state, given, _, err := l.givenAt(headID, addr)
	if err != nil {
		return nil, err
	}
	head, err := l.Head()
	if err != nil {
		return nil, err
	}
	_, since, _, err := l.givenAt(head, addr)
	if err != nil {
		return nil, err
	}
	out := &Then{}
	out.Config = out.object(schema, "", state, given, since)
	slices.Sort(out.Left)
	return out, nil
}

func (t *Then) object(schema attrplace.Placer, path string, state map[string]any, given, since any) map[string]any {
	out := make(map[string]any, len(state))
	for k, v := range state {
		p := attrpath.Join(path, k)
		g, _ := inObject(given, k)
		s, changed := inObject(since, k)
		at := schema.Place(p)
		if at.Computed && !hasGiven(g) {
			switch {
			case v == nil && !hasGiven(s), at.Owned:
				t.Left = append(t.Left, p)
				continue
			case v == nil:
				out[k] = nil
				continue
			case !changed, holdsFingerprint(v):
				t.Left = append(t.Left, p)
				continue
			}
		}
		out[k] = t.value(schema, p, v, g, s)
	}
	return out
}

func (t *Then) value(schema attrplace.Placer, path string, v, given, since any) any {
	switch v := v.(type) {
	case map[string]any:
		if isValueMarker(v) {
			return v
		}
		return t.object(schema, path, v, given, since)
	case []any:
		out := make([]any, len(v))
		for i, el := range v {
			out[i] = t.value(schema, attrpath.Join(path, strconv.Itoa(i)), el, inList(given, i), nil)
		}
		return out
	}
	return v
}

// decodeSide is what side, a before or an after, has at path.
func decodeSide(side map[string]json.RawMessage, path string) (v any) {
	if raw, ok := side[path]; ok {
		_ = decimal.Unmarshal(raw, &v) // null if it isn't JSON, which DiffAttributes never makes
	}
	return v
}
