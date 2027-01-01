package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// What a restore does about values that came from another resource (UBI-358).

// refer puts, wherever the ledger says that a value then came from another
// resource, what that resource has now. What it only has once the restore is
// applied is a $computed marker.
func (o *old) refer() (err error) {
	var found bool
	if o.cameFrom, found, err = o.l.ReferencesAt(o.head, o.addr); err != nil || !found {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(o.cameFrom.Computed)) {
		if _, there := core.ValueAt(o.config, path); !there {
			continue // the provider's own
		}
		marker := o.cameFrom.Computed[path]
		values := map[string]any{}
		changed := false
		for _, from := range slices.Sorted(slices.Values(core.ComputedFrom(marker))) {
			v, other, err := o.valueOf(from)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			values[from] = v
			changed = changed || other
		}
		// What another resource has already is sent as a value, and where it
		// came from goes with it (UBI-361).
		core.EachSource(marker, path, func(at string, source any) {
			known := slices.ContainsFunc(core.ComputedFrom(source), func(from string) bool {
				return values[from] != nil && len(core.ComputedFrom(values[from])) == 0
			})
			if from, err := core.SourceText(source); known && err == nil {
				o.used = append(o.used, core.Reference{Resource: o.addr, Path: at, From: from})
			}
		})
		if !changed {
			continue
		}
		if v, ok := core.FillComputed(marker, func(from string) (any, bool) { return values[from], values[from] != nil }); ok {
			core.SetValueAt(o.config, path, v)
		}
	}
	return nil
}

// valueOf is what from, an attribute with its address, has once the restore is
// applied, and whether that is another value than then. It is nil if the
// resource it is of is not known.
func (r *restorer) valueOf(from string) (v any, other bool, err error) {
	marker := map[string]any{core.ComputedMarkerKey: map[string]any{"from": from}}
	target, path, err := splitRefTarget(from)
	if err != nil {
		return nil, false, err
	}
	addr, ok := core.ParseAddress(target)
	if !ok {
		return nil, false, fmt.Errorf("%w: %q is not a valid address", ErrRefNotFound, target)
	}
	if r.creates[addr] {
		return marker, true, nil
	}
	then, found, err := r.at(addr, path, r.l.FoldStateAt, r.head)
	if err != nil || !found {
		return nil, false, err
	}
	now, found, err := r.at(addr, path, func(_ string, a core.Address) (json.RawMessage, bool, error) { return r.l.FoldState(a) }, "")
	if err != nil || !found {
		return nil, false, err
	}
	// The restore can change it on the other resource too. What it sends there
	// is known, but what the provider makes of the rest is not, except for what
	// the resource is looked up by.
	done, err := r.resource(addr)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", addr, err)
	}
	if done.intent != nil {
		if sent, ok := core.AttributeAt(done.old.config, path); ok && sent != nil {
			return sent, !reflect.DeepEqual(then, sent), nil
		}
		by, err := r.lookup(addr)
		if err != nil {
			return nil, false, err
		}
		if _, stays := by[path]; !stays && !reflect.DeepEqual(then, now) {
			return marker, true, nil
		}
	}
	return now, !reflect.DeepEqual(then, now), nil
}

// at is the value at path in the state that fold has for addr.
func (r *restorer) at(addr core.Address, path string, fold func(string, core.Address) (json.RawMessage, bool, error), head string) (v any, found bool, err error) {
	raw, found, err := fold(head, addr)
	if err != nil || !found {
		return nil, false, err
	}
	var state map[string]any
	if err := decimal.Unmarshal(raw, &state); err != nil {
		return nil, false, err
	}
	v, found = core.AttributeAt(state, path)
	return v, found && v != nil, nil
}

// lookup is what addr is looked up by.
func (r *restorer) lookup(addr core.Address) (by map[string]any, err error) {
	raw, found, err := r.l.LastLookup(addr)
	if err != nil || !found {
		return nil, err
	}
	return by, decimal.Unmarshal(raw, &by)
}

// needs is the resources that this one had to wait for, for a reason that no
// attribute shows, and that the restore creates. One that is still there is
// noted, and the restore records it (UBI-362).
func (o *old) needs() (wait []string) {
	for _, a := range o.cameFrom.Needs {
		addr, ok := core.ParseAddress(a)
		switch {
		case !ok:
		case o.creates[addr]:
			wait = append(wait, a)
		case o.restorer.then[addr]:
			o.needed = append(o.needed, core.Dependency{Resource: o.addr, On: addr})
		}
	}
	return wait
}

// asReferences is config as an intent has it: with a $ref for each $computed.
func asReferences(config map[string]any) any {
	v, _ := core.FillComputed(config, func(from string) (any, bool) {
		return map[string]any{markerRef: map[string]any{"to": from}}, true
	})
	return v
}

// source is an attribute of a resource.
type source struct {
	addr core.Address
	path string
}

// oldValues notes each attribute that has, once the restore is applied, a
// value that the provider had made for another resource, which has been created
// again since then or is now, and that nothing says came from there. Whether it
// was meant to refer to that resource is not known.
func (r *restorer) oldValues() error {
	made := map[any][]source{}
	addrs := slices.SortedFunc(maps.Keys(r.done), func(a, b core.Address) int { return strings.Compare(a.String(), b.String()) })
	for _, addr := range addrs {
		if err := r.done[addr].old.madeThen(made); err != nil {
			return fmt.Errorf("%s: %w", addr, err)
		}
	}
	if len(made) == 0 {
		return nil
	}
	for _, addr := range addrs {
		o, intent := r.done[addr].old, r.done[addr].intent
		after := maps.Clone(o.is)
		if intent != nil {
			if after == nil {
				after = map[string]any{}
			}
			maps.Copy(after, o.config)
		}
		maps.DeleteFunc(after, func(k string, _ any) bool { return o.schema.Place(addr.Type, attrpath.Of(k)).Owned })
		has := leaves(after)
		for _, path := range slices.Sorted(maps.Keys(has)) {
			now, _ := core.ValueAt(o.is, path)
			was, _ := core.ValueAt(after, path)
			sent := !reflect.DeepEqual(now, was)
			said := map[core.Address]bool{addr: true}
			for _, v := range has[path] {
				for _, s := range made[v] {
					if !said[s.addr] {
						said[s.addr] = true
						r.left = append(r.left, core.OldValue(addr, path, sent, s.addr, s.path))
					}
				}
			}
		}
	}
	return nil
}

