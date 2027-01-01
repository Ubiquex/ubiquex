package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// ComputedMarkerKey is the key of a value that a change takes from another
// resource when it is applied: {"$computed": {"from": "<stack>.<type>.<name>.<path>"}}.
// It can also be in a string that holds JSON, such as a policy.
const ComputedMarkerKey = "$computed"

// References is what the ledger says about where the attributes of a live
// resource came from (UBI-358, UBI-361).
type References struct {
	// Computed is by path what an attribute was set from: a $computed marker,
	// or a string of JSON with some in it. The state has the value there. An
	// attribute that something else has changed since has none.
	Computed map[string]any
	// Needs is the other resources that a change had to apply first, without
	// an attribute that shows why.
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
	refs = References{Computed: map[string]any{}, CreatedBy: fold.CreatedBy.ID}
	needs := maps.Clone(fold.refs.needs)
	if needs == nil {
		needs = map[string]*Proposal{}
	}
	for path, t := range fold.refs.computed {
		if !t.rewritten {
			refs.Computed[path] = t.marker
			continue
		}
		for _, source := range sourcesIn(t.marker) {
			needs[source] = t.by
		}
	}
	for _, other := range slices.Sorted(maps.Keys(needs)) {
		if same, err := l.thereSince(chain, other, needs[other]); err != nil {
			return References{}, false, err
		} else if same {
			refs.Needs = append(refs.Needs, other)
		}
	}
	return refs, true, nil
}

// thereSince reports whether other is not a resource that was created only
// after by, which needed the one that was there before it.
func (l *Ledger) thereSince(chain []*Proposal, other string, by *Proposal) (bool, error) {
	addr, ok := ParseAddress(other)
	if !ok {
		return false, nil
	}
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil || !fold.Found {
		return true, err
	}
	at := func(p *Proposal) int {
		return slices.IndexFunc(chain, func(q *Proposal) bool { return q.ID == p.ID })
	}
	return at(fold.CreatedBy) <= at(by), nil
}

// trackedRefs is what a fold knows about where the attributes of a resource
// came from.
type trackedRefs struct {
	computed map[string]trackedRef // by path
	// needs is the resources that no attribute shows it needs, each with the
	// proposal that last said so.
	needs map[string]*Proposal
}

type trackedRef struct {
	marker any       // as in References.Computed
	by     *Proposal // what set it
	// rewritten means that the state has something else there than what was
	// sent. The provider writes a value its own way, or does not return it.
	rewritten bool
}

func (r *trackedRefs) need(addr string, by *Proposal) {
	if r.needs == nil {
		r.needs = map[string]*Proposal{}
	}
	r.needs[addr] = by
}

// sourcesIn is the resources that the markers in v name.
func sourcesIn(v any) []string {
	var out []string
	for _, from := range ComputedFrom(v) {
		if addr, _, ok := splitSource(from); ok {
			out = append(out, addr)
		}
	}
	return out
}

// splitSource splits <stack>.<type>.<name>.<path>.
func splitSource(from string) (addr, path string, ok bool) {
	parts := strings.SplitN(from, ".", 4)
	if len(parts) != 4 {
		return "", "", false
	}
	return strings.Join(parts[:3], "."), parts[3], true
}

// ComputedFrom is what the markers in v name, in no order.
func ComputedFrom(v any) []string {
	var out []string
	FillComputed(v, func(from string) (any, bool) {
		out = append(out, from)
		return "", true
	})
	return out
}

// FillComputed is v with value(from) in place of each $computed marker. ok is
// false if value has nothing for one of them. A string of JSON is only written
// again if it has a marker in it. A $join is put together, if what its parts have is
// something that a text can have in it. A part that value has a marker for stays one.
func FillComputed(v any, value func(from string) (any, bool)) (filled any, ok bool) {
	return fillComputed(v, value, func(any) (any, bool) { return nil, false })
}

