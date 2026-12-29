package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// ErrNotRestorable means a restore would have to set a sensitive attribute
// whose value it has no way to send.
var ErrNotRestorable = errors.New("sensitive attributes that can't be restored")

// ComputedPlacer is an optional SchemaInspector capability: IsComputed for an
// attribute at any depth, with the index of a list element as a segment.
type ComputedPlacer interface {
	IsComputedAt(typeName, path string) bool
}

// Restore is the change that takes a stack from what the ledger has now to
// what it had at target, one of the stack's own proposals (UBI-227). It is an
// ordinary change, resolved like any other: a resource that was there then
// and is not now is created, one that differs is modified, one that was not
// there is destroyed. It is worked out from the ledger alone. Ship finds out,
// as for any change, whether a resource is still what the ledger says.
//
// What was there then is what the fold makes of the ledger up to target, so a
// change that never took effect has no part in it. The values are taken as
// they were recorded, one that came through a $cross included. So are the
// sources: leaving them out would say that nothing declares the resource.
//
// A sensitive attribute is set from the declared secret it was set from then
// (ADR 0013). If the ledger has no complete reference for one that has to be
// set, or the stack no longer declares the name, the restore is refused and
// the error names every such attribute (ErrNotRestorable).
//
// An attribute that the provider can compute is put back if a change set it.
// If none did, its value was the provider's own choice, and is not sent. One
// that is then not as it was is in left, and in the proposal's resolution
// inputs (core.NotRestored).
//
// A value that came from another resource, such as its id, is taken from that
// resource again if the ledger says that it did and the restore creates that
// one again, or it has been since (UBI-358). If the ledger does not say so,
// but the provider had made that same value for such a resource, the value is
// sent as it was, and left says so (core.OldValue).
//
// The stack's settings are not restored: providers are the ones that it has now.
// If they have changed since target, the proposal says so (core.SettingsKept).
//
// opts are what Resolve takes, WithSecrets among them. If nothing has to
// change, the proposal has an empty delta.
func Restore(l *core.Ledger, providers []DeclaredProvider, target *core.Proposal, summary string, knownDependents []string, opts ...ResolveOption) (p *core.Proposal, left []core.ResolutionInput, err error) {
	if err := LearnSensitive(l, providers); err != nil {
		return nil, nil, err
	}
	was, err := l.AddressesAt(target.ID, target.Stack, false)
	if err != nil {
		return nil, nil, err
	}
	is, err := l.Addresses(target.Stack, false)
	if err != nil {
		return nil, nil, err
	}
	r := restorer{l: l, providers: providers, head: target.ID, options: applyResolveOptions(opts), creates: map[core.Address]bool{}, then: map[core.Address]bool{}, done: map[core.Address]*restored{}}
	for _, e := range was {
		r.then[e.Address], r.creates[e.Address] = true, true
	}
	for _, e := range is {
		delete(r.creates, e.Address)
	}
	intent := &IntentFile{SchemaVersion: 1, Kind: IntentFileKind, Stack: target.Stack, Intent: core.Intent{Summary: summary}, Resources: []ResourceIntent{}}
	for _, e := range is {
		if r.then[e.Address] {
			continue
		}
		state, _, err := l.FoldState(e.Address)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Address, err)
		}
		r.unsettledIn(e.Address, nil, state)
		intent.Destroys = append(intent.Destroys, e.Address.String())
	}
	sort.Strings(intent.Destroys)
	for _, e := range was {
		done, err := r.resource(e.Address)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Address, err)
		}
		if done.intent != nil {
			intent.Resources = append(intent.Resources, *done.intent)
		}
	}
	if err := r.refused(); err != nil {
		return nil, nil, err
	}
	if err := r.oldValues(); err != nil {
		return nil, nil, err
	}
	if p, err = Resolve(l, providers, intent, knownDependents, append(slices.Clone(opts), recordedValues())...); err != nil {
		return nil, nil, restoreCycle(err)
	}
	if err := l.AddReferences(p, r.used); err != nil {
		return nil, nil, err
	}
	if err := l.AddDependencies(p, r.needed); err != nil {
		return nil, nil, err
	}
	if err := r.order(p); err != nil {
		return nil, nil, err
	}
	about, err := l.RestoreTarget(target)
	if err != nil {
		return nil, nil, err
	}
	p.Intent.Sources = append(p.Intent.Sources, core.IntentSource{Kind: core.IntentSourceRestore, Ref: target.ID})
	if kept, changed, err := l.SettingsKept(target); err != nil {
		return nil, nil, err
	} else if changed {
		r.left = append(r.left, kept)
	}
	p.Resolution.Inputs = append(append(p.Resolution.Inputs, about), r.left...)
	return p, r.left, nil
}

