package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// inputKindReference is a resolution input that says where a change took a
// value from that it has in clear: Resource is what it sets, From the path of
// the attribute, and Status the attribute of the other resource, as
// <stack>.<type>.<name>.<path> (UBI-361). The path goes on into a string that
// holds JSON. A value that is not known until the change is applied has a
// $computed marker in its place instead.
//
// Status is a $join as JSON if the value is a text that was put together (UBI-429),
// with a $computed for each attribute in it, also for one that was known.
const inputKindReference = "recorded_reference"

// Reference is one attribute that takes its value from another resource's.
type Reference struct {
	Resource Address
	Path     string
	From     string // <stack>.<type>.<name>.<path>, or a $join (SourceText)
}

// Sources is each attribute that r's value is from, as From has it without a $join.
func (r Reference) Sources() []string { return ComputedFrom(sourceMarker(r.From)) }

func (r Reference) input() ResolutionInput {
	return ResolutionInput{Kind: inputKindReference, Resource: r.Resource.String(), From: r.Path, Status: r.From}
}

// inputKindDependsOn is a resolution input for a depends_on on a resource that
// is not in the change, and that was there already: Resource needs From
// (UBI-362). One on a resource in the change is in the entry's own depends_on.
const inputKindDependsOn = "recorded_depends_on"

// Dependency is one resource that needs another one, for a reason that no
// attribute shows.
type Dependency struct{ Resource, On Address }

func (d Dependency) input() ResolutionInput {
	return ResolutionInput{Kind: inputKindDependsOn, Resource: d.Resource.String(), From: d.On.String()}
}

// AddReferences records in p, a plan on l's head, each of refs that p sets, and
// that has the value there that the other resource has. One that p does not
// set, such as an attribute that only the provider can set, is left out.
func (l *Ledger) AddReferences(p *Proposal, refs []Reference) error {
	inputs := make([]ResolutionInput, len(refs))
	for i, r := range refs {
		inputs[i] = r.input()
	}
	return l.addInputs(p, inputs)
}

// AddDependencies records in p, a plan on l's head, each of deps of a resource
// that p creates or modifies, on another one that is there already. One that
// p's own order has is left out.
func (l *Ledger) AddDependencies(p *Proposal, deps []Dependency) error {
	inside := map[Dependency]bool{}
	for _, u := range p.usesInside() {
		inside[Dependency{u.resource, u.source}] = true
	}
	var inputs []ResolutionInput
	for _, d := range deps {
		if !inside[d] {
			inputs = append(inputs, d.input())
		}
	}
	return l.addInputs(p, inputs)
}

func (l *Ledger) addInputs(p *Proposal, inputs []ResolutionInput) error {
	if len(inputs) == 0 {
		return nil
	}
	planned, err := l.plannedOn(p)
	if err != nil {
		return err
	}
	for _, in := range inputs {
		wrong, _, err := planned.disagreement(in)
		if err != nil {
			return fmt.Errorf("references: %w", err)
		}
		if wrong != "" {
			continue
		}
		if i := slices.IndexFunc(p.Resolution.Inputs, in.sameUse); i < 0 {
			p.Resolution.Inputs = append(p.Resolution.Inputs, in)
		} else if len(in.uses()) > len(p.Resolution.Inputs[i].uses()) {
			p.Resolution.Inputs[i] = in // it knows of more that the same text has in it
		}
	}
	return nil
}

func (in ResolutionInput) sameUse(other ResolutionInput) bool {
	return other.Kind == in.Kind && other.Resource == in.Resource && other.From == in.From
}

// recordedDependencies is what p says that addr needs, of what was there
// already.
func (p *Proposal) recordedDependencies(addr Address) []string {
	if p.Kind != KindChange {
		return nil
	}
	var out []string
	for _, in := range p.Resolution.Inputs {
		if in.Kind == inputKindDependsOn && in.Resource == addr.String() {
			out = append(out, in.From)
		}
	}
	return out
}

// recordedReferences is where p says it took what it sets on addr from, by
// path.
func (p *Proposal) recordedReferences(addr Address) map[string]string {
	if p.Kind != KindChange {
		return nil
	}
	var out map[string]string
	for _, in := range p.Resolution.Inputs {
		if in.Kind == inputKindReference && in.Resource == addr.String() {
			if out == nil {
				out = map[string]string{}
			}
			out[in.From] = in.Status
		}
	}
	return out
}