// fillComputed is FillComputed, with joined(v) in place of a $join v, if it has
// something for it. That can have markers in it too.
func fillComputed(v any, value func(from string) (any, bool), joined func(v any) (any, bool)) (filled any, ok bool) {
	switch t := v.(type) {
	case map[string]any:
		if inner, is := t[ComputedMarkerKey].(map[string]any); is && len(t) == 1 {
			from, _ := inner["from"].(string)
			return value(from)
		}
		if parts, is := joinedParts(t); is {
			if as, has := joined(t); has {
				if _, done := as.(string); done {
					return as, true
				}
				return FillComputed(as, value)
			}
			filled := slices.Clone(parts)
			for i, part := range parts {
				if _, text := part.(string); text {
					continue // whatever is in it
				}
				if filled[i], ok = FillComputed(part, value); !ok {
					return nil, false
				}
			}
			return Join(filled)
		}
		out := make(map[string]any, len(t))
		for k, el := range t {
			if out[k], ok = fillComputed(el, value, joined); !ok {
				return nil, false
			}
		}
		return out, true
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			if out[i], ok = fillComputed(el, value, joined); !ok {
				return nil, false
			}
		}
		return out, true
	case string:
		if !strings.Contains(t, ComputedMarkerKey) {
			return t, true
		}
		in, err := DecodeEmbedded(t) // as the executor fills it in
		if err != nil || len(ComputedFrom(in)) == 0 {
			return t, true
		}
		if in, ok = fillComputed(in, value, joined); !ok {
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
				if _, is := JoinParts(t); !is {
					return true
				}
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
			if known := ra.Known(); len(known) > 0 {
				results[ra.Address.String()] = known
			}
		}
	}
	return func(from string) (any, bool) {
		addr, path, _ := splitSource(from)
		result, ok := results[addr]
		if !ok {
			return nil, false
		}
		raw, ok, err := DotGet(result, path)
		if err != nil || !ok {
			return nil, false
		}
		v, err := decodePlain(raw)
		return v, err == nil && !holdsMarker(v)
	}, nil
}

// decodePlain decodes raw as a fold does its states.
func decodePlain(raw json.RawMessage) (v any, err error) { return v, decimal.Unmarshal(raw, &v) }

// createdRefs is where the attributes in state, a resource that p just created,
// came from by node, its entry in p.
func (l *Ledger) createdRefs(p *Proposal, addr Address, node, state map[string]any) (trackedRefs, error) {
	refs := trackedRefs{computed: map[string]trackedRef{}}
	config := node["config"]
	known := map[string]any{}
	if recorded := p.recordedReferences(addr); len(recorded) > 0 {
		config = cloneValue(config)
		for path, source := range recorded {
			v, ok := valueThrough(config, path)
			if marked, set := setThrough(config, path, sourceMarker(source)); ok && set {
				known[source], config = v, marked
			}
		}
	}
	var after []string
	deps, _ := node["depends_on"].([]any)
	for _, d := range deps {
		if s, ok := d.(string); ok {
			after = append(after, s)
		}
	}
	after = append(after, p.recordedDependencies(addr)...)
	return refs, l.placeRefs(&refs, p, addr, map[string]any{"": config}, known, after, state)
}

// modifiedRefs is refs after p, a proposal that changed the resource by mod.
// had is what the state had before where refs has something, and markers is what
// p sent with a $computed in it, by path.
func (l *Ledger) modifiedRefs(refs trackedRefs, p *Proposal, mod *Modification, had, markers, state map[string]any) (trackedRefs, error) {
	out := trackedRefs{computed: stillReferred(refs.computed, mod, had, state), needs: maps.Clone(refs.needs)}
	if p.Kind != KindChange {
		return out, nil
	}
	if err := l.placeRefs(&out, p, mod.Target, markers, nil, append(slices.Clone(mod.DependsOn), p.recordedDependencies(mod.Target)...), state); err != nil {
		return out, err
	}
	for path, source := range p.recordedReferences(mod.Target) {
		at := leafOn(state, path)
		is, ok := valueAt(state, at)
		if !ok {
			continue
		}
		t, has := out.computed[at]
		if has && !t.rewritten && at != path {
			is = t.marker // it can have more than one in it
		}
		if marked, set := setThrough(is, attrpath.Rel(path, at), sourceMarker(source)); set {
			// A $join of which a part was not known is there already, and as what.
			out.computed[at] = trackedRef{marker: marked, by: p, rewritten: has && t.rewritten && at == path}
		}
	}
	return out, nil
}