// restorer works out what a restore does to each resource, and collects why
// it can't.
type restorer struct {
	l         *core.Ledger
	providers []DeclaredProvider
	head      string
	options   resolveOptions

	creates map[core.Address]bool // what was there then and is not now
	done    map[core.Address]*restored
	then    map[core.Address]bool // what was there then
	used    []core.Reference      // to what is there already
	needed  []core.Dependency     // the same, for a reason that no attribute shows

	left       []core.ResolutionInput
	unsettled  []string
	unsendable []string
}

func (r *restorer) refused() error {
	var errs []error
	if len(r.unsettled) > 0 {
		sort.Strings(r.unsettled)
		errs = append(errs, fmt.Errorf("%s: %w. A state from before that has no value to go back to there", strings.Join(r.unsettled, "; "), core.ErrUnsettled))
	}
	if len(r.unsendable) > 0 {
		sort.Strings(r.unsendable)
		errs = append(errs, fmt.Errorf("%w: %s. The ledger keeps the name of a secret and never a value. "+
			"Set the attribute from a secret that %s, in a change of your own: %s. %s",
			ErrNotRestorable, strings.Join(r.unsendable, "; "), r.options.declares(), secretForm(r.options.secrets), DeclaredSecrets(r.options.secrets, r.options.inSettings)))
	}
	return errors.Join(errs...)
}

// unsettledIn notes what the ledger doesn't say of a resource that the
// restore touches, then or now.
func (r *restorer) unsettledIn(addr core.Address, then, now json.RawMessage) {
	for _, side := range []struct {
		state json.RawMessage
		when  string
	}{{then, "was then"}, {now, "is now"}} {
		for _, path := range core.UnsettledPaths(side.state) {
			r.unsettled = append(r.unsettled, fmt.Sprintf("%s: %s, as it %s", addr, path, side.when))
		}
	}
}

// restored is one resource that was there then.
type restored struct {
	old    *old
	intent *ResourceIntent // what has to be done to it, or nil for nothing
}

// resource works out what has to be done to a resource that was there then. If
// it is asked about one that it is at, which two that refer to each other lead
// to, that one has no old yet.
func (r *restorer) resource(addr core.Address) (*restored, error) {
	if done := r.done[addr]; done != nil {
		return done, nil
	}
	r.done[addr] = &restored{}
	o, ri, err := r.workOut(addr)
	if err != nil {
		return nil, err
	}
	*r.done[addr] = restored{old: o, intent: ri}
	return r.done[addr], nil
}

func (r *restorer) workOut(addr core.Address) (*old, *ResourceIntent, error) {
	then, found, err := r.l.FoldStateAt(r.head, addr)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, fmt.Errorf("the ledger lists it as live at %s and has no state for it, which should never happen; please report it", r.head)
	}
	now, live, err := r.l.FoldState(addr)
	if err != nil {
		return nil, nil, err
	}
	provider, err := InferProvider(r.providers, addr.Type, nil)
	if err != nil {
		return nil, nil, err
	}
	sources, _, err := r.l.FoldSourcesAt(r.head, addr)
	if err != nil {
		return nil, nil, err
	}
	o := &old{restorer: r, addr: addr, schema: provider.Schema, then: then, now: now}
	if err := o.read(); err != nil {
		return nil, nil, err
	}
	if err := o.refer(); err != nil {
		return nil, nil, err
	}
	ri := &ResourceIntent{Type: addr.Type, Name: addr.Name, Op: OpCreate, Sources: sources, DependsOn: o.needs()}
	if live {
		ri.Op = OpModify
		if changes, err := o.modify(); err != nil || !changes {
			return o, nil, err
		}
	} else if err := o.create(); err != nil {
		return nil, nil, err
	}
	r.unsettledIn(addr, then, now)
	ri.Config, err = json.Marshal(asReferences(o.config))
	return o, ri, err
}

// old is one resource as it was then, on its way to a config.
type old struct {
	*restorer
	addr   core.Address
	schema SchemaInspector

	then, now     json.RawMessage
	was, is       map[string]interface{} // decoded, and is is nil if the resource is gone
	refs, nowRefs map[string]json.RawMessage

	config map[string]interface{}
	// provider is the paths in config of the values that the provider made.
	provider map[string]bool
	// noValue is the sensitive attributes that a change had set and that the
	// ledger has neither a value nor a complete reference for: the provider
	// returned nothing.
	noValue []string
	// cameFrom is where the attributes came from, then.
	cameFrom core.References
	// set and setNow report whether a change set what is at a path, then and
	// now.
	set, setNow func(path string) (bool, error)
}

