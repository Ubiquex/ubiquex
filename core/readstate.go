package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// What a provider doesn't return on a read (UBI-355). A provider is asked for
// a resource with the state it had, and many rely on it: what their API never
// returns, they leave as it was sent. Sent the lookup alone they answer null,
// which looks like somebody removed it. So a read of a resource the ledger
// holds as live sends what the ledger recorded.
//
// A sensitive attribute is left out, since the ledger has only its
// fingerprint, and a fingerprint is never sent as a value. If it comes back
// null then nobody has said anything about it. It is not known, which is not
// drift.

// Observation is what a read of a resource says.
type Observation struct {
	// State is the state as read, with a fingerprint for each sensitive
	// value. At each path of NotKnown it has the recorded fingerprint.
	State json.RawMessage
	Hash  string

	// NotKnown is the sensitive attributes that the ledger holds a
	// fingerprint of and the provider gave no value for, by dot-path.
	NotKnown []string

	// recordedAt is where the ledger's state has each path of NotKnown. A
	// list can come back in another order.
	recordedAt map[string]string

	// ResourceSchema is the provider's own schema for the type.
	ResourceSchema any
}

// compareWith fills in what is not known, now that State has what was read.
func (o *Observation) compareWith(recorded foldResult) (err error) {
	observed := o.State
	if o.State, o.recordedAt, err = keepFingerprints(recorded.State, observed); err != nil {
		return err
	}
	if len(recorded.Secrets) > 0 {
		was, err := decodeAny(recorded.State)
		if err != nil {
			return err
		}
		now, err := decodeAny(observed)
		if err != nil {
			return err
		}
		for path := range recorded.Secrets {
			// A provider can leave a password out of its answer to the apply
			// too. Then the state has null, and the fingerprint is only with
			// what was sent.
			before, had := valueAt(was, path)
			after, has := valueAt(now, path)
			if had && has && before == nil && after == nil {
				if o.recordedAt == nil {
					o.recordedAt = map[string]string{}
				}
				o.recordedAt[path] = path
			}
		}
	}
	for path := range o.recordedAt {
		o.NotKnown = append(o.NotKnown, path)
	}
	sort.Strings(o.NotKnown)
	return nil
}

// Sendable is State as a provider can be sent it, with nothing where it is not
// known.
func (o *Observation) Sendable() (json.RawMessage, error) {
	if len(o.NotKnown) == 0 {
		return o.State, nil
	}
	v, err := decodeAny(o.State)
	if err != nil {
		return nil, err
	}
	for _, path := range o.NotKnown {
		setValueAt(v, path, nil)
	}
	return json.Marshal(v)
}

// StateFitter is an optional StateReader capability: it returns the part of
// state, a recorded one, that the resource type's schema can still take. A
// newer provider version may have dropped an attribute.
type StateFitter interface {
	FitState(resourceSchema any, state json.RawMessage) json.RawMessage
}

// stateToSend is the current state to read addr with: what the ledger recorded,
// if it holds addr as live, without its sensitive attributes, and lookup's
// values over it.
func (l *Ledger) stateToSend(prov StateReader, resourceSchema any, addr Address, lookup json.RawMessage) (json.RawMessage, error) {
	if l == nil {
		return lookup, nil
	}
	recorded, found, err := l.FoldState(addr)
	if err != nil || !found {
		return lookup, err
	}
	return sendable(prov, resourceSchema, recorded, lookup)
}

func sendable(prov StateReader, resourceSchema any, state, lookup json.RawMessage) (json.RawMessage, error) {
	v, err := decodeAny(state)
	if err != nil {
		return nil, fmt.Errorf("decode recorded state: %w", err)
	}
	v, _ = withoutMarkers(v)
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if f, ok := prov.(StateFitter); ok {
		raw = f.FitState(resourceSchema, raw)
	}
	var sent, keys map[string]any
	if decimal.Unmarshal(raw, &sent) != nil || decimal.Unmarshal(lookup, &keys) != nil || sent == nil {
		return lookup, nil
	}
	return json.Marshal(over(sent, keys))
}

// over is state with the values of lookup. Of an object that both have, what lookup
// doesn't name stays: it can have only metadata.name of it (UBI-406).
func over(state, lookup map[string]any) map[string]any {
	for k, v := range lookup {
		in, ok := state[k].(map[string]any)
		if keys, both := v.(map[string]any); ok && both {
			v = over(in, keys)
		}
		state[k] = v
	}
	return state
}

// withoutMarkers is v without anything that stands for a value: a fingerprint
// or a reference. A list with one directly in it goes whole, since a gap
// would move its other elements.
func withoutMarkers(v any) (out any, ok bool) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 1 {
			for k := range t {
				if slices.Contains(markersInState, k) {
					return nil, false
				}
			}
		}
		m := make(map[string]any, len(t))
		for k, el := range t {
			if el, ok := withoutMarkers(el); ok {
				m[k] = el
			}
		}
		return m, true
	case []any:
		s := make([]any, len(t))
		for i, el := range t {
			el, ok := withoutMarkers(el)
			if !ok {
				return nil, false
			}
			s[i] = el
		}
		return s, true
	}
	return v, true
}