// placeRefs adds to refs the markers in sent, what p set by path, by where
// state has what they were sent as, and what p had the resource wait for.
// known is what is sent for a marker that p itself did not make a value for, by its
// SourceText.
//
// A provider can give a list back in another order. In a sensitive attribute the
// state has a fingerprint, so what is set there is rewritten.
func (l *Ledger) placeRefs(refs *trackedRefs, p *Proposal, addr Address, sent, known map[string]any, after []string, state any) error {
	found := map[string]any{}
	for at, v := range sent {
		eachComputed(v, at, func(path string, marker any) { found[path] = marker })
	}
	// What an attribute shows does not have to be said by depends_on too. A
	// restore can have a create wait for a destroy, and that one is not needed.
	shown := map[string]bool{}
	for _, marker := range found {
		for _, source := range sourcesIn(marker) {
			shown[source] = true
		}
	}
	for _, from := range p.recordedReferences(addr) {
		for _, source := range sourcesIn(sourceMarker(from)) {
			shown[source] = true
		}
	}
	for _, other := range after {
		if !shown[other] && !p.destroys(other) {
			refs.need(other, p)
		}
	}
	if len(found) == 0 {
		return nil
	}
	applied, err := l.appliedValues(p.ID)
	if err != nil {
		return err
	}
	value := func(from string) (any, bool) {
		if v, ok := known[from]; ok {
			return v, true
		}
		return applied(from)
	}
	joined := func(v any) (any, bool) {
		source, err := SourceText(v)
		as, ok := known[source]
		return as, ok && err == nil
	}
	moved := map[string]any{} // what each was sent as that is not where it was sent
	for path, marker := range found {
		was, ok := fillComputed(marker, value, joined)
		if now, there := valueAt(state, path); ok && there && was != nil && sameValue(now, was) {
			refs.computed[path] = trackedRef{marker: marker, by: p}
		} else {
			moved[path] = was
		}
	}
	for _, path := range sortedPathsOf(moved) {
		if at, ok := refs.free(state, path, moved[path]); ok {
			refs.computed[at] = trackedRef{marker: found[path], by: p}
		} else if pathShape(path) == path {
			refs.computed[path] = trackedRef{marker: found[path], by: p, rewritten: true}
		} else {
			for _, source := range sourcesIn(found[path]) {
				refs.need(source, p)
			}
		}
	}
	return nil
}

// free is where state has v at the place of path in another element of the
// same list, and refs has nothing yet.
func (r *trackedRefs) free(state any, path string, v any) (at string, ok bool) {
	if v == nil || pathShape(path) == path {
		return "", false
	}
	var all []string
	eachValue(state, "", func(p string, now any) bool {
		if _, taken := r.computed[p]; !taken && pathShape(p) == pathShape(path) && sameValue(now, v) {
			all = append(all, p)
		}
		return true
	})
	if len(all) == 0 {
		return "", false
	}
	return slices.Min(all), true
}

// stillReferred is refs without what mod changed or took away. had is what the
// state had there before, by path. An element that is at another place in its
// list now is still the same one, and a string of JSON keeps what did not
// change in it.
func stillReferred(refs map[string]trackedRef, mod *Modification, had map[string]any, state any) map[string]trackedRef {
	out := trackedRefs{computed: map[string]trackedRef{}}
	changed := map[string]any{}
	for path, t := range refs {
		if removes(mod.Before, mod.After, path) {
			continue
		}
		if now, _ := valueAt(state, path); reflect.DeepEqual(now, had[path]) {
			out.computed[path] = t
		} else {
			changed[path] = now
		}
	}
	for _, path := range sortedPathsOf(changed) {
		t := refs[path]
		if marked, ok := stillInString(t.marker, had[path], changed[path]); ok {
			out.computed[path] = trackedRef{marker: marked, by: t.by}
		} else if at, ok := out.free(state, path, had[path]); ok {
			out.computed[at] = t
		}
	}
	return out.computed
}

// stillInString is now, a string of JSON that was had, with the markers of
// marker that did not change.
func stillInString(marker, had, now any) (marked any, ok bool) {
	var docs [3]any
	for i, v := range []any{marker, had, now} {
		s, is := v.(string)
		if !is {
			return nil, false
		}
		doc, err := DecodeEmbedded(s)
		if err != nil {
			return nil, false
		}
		docs[i] = doc
	}
	refs, was := map[string]trackedRef{}, map[string]any{}
	eachComputed(docs[0], "", func(path string, m any) {
		refs[path] = trackedRef{marker: m}
		was[path], _ = valueAt(docs[1], path)
	})
	still := stillReferred(refs, &Modification{}, was, docs[2])
	for path, t := range still {
		if was[path] == nil || !setValueAt(docs[2], path, t.marker) {
			delete(still, path)
		}
	}
	raw, err := json.Marshal(docs[2])
	return string(raw), err == nil && len(still) > 0
}

func sortedPathsOf(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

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

func (p *Proposal) destroys(addr string) bool {
	return slices.ContainsFunc(p.Delta.Destroys, func(d DestroyEntry) bool { return d.Address.String() == addr })
}

// sentValues is mod, which p applied, with what was sent in place of each
// marker in its after. A marker that nothing in the ledger answers stays.
func (l *Ledger) sentValues(p *Proposal, mod Modification) (Modification, map[string]any, error) {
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

// holdsMarker reports whether v has something in it that stands for a value.
func holdsMarker(v any) bool {
	_, refers := clearParts(v)
	return refers
}
