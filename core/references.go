package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// ComputedMarkerKey is the key of a value that a change takes from another
// resource when it is applied: {"$computed": {"from": "<stack>.<type>.<name>.<path>"}}.
// It can also be in a string that holds JSON, such as a policy.
const ComputedMarkerKey = "$computed"

// References is what the ledger says about where the attributes of a live
// resource came from (UBI-358).
type References struct {
	// Computed is by path what an attribute was set from: a $computed marker,
	// or a string of JSON with some in it. The state has the value there. An
	// attribute that something else has changed since has none, and neither
	// has one whose value was known when the change was planned: then the
	// proposal has only the value.
	Computed map[string]any
	// Needs is the other resources that a change had to apply first, but for
	// those that Computed or an earlier version of it names.
	Needs []string
	// CreatedBy is the id of the proposal that put the resource there.
	CreatedBy string
}

// ReferencesAt is where the attributes of addr came from, as of an earlier
// head. found is false if the resource was not there.
func (l *Ledger) ReferencesAt(headID string, addr Address) (refs References, found bool, err error) {
	chain, err := l.ChainFrom(headID)
	if err != nil {
		return References{}, false, fmt.Errorf("references: %w", err)
	}
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil || !fold.Found {
		return References{}, false, err
	}
	return References{Computed: fold.computed, Needs: fold.needs, CreatedBy: fold.CreatedBy.ID}, true, nil
}

// ComputedFrom is what the markers in v name, in no order.
func ComputedFrom(v any) []string {
	var out []string
	FillComputed(v, func(from string) (any, bool) {
		out = append(out, from)
		return nil, true
	})
	return out
}

// FillComputed is v with value(from) in place of each $computed marker. ok is
// false if value has nothing for one of them. A string of JSON is only written
// again if it has a marker in it.
func FillComputed(v any, value func(from string) (any, bool)) (filled any, ok bool) {
	switch t := v.(type) {
	case map[string]any:
		if inner, is := t[ComputedMarkerKey].(map[string]any); is && len(t) == 1 {
			from, _ := inner["from"].(string)
			return value(from)
		}
		out := make(map[string]any, len(t))
		for k, el := range t {
			if out[k], ok = FillComputed(el, value); !ok {
				return nil, false
			}
		}
		return out, true
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			if out[i], ok = FillComputed(el, value); !ok {
				return nil, false
			}
		}
		return out, true
	case string:
		var in any
		if !strings.Contains(t, ComputedMarkerKey) || json.Unmarshal([]byte(t), &in) != nil || len(ComputedFrom(in)) == 0 {
			return t, true
		}
		if in, ok = FillComputed(in, value); !ok {
			return nil, false
		}
		raw, err := json.Marshal(in)
		return string(raw), err == nil
	}
	return v, true
}

// eachComputed calls visit for every marker in v, and for every string that
// has one in it.
func eachComputed(v any, at string, visit func(path string, v any)) {
	eachValue(v, at, func(path string, el any) bool {
		switch t := el.(type) {
		case map[string]any:
			if _, is := t[ComputedMarkerKey]; !is || len(t) != 1 {
				return true
			}
			visit(path, el)
			return false
		case string:
			if strings.Contains(t, ComputedMarkerKey) && len(ComputedFrom(t)) > 0 {
				visit(path, el)
			}
		}
		return true
	})
}

// appliedValues answers what an attribute, <stack>.<type>.<name>.<path>, was
// once the applies of a proposal had set it. That is what a marker in the same
// proposal was sent as.
func (l *Ledger) appliedValues(proposalID string) (func(from string) (any, bool), error) {
	attempts, err := l.ApplyAttempts(proposalID)
	if err != nil {
		return nil, err
	}
	results := map[string]json.RawMessage{}
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if len(ra.ProviderResult) > 0 {
				results[ra.Address.String()] = ra.ProviderResult
			}
		}
	}
	return func(from string) (any, bool) {
		parts := strings.SplitN(from, ".", 4)
		if len(parts) != 4 {
			return nil, false
		}
		result, ok := results[strings.Join(parts[:3], ".")]
		if !ok {
			return nil, false
		}
		raw, ok, err := DotGet(result, parts[3])
		if err != nil || !ok {
			return nil, false
		}
		v, err := decodePlain(raw)
		return v, err == nil && !holdsMarker(v)
	}, nil
}

// decodePlain decodes raw as a fold does its states.
func decodePlain(raw json.RawMessage) (v any, err error) { return v, json.Unmarshal(raw, &v) }