// keepFingerprints is observed with the fingerprint that recorded has wherever
// observed has nothing in its place, and the paths of those, each with its path
// in recorded.
//
// The elements of a list are paired by everything else that is in them, since
// a provider can return them in another order. What is left is paired by
// position if the lists are of one length.
func keepFingerprints(recorded, observed json.RawMessage) (json.RawMessage, map[string]string, error) {
	if !strings.Contains(string(recorded), RedactedMarkerKey) {
		return observed, nil, nil
	}
	was, err := decodeAny(recorded)
	if err != nil {
		return nil, nil, fmt.Errorf("decode recorded state: %w", err)
	}
	now, err := decodeAny(observed)
	if err != nil {
		return nil, nil, fmt.Errorf("decode observed state: %w", err)
	}
	now, kept := keepIn(was, now, "", "")
	if len(kept) == 0 {
		return observed, nil, nil
	}
	raw, err := json.Marshal(now)
	return raw, kept, err
}

func keepIn(was, now any, wasAt, path string) (any, map[string]string) {
	switch t := was.(type) {
	case map[string]any:
		if isRedactedMarker(t) {
			if now == nil {
				return t, map[string]string{path: wasAt}
			}
			return now, nil
		}
		n, ok := now.(map[string]any)
		if !ok || isRedactedMarker(n) {
			return now, nil
		}
		out := make(map[string]any, len(n))
		for k, el := range n {
			out[k] = el
		}
		kept := map[string]string{}
		for k, el := range t {
			got, k2 := keepIn(el, n[k], attrpath.Join(wasAt, k), attrpath.Join(path, k))
			if len(k2) > 0 {
				out[k] = got
				maps.Copy(kept, k2)
			}
		}
		return out, kept
	case []any:
		n, ok := now.([]any)
		if !ok {
			return now, nil
		}
		out := slices.Clone(n)
		kept := map[string]string{}
		paired, used := make([]bool, len(n)), make([]bool, len(t))
		pair := func(i, j int, only bool) bool {
			got, k := keepIn(t[j], n[i], attrpath.Join(wasAt, strconv.Itoa(j)), attrpath.Join(path, strconv.Itoa(i)))
			if only && !reflect.DeepEqual(got, t[j]) {
				return false
			}
			out[i], paired[i], used[j] = got, true, true
			maps.Copy(kept, k)
			return true
		}
		for i := range n {
			if i < len(t) {
				pair(i, i, true)
			}
		}
		for i := range n {
			for j := range t {
				if !paired[i] && !used[j] {
					pair(i, j, true)
				}
			}
		}
		if len(n) == len(t) {
			for i := range n {
				if !paired[i] && !used[i] {
					pair(i, i, false)
				}
			}
		}
		return out, kept
	}
	return now, nil
}

// ReadBack reads addr after the modify mod was sent and its result was not
// learned. echoed has the attributes of mod whose value came back only because
// it was sent, which say nothing about whether mod was made.
//
// The provider is sent the resource as it was before mod, and then as mod
// makes it. What the provider itself knows is the same in both answers. An
// attribute that follows what is sent, there and back again, is an echo. One
// that differs and does not follow is still changing, and err says so.
//
// Nothing is put in the place of a fingerprint here: state has null for a
// sensitive attribute that the provider does not return.
func ReadBack(ctx context.Context, prov StateReader, l *Ledger, addr Address, providerSource string, providerConfig, lookup json.RawMessage, mod Modification) (state json.RawMessage, echoed []string, err error) {
	recorded, found, err := l.FoldState(addr)
	if err != nil {
		return nil, nil, err
	}
	read := func(m Modification) (json.RawMessage, any, error) {
		o, err := readWith(ctx, prov, l, addr, providerSource, providerConfig, nil, func(resourceSchema any) (json.RawMessage, error) {
			if !found {
				return lookup, nil
			}
			sent, err := ApplyAfter(recorded, m)
			if err != nil {
				return nil, err
			}
			return sendable(prov, resourceSchema, sent, lookup)
		})
		if err != nil {
			return nil, nil, err
		}
		v, err := decodeAny(o)
		return o, v, err
	}
	asBefore := mod
	asBefore.Before, asBefore.After = mod.After, mod.Before
	state, first, err := read(asBefore)
	if err != nil || !found {
		return state, nil, err
	}
	_, second, err := read(mod)
	if err != nil {
		return nil, nil, err
	}
	differs := func(a, b any) (paths []string) {
		for path := range changedPaths(mod) {
			x, _ := valueAt(a, path)
			y, _ := valueAt(b, path)
			if !reflect.DeepEqual(x, y) {
				paths = append(paths, path)
			}
		}
		sort.Strings(paths)
		return paths
	}
	if echoed = differs(first, second); len(echoed) == 0 {
		return state, nil, nil
	}
	_, third, err := read(asBefore)
	if err != nil {
		return nil, nil, err
	}
	if moved := differs(first, third); len(moved) > 0 {
		return nil, nil, fmt.Errorf("%s changed while it was read back", strings.Join(moved, ", "))
	}
	return state, echoed, nil
}

func changedPaths(mod Modification) map[string]bool {
	paths := map[string]bool{}
	for _, side := range []map[string]json.RawMessage{mod.Before, mod.After} {
		for path := range side {
			paths[path] = true
		}
	}
	return paths
}

// WithoutPaths is mod without its changes at paths.
func (mod Modification) WithoutPaths(paths []string) Modification {
	out := mod
	out.Before, out.After = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for path := range changedPaths(mod) {
		if slices.Contains(paths, path) {
			continue
		}
		if v, ok := mod.Before[path]; ok {
			out.Before[path] = v
		}
		if v, ok := mod.After[path]; ok {
			out.After[path] = v
		}
	}
	return out
}