// read makes config of the state then: what the provider chose left out, and
// a reference wherever there is a complete one.
func (o *old) read() (err error) {
	if err := json.Unmarshal(o.then, &o.was); err != nil {
		return fmt.Errorf("decode the state then: %w", err)
	}
	if err := json.Unmarshal(o.then, &o.config); err != nil {
		return fmt.Errorf("decode the state then: %w", err)
	}
	if len(o.now) > 0 {
		if err := json.Unmarshal(o.now, &o.is); err != nil {
			return fmt.Errorf("decode the state now: %w", err)
		}
		if o.nowRefs, err = o.l.SecretReferences(o.addr); err != nil {
			return err
		}
	}
	if o.refs, err = o.l.SecretReferencesAt(o.head, o.addr); err != nil {
		return err
	}
	if o.set, err = o.l.SetByChangeAt(o.head, o.addr); err != nil {
		return err
	}
	head, err := o.l.Head()
	if err != nil {
		return err
	}
	if o.setNow, err = o.l.SetByChangeAt(head, o.addr); err != nil {
		return err
	}
	for k := range o.config {
		if !o.schema.IsComputed(o.addr.Type, k) {
			continue
		}
		keep, err := o.set(attrpath.Of(k))
		if err != nil {
			return err
		}
		if !keep && o.is != nil && o.was[k] != nil && !o.schema.IsProviderOwned(o.addr.Type, k) && len(redactedIn(k, o.was[k])) == 0 {
			// A change has set it since. What it was before is known.
			if keep, err = o.setNow(attrpath.Of(k)); err != nil {
				return err
			}
		}
		if !keep {
			delete(o.config, k)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(o.refs)) {
		if !core.CompleteReference(o.refs[path]) {
			continue
		}
		var ref interface{}
		if err := json.Unmarshal(o.refs[path], &ref); err != nil {
			return err
		}
		if !core.SetValueAt(o.config, path, ref) {
			o.noValue = append(o.noValue, path)
		}
	}
	o.provider = map[string]bool{}
	raw, err := json.Marshal(o.config)
	if err != nil {
		return err
	}
	placer, _ := o.schema.(ComputedPlacer)
	for _, path := range core.RedactedPaths(raw) {
		if placer == nil || !placer.IsComputedAt(o.addr.Type, path) {
			continue
		}
		set, err := o.set(path)
		if err != nil {
			return err
		}
		if !set {
			o.provider[path] = true
		}
	}
	for _, path := range sensitiveNulls(o.schema, o.addr.Type, o.config) {
		set, err := o.set(path)
		if err != nil {
			return err
		}
		if set {
			o.noValue = append(o.noValue, path)
		}
	}
	return nil
}

func (o *old) create() error {
	for _, k := range slices.Sorted(maps.Keys(o.was)) {
		if _, kept := o.config[k]; kept {
			continue
		}
		hidden := redactedIn(k, o.was[k])
		for _, path := range hidden {
			o.notRestored(path, core.NotRestoredNewValue)
		}
		if len(hidden) == 0 && !o.schema.IsProviderOwned(o.addr.Type, k) && !isEmpty(o.was[k]) {
			o.notRestored(attrpath.Of(k), core.NotRestoredNewValue)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(o.provider)) {
		o.notRestored(path, core.NotRestoredNewValue)
		core.RemoveValueAt(o.config, path)
	}
	raw, err := json.Marshal(o.config)
	if err != nil {
		return err
	}
	o.needsValue(append(core.RedactedPaths(raw), o.noValue...))
	o.needsNames(o.refs)
	// A state has null for what was never set, and a config leaves it out.
	maps.DeleteFunc(o.config, func(_ string, v interface{}) bool { return v == nil })
	return nil
}

// modify makes config what the resource is modified to, and reports whether
// that changes anything.
func (o *old) modify() (changes bool, err error) {
	for path := range o.provider {
		if v, ok := core.ValueAt(o.is, path); ok {
			core.SetValueAt(o.config, path, v)
		}
	}
	before, after, kept, err := o.diff()
	if err != nil {
		return false, err
	}
	// What the provider made inside a list that changes has to go with it,
	// and can't.
	again := false
	for _, path := range core.RedactedPathsIn(after) {
		if o.provider[path] {
			core.RemoveValueAt(o.config, path)
			o.notRestored(path, core.NotRestoredNewValue)
			again = true
		}
	}
	if again {
		if before, after, kept, err = o.diff(); err != nil {
			return false, err
		}
	}
	for _, path := range o.noValue {
		since, err := o.l.ChangedSince(o.head, o.addr, path)
		if err != nil {
			return false, err
		}
		if since {
			o.needsValue([]string{path})
			changes = true
		}
	}
	changes = changes || len(before)+len(after) > 0
	o.needsValue(core.RedactedPathsIn(after))
	touched := core.SecretsUnder(o.refs, before, after)
	o.needsNames(touched)
	// One that stays as it is keeps what the ledger has there, so nothing
	// asks whether its name is still declared, as nothing would for a modify
	// that somebody wrote.
	for path := range o.refs {
		if _, changed := touched[path]; changed {
			continue
		}
		if v, ok := core.ValueAt(kept, path); ok {
			core.SetValueAt(o.config, path, v)
		} else {
			core.RemoveValueAt(o.config, path)
		}
	}
	return changes, o.leftAsItIs()
}

func (o *old) diff() (before, after map[string]json.RawMessage, kept map[string]interface{}, err error) {
	// Resolve does the same with what a modify leaves out.
	config := maps.Clone(o.config)
	for k, v := range o.is {
		if _, present := config[k]; !present && o.schema.IsComputed(o.addr.Type, k) {
			config[k] = v
		}
	}
	return diffModify(o.schema, o.addr.Type, o.now, config, o.nowRefs)
}

// leftAsItIs notes what a modify can't put back, or can't see.
func (o *old) leftAsItIs() error {
	owner := schemaOwnershipAdapter{schema: o.schema, typeName: o.addr.Type}
	for _, k := range slices.Sorted(maps.Keys(o.was)) {
		if _, kept := o.config[k]; kept || o.schema.IsProviderOwned(o.addr.Type, k) {
			continue
		}
		was, err := json.Marshal(map[string]interface{}{k: o.was[k]})
		if err != nil {
			return err
		}
		is, err := json.Marshal(map[string]interface{}{k: o.is[k]})
		if err != nil {
			return err
		}
		before, after, err := core.DiffAttributes(is, was)
		if err != nil {
			return err
		}
		if before, after = core.FilterNormalizationNoise(before, after, owner); len(before)+len(after) > 0 {
			o.notRestored(attrpath.Of(k), core.NotRestoredProviderSets)
		}
	}
	for _, path := range sensitiveNulls(o.schema, o.addr.Type, o.is) {
		if v, _ := core.ValueAt(o.was, path); v != nil || o.refs[path] != nil || slices.Contains(o.noValue, path) {
			continue
		}
		set, err := o.setNow(path)
		if err != nil {
			return err
		}
		if set {
			o.notRestored(path, core.NotRestoredNotReturned)
		}
	}
	return nil
}

func (o *old) notRestored(path, why string) {
	o.left = append(o.left, core.NotRestored(o.addr, path, why))
}

// needsValue notes that the restore has to set paths and has nothing to set
// them from.
func (o *old) needsValue(paths []string) {
	for _, path := range paths {
		why := "the ledger has no secret for it"
		if o.refs[path] != nil {
			why = "only a part of it was set from a declared secret"
			if core.CompleteReference(o.refs[path]) {
				why = "the ledger does not show where in the resource it was"
			}
		}
		o.unsendable = append(o.unsendable, fmt.Sprintf("%s: %s (%s)", o.addr, path, why))
	}
}

// needsNames notes each of refs that names a secret the stack does not
// declare.
func (o *old) needsNames(refs map[string]json.RawMessage) {
	for path, ref := range refs {
		if !core.CompleteReference(ref) {
			continue
		}
		names, _ := core.SecretNames(ref)
		names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(o.options.secrets, n) })
		if len(names) > 0 {
			o.unsendable = append(o.unsendable, fmt.Sprintf("%s: %s (it was set from %s, which the stack does not declare)", o.addr, path, strings.Join(names, ", ")))
		}
	}
}