// checkReferences refuses a p that says it took a value from an attribute that
// did not have it when p was planned, or that it depends on a resource that was
// not there. It also refuses one that took a value from a resource which has
// been destroyed since, or has another value there, and names what did that
// (UBI-362). What p has applied already is passed over.
func (l *Ledger) checkReferences(p *Proposal) error {
	p = p.InFiles() // a value that came from another resource is no secret
	inside := p.usesInside()
	if len(inside) == 0 && !slices.ContainsFunc(p.Resolution.Inputs, func(in ResolutionInput) bool {
		return in.Kind == inputKindReference || in.Kind == inputKindDependsOn
	}) {
		return nil
	}
	planned, err := l.plannedOn(p)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	if planned.now, err = l.Chain(); err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	var wrong []string
	done := map[string]bool{}
	say := func(resource, says string) error {
		if says == "" {
			return nil
		}
		is, asked := done[resource]
		if !asked {
			if is, err = l.hasApplied(p, resource); err != nil {
				return fmt.Errorf("verify plan: %w", err)
			}
			done[resource] = is
		}
		if !is {
			wrong = append(wrong, resource+": "+says)
		}
		return nil
	}
	for i, in := range p.Resolution.Inputs {
		if in.Kind != inputKindReference && in.Kind != inputKindDependsOn {
			continue
		}
		says, set, err := planned.disagreement(in)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if says == "" && slices.ContainsFunc(p.Resolution.Inputs[:i], in.sameUse) {
			says = "it names " + in.From + " twice"
		}
		_, isJoin := JoinParts(sourceMarker(in.Status))
		for _, use := range in.uses() {
			if says != "" && set == nil && use.attr != "" {
				continue
			}
			want := set
			if isJoin {
				if slices.Contains(ComputedFrom(set), use.from()) {
					continue // one of inside
				}
				// What the source had when p was planned. If the text has something else
				// now, somebody edited it, and says has that.
				source, err := planned.of(use.source)
				if err != nil {
					return fmt.Errorf("verify plan: %w", err)
				}
				want, _ = AttributeAt(source, use.attr)
			}
			since, err := planned.changed(use, want)
			if err != nil {
				return fmt.Errorf("verify plan: %w", err)
			}
			if since != "" {
				says = since
				break
			}
		}
		if err := say(in.Resource, says); err != nil {
			return err
		}
	}
	for _, use := range inside {
		since, err := planned.changed(use, nil)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if err := say(use.resource.String(), since); err != nil {
			return err
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("%w about what its resources refer to. %s. Either it was edited after it was made, or the ledger has moved on. Plan the change again",
		ErrDisagreesWithLedger, strings.Join(wrong, "; "))
}

// uses is what in, a reference or a depends_on, says that its resource needs. It is
// empty if in can't be read.
func (in ResolutionInput) uses() []sourceUse {
	resource, ok := ParseAddress(in.Resource)
	if !ok {
		return nil
	}
	if in.Kind == inputKindDependsOn {
		if on, ok := ParseAddress(in.From); ok {
			return []sourceUse{{resource: resource, source: on}}
		}
		return nil
	}
	marker := sourceMarker(in.Status)
	if text, err := SourceText(marker); err != nil || text != in.Status {
		return nil // a $join that is written in another way is not one of ubx's
	}
	var out []sourceUse
	for _, from := range ComputedFrom(marker) {
		source, attr, isSource := splitSource(from)
		addr, isAddress := ParseAddress(source)
		if !isSource || !isAddress || attr == "" {
			return nil
		}
		out = append(out, sourceUse{resource: resource, source: addr, path: in.From, attr: attr})
	}
	return out
}

func (l *Ledger) hasApplied(p *Proposal, resource string) (bool, error) {
	addr, ok := ParseAddress(resource)
	if !ok {
		return false, nil
	}
	id, err := Hash(p)
	if err != nil {
		return false, err
	}
	switch p.opOn(addr) {
	case OpCreate:
		_, _, _, done, err := l.shippedCreateFold(id, addr)
		return done, err
	case OpModify:
		_, done, err := l.shippedModifyFold(id, addr)
		return done, err
	}
	return false, nil
}

// plannedStates is what each resource has once p is applied, as far as p and
// the ledger that it was planned on say.
type plannedStates struct {
	l      *Ledger
	chain  []*Proposal // that p was planned on
	p      *Proposal
	states map[Address]map[string]any

	now       []*Proposal // the chain as it is now, for changed
	histories map[Address][]event
}

func (l *Ledger) plannedOn(p *Proposal) (*plannedStates, error) {
	chain, err := l.chainUpTo(p.Parent)
	return &plannedStates{l: l, chain: chain, p: p.InFiles(), states: map[Address]map[string]any{}, histories: map[Address][]event{}}, err
}

// disagreement is what is wrong with in, one of p's references or a depends_on,
// or "". set is the value that a reference is about, as p has it.
func (s *plannedStates) disagreement(in ResolutionInput) (says string, set any, err error) {
	uses := in.uses()
	if len(uses) == 0 {
		uses = []sourceUse{{}}
		uses[0].resource, _ = ParseAddress(in.Resource)
	}
	for _, use := range uses {
		if says, err = s.cantUse(in, use); err != nil || says != "" {
			return says, nil, err
		}
	}
	if in.Kind == inputKindDependsOn {
		return "", nil, nil
	}
	has, err := s.of(uses[0].resource)
	if err != nil {
		return "", nil, err
	}
	set, there := valueThrough(has, in.From)
	if there && set != nil {
		want, known, err := s.wanted(in, set)
		if err != nil {
			return "", nil, err
		}
		if known {
			if same, err := s.same(set, want); err != nil || same {
				return "", set, err
			}
		}
	}
	return fmt.Sprintf("it does not have at %s what %s had", in.From, in.sourceName()), set, nil
}

// wanted is what in, a reference, says that the value it is about has to be. set is
// what it is. known is false if nothing of it was known when p was planned, because
// then there is nothing for in to say.
func (s *plannedStates) wanted(in ResolutionInput, set any) (want any, known bool, err error) {
	pending := []string{}
	_, isJoin := JoinParts(sourceMarker(in.Status))
	if isJoin {
		pending = ComputedFrom(set)
	}
	want, ok := FillComputed(sourceMarker(in.Status), func(from string) (any, bool) {
		if slices.Contains(pending, from) {
			return computedMarker(from), true
		}
		source, attr, _ := splitSource(from)
		addr, _ := ParseAddress(source)
		var state map[string]any
		if state, err = s.of(addr); err != nil {
			return nil, false
		}
		v, has := AttributeAt(state, attr)
		if !has || holdsMarker(v) {
			return nil, false
		}
		known = true
		return v, true
	})
	return want, known && ok, err
}

// sourceName is where in says that a value is from, for a person.
func (in ResolutionInput) sourceName() string {
	if line, ok := renderJoin(sourceMarker(in.Status), ""); ok {
		return line
	}
	return in.Status
}

// cantUse is why in can't be about use, or "".
func (s *plannedStates) cantUse(in ResolutionInput, use sourceUse) (says string, err error) {
	ok := use.source != (Address{})
	op := s.p.opOn(use.resource)
	sets := op == OpCreate || op == OpModify
	source := use.source.String()
	switch dependsOn := in.Kind == inputKindDependsOn; {
	case dependsOn && !sets:
		return "it says what it depends on, and the change does nothing to it", nil
	case !sets:
		return "it says where a value came from, and does not set one there", nil
	case dependsOn && (!ok || use.source.Stack != use.resource.Stack || use.source == use.resource):
		return "what it depends on is not another resource of the stack", nil
	case !ok || use.source.Stack != use.resource.Stack || use.source == use.resource:
		return fmt.Sprintf("%s does not name an attribute of another resource of the stack", in.From), nil
	case dependsOn && s.p.destroys(source):
		return fmt.Sprintf("it depends on %s, which the change destroys", source), nil
	case s.p.destroys(source):
		return fmt.Sprintf("%s comes from %s, which the change destroys", in.From, source), nil
	case dependsOn:
		fold, err := s.l.foldStateOverChain(s.chain, use.source)
		if err != nil || fold.Found {
			return "", err
		}
		return fmt.Sprintf("it depends on %s, which was not there when the change was planned", source), nil
	}
	return "", nil
}

// of is what addr has once p is applied, or nil if it is not there.
func (s *plannedStates) of(addr Address) (map[string]any, error) {
	if state, ok := s.states[addr]; ok {
		return state, nil
	}
	var state map[string]any
	fold, err := s.l.foldStateOverChain(s.chain, addr)
	if err != nil {
		return nil, err
	}
	if fold.Found {
		if err := decimal.Unmarshal(fold.State, &state); err != nil {
			return nil, err
		}
	}
	for _, raw := range s.p.Delta.Creates {
		if at, err := createdAddress(raw); err != nil || at != addr {
			continue
		}
		var node map[string]any
		if err := decimal.Unmarshal(raw, &node); err != nil {
			return nil, err
		}
		state, _ = node["config"].(map[string]any)
	}
	for _, m := range s.p.Delta.Modifies {
		if m.Target == addr && state != nil {
			if err := m.foldInto(state); err != nil {
				return nil, err
			}
		}
	}
	s.states[addr] = state
	return state, nil
}

// Dependent is a live resource that needs another one.
type Dependent struct {
	Address Address
	// Paths is the attributes that refer to it. None means that it needs it, and
	// nothing says for which: a depends_on, or a value in a list
	// that the provider gave back as another one.
	Paths []string
	// Kept is those that still do after the modifies that were asked about.
	Kept []string
}

// String names d and the attributes that refer to the other resource.
func (d Dependent) String() string {
	if len(d.Paths) == 0 {
		return d.Address.String() + " (as with a depends_on)"
	}
	return d.Address.String() + " (" + strings.Join(d.Paths, ", ") + ")"
}

// DependentsOf is by address what needs each of targets, as the changes that
// took effect say. modifies is what is about to be done to them.
//
// An attribute that refers to a target does so until something changes or
// removes it. What only a depends_on says is so for as long as both resources
// are there, because no later change can show otherwise. And either is about
// the target that was there then, not about one that was created after it.
func (l *Ledger) DependentsOf(targets []Address, modifies []Modification) (map[string][]Dependent, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("dependents: %w", err)
	}
	return l.dependentsOver(chain, targets, modifies, nil)
}

// dependentsOver is DependentsOf over chain, and only by proposals that counts
// is true of, if there is one.
func (l *Ledger) dependentsOver(chain []*Proposal, targets []Address, modifies []Modification, counts func(*Proposal) bool) (map[string][]Dependent, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	index := make(map[string]int, len(chain))
	for i, p := range chain {
		index[p.ID] = i
	}
	since := map[string]int{} // when each target was put there
	for _, t := range targets {
		fold, err := l.foldStateOverChain(chain, t)
		if err != nil {
			return nil, fmt.Errorf("dependents: %w", err)
		}
		if fold.Found {
			since[t.String()] = index[fold.CreatedBy.ID]
		}
	}
	out := map[string][]Dependent{}
	for addr := range everReferred(chain, since) {
		fold, err := l.foldStateOverChain(chain, addr)
		if err != nil {
			return nil, fmt.Errorf("dependents: %w", err)
		}
		if !fold.Found {
			continue
		}
		about := func(target string, by *Proposal) bool {
			at, is := since[target]
			return is && target != addr.String() && index[by.ID] >= at && (counts == nil || counts(by))
		}
		refersTo := func(refs map[string]trackedRef) map[string][]string {
			paths := map[string][]string{}
			for _, path := range slices.Sorted(maps.Keys(refs)) {
				for _, source := range sourcesIn(refs[path].marker) {
					if about(source, refs[path].by) && !slices.Contains(paths[source], path) {
						paths[source] = append(paths[source], path)
					}
				}
			}
			return paths
		}
		now := refersTo(fold.refs.computed)
		kept := now
		for i := range modifies {
			if modifies[i].Target != addr {
				continue
			}
			var state map[string]any
			if err := decimal.Unmarshal(fold.State, &state); err != nil {
				return nil, fmt.Errorf("dependents: %w", err)
			}
			had := map[string]any{}
			for path := range fold.refs.computed {
				had[path], _ = valueAt(state, path)
			}
			state = cloneValue(state).(map[string]any)
			if err := modifies[i].foldInto(state); err != nil {
				return nil, fmt.Errorf("dependents: %w", err)
			}
			kept = refersTo(stillReferred(fold.refs.computed, &modifies[i], had, state))
		}
		for target := range since {
			by := fold.refs.needs[target]
			if len(now[target]) > 0 || by != nil && about(target, by) {
				out[target] = append(out[target], Dependent{Address: addr, Paths: now[target], Kept: kept[target]})
			}
		}
	}
	for _, all := range out {
		slices.SortFunc(all, func(a, b Dependent) int { return strings.Compare(a.Address.String(), b.Address.String()) })
	}
	return out, nil
}

// everReferred is each resource that a proposal in chain ever had refer to one
// of targets, or wait for it. No other one has to be folded.
func everReferred(chain []*Proposal, targets map[string]int) map[Address]bool {
	out := map[Address]bool{}
	for _, p := range chain {
		refers := func(addr Address, after []string, set any) {
			eachComputed(set, "", func(_ string, marker any) { after = append(after, sourcesIn(marker)...) })
			for _, other := range after {
				if _, is := targets[other]; is {
					out[addr] = true
				}
			}
		}
		delta := &p.InFiles().Delta
		for _, raw := range delta.Creates {
			if addr, config, after, ok := createdWith(raw); ok {
				refers(addr, after, config)
			}
		}
		for i := range delta.Modifies {
			m := &delta.Modifies[i]
			refers(m.Target, m.DependsOn, nil)
			for _, raw := range m.After {
				var v any
				if decimal.Unmarshal(raw, &v) == nil {
					refers(m.Target, nil, v)
				}
			}
		}
		for _, in := range p.Resolution.Inputs {
			if in.Kind != inputKindReference && in.Kind != inputKindDependsOn {
				continue
			}
			for _, use := range in.uses() {
				refers(use.resource, []string{use.source.String()}, nil)
			}
		}
	}
	return out
}

// orphanedSince is what p, whose hash is id, destroys and something else has
// come to need since p was planned, by the proposals in now.
func (l *Ledger) orphanedSince(now []*Proposal, id string, p *Proposal) (map[string][]Dependent, error) {
	since := map[string]bool{}
	later := p.Parent == ""
	for _, q := range now {
		if later && q.ID != id {
			since[q.ID] = true
		}
		later = later || q.ID == p.Parent
	}
	if len(since) == 0 {
		return nil, nil
	}
	var targets []Address
	for _, d := range p.Delta.Destroys {
		targets = append(targets, d.Address)
	}
	all, err := l.dependentsOver(now, targets, nil, func(q *Proposal) bool { return since[q.ID] })
	for target, deps := range all {
		all[target] = slices.DeleteFunc(deps, func(d Dependent) bool { return p.opOn(d.Address) != "" })
	}
	return all, err
}

func computedMarker(from string) any {
	return map[string]any{ComputedMarkerKey: map[string]any{"from": from}}
}

// valueThrough is valueAt for a path that can go on into a string of JSON.
func valueThrough(v any, path string) (any, bool) {
	keys, err := attrpath.Split(path)
	if err != nil {
		return nil, false
	}
	for i := range keys {
		if s, is := v.(string); is {
			if decimal.Unmarshal([]byte(s), &v) != nil {
				return nil, false
			}
		}
		var ok bool
		if v, ok = valueAtKeys(v, keys[i:i+1]); !ok {
			return nil, false
		}
	}
	return v, true
}

// leafOn is path up to the string of JSON in v that it goes on into, or all of
// it.
func leafOn(v any, path string) string {
	keys, err := attrpath.Split(path)
	if err != nil {
		return path
	}
	for i := range keys {
		if in, ok := valueAtKeys(v, keys[:i+1]); ok {
			if _, is := in.(string); is {
				return attrpath.Of(keys[:i+1]...)
			}
		}
	}
	return path
}

// setThrough is v with to at path, which can go on into a string of JSON. An
// empty path is v itself. It can change v.
func setThrough(v any, path string, to any) (any, bool) {
	if path == "" {
		return to, true
	}
	keys, err := attrpath.Split(path)
	if err != nil {
		return nil, false
	}
	return setKeysThrough(v, keys, to)
}

func setKeysThrough(v any, keys []string, to any) (any, bool) {
	if len(keys) == 0 {
		return to, true
	}
	if s, is := v.(string); is {
		doc, err := DecodeEmbedded(s)
		if err != nil {
			return nil, false
		}
		if _, again := doc.(string); again {
			return nil, false
		}
		doc, ok := setKeysThrough(doc, keys, to)
		raw, err := json.Marshal(doc)
		return string(raw), ok && err == nil
	}
	in, ok := valueAtKeys(v, keys[:1])
	if !ok {
		return nil, false
	}
	if in, ok = setKeysThrough(in, keys[1:], to); !ok {
		return nil, false
	}
	switch t := v.(type) {
	case map[string]any:
		t[keys[0]] = in
	case []any:
		i, _ := indexIn(t, keys[0])
		t[i] = in
	}
	return v, true
}

// EachReference calls visit for every $computed marker in v, with its path
// below at, which goes on into a string of JSON. One in a $join has the path of that.
func EachReference(v any, at string, visit func(path, from string)) {
	EachSource(v, at, func(path string, marker any) {
		for _, from := range ComputedFrom(marker) {
			visit(path, from)
		}
	})
}

// EachSource is EachReference with the whole marker: a $computed, or the $join that
// it is in.
func EachSource(v any, at string, visit func(path string, marker any)) {
	eachComputed(v, at, func(path string, marker any) {
		if s, is := marker.(string); is {
			if doc, err := DecodeEmbedded(s); err == nil {
				EachSource(doc, path, visit)
			}
			return
		}
		visit(path, marker)
	})
}