// madeThen adds to made the values that the provider had made for o, if o has
// other ones now, or will have. What it is looked up by comes first.
func (o *old) madeThen(made map[any][]source) error {
	if !o.creates[o.addr] {
		head, err := o.l.Head()
		if err != nil {
			return err
		}
		if now, _, err := o.l.ReferencesAt(head, o.addr); err != nil || now.CreatedBy == o.cameFrom.CreatedBy {
			return err
		}
	}
	by, err := o.lookup(o.addr)
	if err != nil {
		return err
	}
	placer, _ := o.schema.(ComputedPlacer)
	has := leaves(o.was)
	paths := slices.SortedFunc(maps.Keys(has), func(a, b string) int {
		_, first := by[a]
		_, second := by[b]
		if first != second {
			return map[bool]int{true: -1, false: 1}[first]
		}
		return strings.Compare(a, b)
	})
	for _, path := range paths {
		keys, err := attrpath.Split(path)
		if err != nil {
			return err
		}
		if !o.schema.IsComputed(o.addr.Type, keys[0]) && (placer == nil || !placer.IsComputedAt(o.addr.Type, path)) {
			continue
		}
		if set, err := o.set(path); err != nil {
			return err
		} else if set {
			continue
		}
		was, _ := core.ValueAt(o.was, path)
		if is, _ := core.ValueAt(o.is, path); reflect.DeepEqual(is, was) {
			continue
		}
		for _, v := range has[path] {
			// A number tells one resource from another only if it is an id.
			if _, id := by[path]; id || reflect.TypeOf(v).Kind() == reflect.String {
				made[v] = append(made[v], source{o.addr, path})
			}
		}
	}
	return nil
}

// leaves is the strings and numbers in v by path, and for a string of JSON
// those in it too. What a marker stands for is left out.
func leaves(v any) map[string][]any {
	out := map[string][]any{}
	var walk func(v any, path string)
	var in func(v any, path string)
	in = func(v any, path string) {
		switch t := v.(type) {
		case string:
			if t != "" {
				out[path] = append(out[path], t)
			}
		case json.Number:
			out[path] = append(out[path], t)
		case map[string]any:
			if !isAnyMarkerShape(t) {
				for _, k := range slices.Sorted(maps.Keys(t)) {
					in(t[k], path)
				}
			}
		case []any:
			for _, el := range t {
				in(el, path)
			}
		}
	}
	walk = func(v any, path string) {
		switch t := v.(type) {
		case map[string]any:
			if len(t) == 1 && strings.HasPrefix(slices.Collect(maps.Keys(t))[0], "$") {
				return
			}
			for k, el := range t {
				walk(el, attrpath.Join(path, k))
			}
		case []any:
			for i, el := range t {
				walk(el, attrpath.Join(path, fmt.Sprint(i)))
			}
		case string:
			var doc any
			if strings.ContainsAny(t, "{[") && decimal.Unmarshal([]byte(t), &doc) == nil {
				in(doc, path)
				return
			}
			in(t, path)
		case json.Number:
			in(t, path)
		}
	}
	walk(v, "")
	return out
}

// restoreCycle says what to do about a cycle.
func restoreCycle(err error) error {
	if !errors.Is(err, ErrCycleDetected) || errors.Is(err, errDestroyCycle) {
		return err
	}
	return fmt.Errorf("%w. Each of these has to wait for the next one, so no order works. "+
		"Create or change one of them first, in a change of its own that does not refer to the next, and then restore", err)
}

// order has each create of p wait for the destroys of its type, because what is
// destroyed can have the same name, or something else that only one can have. A
// destroy that has to wait for the create goes after it.
func (r *restorer) order(p *core.Proposal) error {
	if len(p.Delta.Destroys) == 0 {
		return nil
	}
	after := map[string][]string{} // what each has to wait for
	for _, d := range p.Delta.Destroys {
		after[d.Address.String()] = d.DependsOn
	}
	for _, m := range p.Delta.Modifies {
		after[m.Target.String()] = m.DependsOn
	}
	creates := make([]map[string]json.RawMessage, len(p.Delta.Creates))
	created := make([]core.Address, len(creates))
	for i, raw := range p.Delta.Creates {
		var deps struct {
			After []string `json:"depends_on"`
		}
		for _, into := range []any{&creates[i], &created[i], &deps} {
			if err := json.Unmarshal(raw, into); err != nil {
				return err
			}
		}
		after[created[i].String()] = deps.After
	}
	for i, addr := range created {
		deps := after[addr.String()]
		for _, d := range p.Delta.Destroys {
			if gone := d.Address.String(); d.Address.Type == addr.Type && !reaches(after, gone, addr.String()) {
				deps = append(deps, gone)
			}
		}
		if len(deps) == 0 {
			continue
		}
		slices.Sort(deps)
		after[addr.String()] = deps
		raw, err := json.Marshal(deps)
		if err != nil {
			return err
		}
		creates[i]["depends_on"] = raw
		if p.Delta.Creates[i], err = json.Marshal(creates[i]); err != nil {
			return err
		}
	}
	return nil
}