// redactedIn is where v, the attribute k, has a fingerprint.
func redactedIn(k string, v interface{}) []string {
	raw, err := json.Marshal(map[string]interface{}{k: v})
	if err != nil {
		return nil
	}
	return core.RedactedPaths(raw)
}

func isEmpty(v interface{}) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case float64:
		return t == 0
	case string:
		return t == ""
	case []interface{}:
		return len(t) == 0
	case map[string]interface{}:
		return len(t) == 0
	}
	return false
}

// sensitiveNulls is where state has null for a sensitive attribute, sorted.
func sensitiveNulls(schema SchemaInspector, typeName string, state map[string]interface{}) []string {
	var out []string
	// place is what the schema knows an attribute by, without the indexes.
	var walk func(v interface{}, place, path string)
	walk = func(v interface{}, place, path string) {
		switch t := v.(type) {
		case nil:
			if place != "" && schema.IsSensitive(typeName, place) {
				out = append(out, path)
			}
		case map[string]interface{}:
			for k, el := range t {
				walk(el, attrpath.Join(place, k), attrpath.Join(path, k))
			}
		case []interface{}:
			for i, el := range t {
				walk(el, place, attrpath.Join(path, fmt.Sprint(i)))
			}
		}
	}
	walk(state, "", "")
	sort.Strings(out)
	return out
}
