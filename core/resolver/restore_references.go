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
	if err := json.Unmarshal(raw, &state); err != nil {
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
	return by, json.Unmarshal(raw, &by)
}

// needs is the resources that this one had to wait for, for a reason that no
// attribute shows, and that the restore creates.
func (o *old) needs() []string {
	return slices.DeleteFunc(slices.Clone(o.cameFrom.Needs), func(a string) bool {
		addr, ok := core.ParseAddress(a)
		return !ok || !o.creates[addr]
	})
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
		maps.DeleteFunc(after, func(k string, _ any) bool { return o.schema.IsProviderOwned(addr.Type, k) })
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
		case float64:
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
			if strings.ContainsAny(t, "{[") && json.Unmarshal([]byte(t), &doc) == nil {
				in(doc, path)
				return
			}
			in(t, path)
		case float64:
			in(t, path)
		}
	}
	walk(v, "")
	return out
}

// restoreCycle says what to do about a cycle.
func restoreCycle(err error) error {
	if !errors.Is(err, ErrCycleDetected) {
		return err
	}
	return fmt.Errorf("%w. Each of these has to wait for the next one, so no order works. "+
		"Create or change one of them first, in a change of its own that does not refer to the next, and then restore", err)
}

// order has each destroy of p wait for the destroy or modify of what refers to
// it, and each create for the destroys of its type, because what is destroyed
// can have the same name, or something else that only one can have. A destroy
// that has to wait for the create goes after it.
func (r *restorer) order(p *core.Proposal) error {
	if len(p.Delta.Destroys) == 0 {
		return nil
	}
	head, err := r.l.Head()
	if err != nil {
		return err
	}
	after := map[string][]string{} // what each has to wait for
	creates := make([]map[string]json.RawMessage, len(p.Delta.Creates))
	created := make([]core.Address, len(creates))
	isCreate := map[string]bool{}
	for i, raw := range p.Delta.Creates {
		if err := json.Unmarshal(raw, &creates[i]); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &created[i]); err != nil {
			return err
		}
		var deps []string
		if d := creates[i]["depends_on"]; d != nil {
			if err := json.Unmarshal(d, &deps); err != nil {
				return err
			}
		}
		after[created[i].String()] = deps
		isCreate[created[i].String()] = true
	}
	touched := map[string]core.Address{} // what is there now and is changed or destroyed
	for _, m := range p.Delta.Modifies {
		touched[m.Target.String()] = m.Target
		after[m.Target.String()] = m.DependsOn
	}
	destroys := map[string]bool{}
	for _, d := range p.Delta.Destroys {
		touched[d.Address.String()] = d.Address
		destroys[d.Address.String()] = true
		// What is created was not there to refer to it.
		after[d.Address.String()] = slices.DeleteFunc(slices.Clone(d.DependsOn), func(a string) bool { return isCreate[a] })
	}
	waits := func(a, b string) bool {
		seen := map[string]bool{}
		var walk func(string) bool
		walk = func(at string) bool {
			if at == b {
				return true
			}
			if seen[at] {
				return false
			}
			seen[at] = true
			return slices.ContainsFunc(after[at], walk)
		}
		return walk(a)
	}
	first := func(a, b string) { // a before b
		if !slices.Contains(after[b], a) {
			after[b] = append(after[b], a)
			slices.Sort(after[b])
		}
	}
	names := slices.Sorted(maps.Keys(touched))
	needs := map[string][]string{}
	for _, name := range names {
		refs, _, err := r.l.ReferencesAt(head, touched[name])
		if err != nil {
			return err
		}
		for _, path := range slices.Sorted(maps.Keys(refs.Computed)) {
			for _, from := range core.ComputedFrom(refs.Computed[path]) {
				if to, _, err := splitRefTarget(from); err == nil && to != name && destroys[to] {
					first(name, to)
				}
			}
		}
		needs[name] = refs.Needs
	}
	if _, err := topoSort(slices.Sorted(maps.Keys(after)), func(a string) []string { return after[a] }); err != nil {
		return err
	}
	// These are left out where they would make a cycle.
	for _, name := range names {
		for _, to := range needs[name] {
			if destroys[to] && !waits(name, to) {
				first(name, to)
			}
		}
	}
	for i, addr := range created {
		for _, d := range p.Delta.Destroys {
			if d.Address.Type == addr.Type && !waits(d.Address.String(), addr.String()) {
				first(d.Address.String(), addr.String())
			}
		}
		if deps := after[addr.String()]; len(deps) > 0 {
			raw, err := json.Marshal(deps)
			if err != nil {
				return err
			}
			creates[i]["depends_on"] = raw
			if p.Delta.Creates[i], err = json.Marshal(creates[i]); err != nil {
				return err
			}
		}
	}
	for i := range p.Delta.Destroys {
		p.Delta.Destroys[i].DependsOn = after[p.Delta.Destroys[i].Address.String()]
	}
	return nil
}