// createdFrom is where the attributes in state, a resource that p just
// created, came from by node, its entry in p.
func (l *Ledger) createdFrom(p *Proposal, node, state map[string]any) (computed map[string]any, needs []string, err error) {
	if computed, err = l.placeComputed(p, map[string]any{"": node["config"]}, state); err != nil {
		return nil, nil, err
	}
	var after []string
	deps, _ := node["depends_on"].([]any)
	for _, d := range deps {
		if s, ok := d.(string); ok {
			after = append(after, s)
		}
	}
	return computed, needsOf(p, after, node["config"]), nil
}

// placeComputed is the markers in sent, what p set by path, by where state has
// what they were sent as. A provider can give a list back in another order. A
// sensitive value is not taken from another resource: an apply refuses to.
func (l *Ledger) placeComputed(p *Proposal, sent map[string]any, state any) (map[string]any, error) {
	found := map[string]any{}
	for at, v := range sent {
		eachComputed(v, at, func(path string, marker any) { found[path] = marker })
	}
	if len(found) == 0 {
		return nil, nil
	}
	value, err := l.appliedValues(p.ID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	moved := map[string]any{} // what each was sent as that is not where it was sent
	for path, marker := range found {
		was, ok := FillComputed(marker, value)
		if _, isObject := was.(map[string]any); !ok || was == nil || isObject {
			continue
		}
		if now, ok := valueAt(state, path); ok && sameValue(now, was) {
			out[path] = marker
		} else {
			moved[path] = was
		}
	}
	for _, path := range sortedPathsOf(moved) {
		var at []string
		eachValue(state, "", func(p string, now any) bool {
			if out[p] == nil && pathShape(p) == pathShape(path) && sameValue(now, moved[path]) {
				at = append(at, p)
			}
			return true
		})
		if len(at) > 0 {
			out[slices.Min(at)] = found[path]
		}
	}
	return out, nil
}

func sortedPathsOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for path := range m {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

// sameValue reports whether a and b are the same value, or the same JSON in a
// string.
func sameValue(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	s, isString := a.(string)
	t, bothAre := b.(string)
	return isString && bothAre && strings.ContainsAny(s, "{[") && sameJSON(json.RawMessage(s), json.RawMessage(t))
}

// needsOf is after, the resources that p had an entry wait for, without those
// that set, what the entry sets, names itself. A restore can have a create
// wait for a destroy, and that one is not needed.
func needsOf(p *Proposal, after []string, set any) []string {
	var named []string
	for _, from := range ComputedFrom(set) {
		if parts := strings.SplitN(from, ".", 4); len(parts) == 4 {
			named = append(named, strings.Join(parts[:3], "."))
		}
	}
	return slices.DeleteFunc(slices.Clone(after), func(a string) bool { return slices.Contains(named, a) || p.destroys(a) })
}

func (p *Proposal) destroys(addr string) bool {
	return slices.ContainsFunc(p.Delta.Destroys, func(d DestroyEntry) bool { return d.Address.String() == addr })
}

// sentValues is mod, which p applied, with what was sent in place of each
// marker in its after. A marker that nothing in the ledger answers stays.
func (l *Ledger) sentValues(p *Proposal, mod settledModify) (settledModify, map[string]any, error) {
	markers := map[string]any{}
	for path, raw := range mod.After {
		if !strings.Contains(string(raw), ComputedMarkerKey) {
			continue
		}
		v, err := decodePlain(raw)
		if err != nil {
			return mod, nil, fmt.Errorf("bad after[%q]: %w", path, err)
		}
		if len(ComputedFrom(v)) > 0 {
			markers[path] = v
		}
	}
	if len(markers) == 0 {
		return mod, nil, nil
	}
	value, err := l.appliedValues(p.ID)
	if err != nil {
		return mod, nil, err
	}
	after := make(map[string]json.RawMessage, len(mod.After))
	for path, raw := range mod.After {
		after[path] = raw
		if filled, ok := FillComputed(markers[path], value); ok && markers[path] != nil {
			if after[path], err = json.Marshal(filled); err != nil {
				return mod, nil, err
			}
		}
	}
	mod.After = after
	return mod, markers, nil
}

// stillComputed is computed without what mod changed or took away. was is what
// the state had there before.
func stillComputed(computed map[string]any, mod *Modification, was, state map[string]any) map[string]any {
	out := map[string]any{}
	for path, marker := range computed {
		if now, _ := valueAt(state, path); !removes(mod.Before, mod.After, path) && reflect.DeepEqual(now, was[path]) {
			out[path] = marker
		}
	}
	return out
}

func appendNew(to []string, more ...string) []string {
	for _, s := range more {
		if !slices.Contains(to, s) {
			to = append(slices.Clone(to), s)
		}
	}
	return to
}
