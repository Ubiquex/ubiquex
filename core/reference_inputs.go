package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// inputKindReference is a resolution input that says where a change took a
// value from that it has in clear: Resource is what it sets, From the path of
// the attribute, and Status the attribute of the other resource, as
// <stack>.<type>.<name>.<path> (UBI-361). The path goes on into a string that
// holds JSON. A value that is not known until the change is applied has a
// $computed marker in its place instead.
const inputKindReference = "recorded_reference"

// Reference is one attribute that takes its value from another resource's.
type Reference struct {
	Resource Address
	Path     string
	From     string // <stack>.<type>.<name>.<path>
}

func (r Reference) input() ResolutionInput {
	return ResolutionInput{Kind: inputKindReference, Resource: r.Resource.String(), From: r.Path, Status: r.From}
}

// AddReferences records in p, a plan on l's head, each of refs that p sets, and
// that has the value there that the other resource has. One that p does not
// set, such as an attribute that only the provider can set, is left out.
func (l *Ledger) AddReferences(p *Proposal, refs []Reference) error {
	if len(refs) == 0 {
		return nil
	}
	chain, err := l.chainUpTo(p.Parent)
	if err != nil {
		return err
	}
	planned := plannedStates{l: l, chain: chain, p: p.InFiles(), states: map[Address]map[string]any{}}
	for _, r := range refs {
		in := r.input()
		wrong, err := planned.disagreement(in)
		if err != nil {
			return fmt.Errorf("references: %w", err)
		}
		if wrong == "" && !slices.ContainsFunc(p.Resolution.Inputs, func(has ResolutionInput) bool {
			return has.Kind == in.Kind && has.Resource == in.Resource && has.From == in.From
		}) {
			p.Resolution.Inputs = append(p.Resolution.Inputs, in)
		}
	}
	return nil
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
// did not have it when p was planned. What p has applied already is passed
// over.
func (l *Ledger) checkReferences(p *Proposal) error {
	var chain []*Proposal
	var planned plannedStates
	var wrong []string
	seen := map[string]bool{}
	p = p.InFiles() // a value that came from another resource is no secret
	for _, in := range p.Resolution.Inputs {
		if in.Kind != inputKindReference {
			continue
		}
		if planned.states == nil {
			var err error
			if chain, err = l.chainUpTo(p.Parent); err != nil {
				return fmt.Errorf("verify plan: %w", err)
			}
			planned = plannedStates{l: l, chain: chain, p: p, states: map[Address]map[string]any{}}
		}
		says, err := planned.disagreement(in)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		at := in.Resource + "\n" + in.From
		if seen[at] && says == "" {
			says = "it names two sources for " + in.From
		}
		seen[at] = true
		if says == "" {
			continue
		}
		done, err := l.hasApplied(p, in.Resource)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if !done {
			wrong = append(wrong, in.Resource+": "+says)
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("%w about where a value came from. %s. Either it was edited after it was made, or the ledger has moved on. Plan the change again",
		ErrDisagreesWithLedger, strings.Join(wrong, "; "))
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
	chain  []*Proposal
	p      *Proposal
	states map[Address]map[string]any
}

// disagreement is what is wrong with in, one of p's references, or "".
func (s plannedStates) disagreement(in ResolutionInput) (string, error) {
	addr, ok := ParseAddress(in.Resource)
	if op := s.p.opOn(addr); !ok || op != OpCreate && op != OpModify {
		return "it says where a value came from, and does not set one there", nil
	}
	source, path, ok := splitSource(in.Status)
	from, isAddress := ParseAddress(source)
	if !ok || !isAddress || from.Stack != addr.Stack || from == addr {
		return fmt.Sprintf("%s does not name an attribute of another resource of the stack", in.From), nil
	}
	if s.p.destroys(source) {
		return fmt.Sprintf("%s comes from %s, which the change destroys", in.From, source), nil
	}
	has, err := s.of(addr)
	if err != nil {
		return "", err
	}
	other, err := s.of(from)
	if err != nil {
		return "", err
	}
	set, there := valueThrough(has, in.From)
	want, known := AttributeAt(other, path)
	if m, is := set.(map[string]any); is && isRedactedMarker(m) && known {
		// It is in a sensitive attribute, which the change leaves as it is.
		salt, err := s.l.Salt()
		if err != nil {
			return "", err
		}
		if fingerprint, err := fingerprintOf(salt, want); err != nil {
			return "", err
		} else if reflect.DeepEqual(set, fingerprint) {
			set = want
		}
	}
	if !there || !known || set == nil || holdsMarker(set) || holdsMarker(want) || !reflect.DeepEqual(set, want) {
		return fmt.Sprintf("it does not have at %s what %s had", in.From, in.Status), nil
	}
	return "", nil
}

// of is what addr has once p is applied, or nil if it is not there.
func (s plannedStates) of(addr Address) (map[string]any, error) {
	if state, ok := s.states[addr]; ok {
		return state, nil
	}
	var state map[string]any
	fold, err := s.l.foldStateOverChain(s.chain, addr)
	if err != nil {
		return nil, err
	}
	if fold.Found {
		if err := json.Unmarshal(fold.State, &state); err != nil {
			return nil, err
		}
	}
	for _, raw := range s.p.Delta.Creates {
		if at, err := createdAddress(raw); err != nil || at != addr {
			continue
		}
		var node struct{ Config map[string]any }
		if err := json.Unmarshal(raw, &node); err != nil {
			return nil, err
		}
		state = node.Config
	}
	for _, m := range s.p.Delta.Modifies {
		if m.Target == addr && state != nil {
			if err := (settledModify{Modification: m}).foldInto(state, s.p); err != nil {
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
	// Paths is the attributes that refer to it. None means that it had to wait
	// for it, and nothing says for which: a depends_on, or a value in a list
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
			if err := json.Unmarshal(fold.State, &state); err != nil {
				return nil, fmt.Errorf("dependents: %w", err)
			}
			had := map[string]any{}
			for path := range fold.refs.computed {
				had[path], _ = valueAt(state, path)
			}
			state = cloneValue(state).(map[string]any)
			if err := (settledModify{Modification: modifies[i]}).foldInto(state, nil); err != nil {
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
			var node struct {
				Config any      `json:"config"`
				After  []string `json:"depends_on"`
			}
			if addr, err := createdAddress(raw); err == nil && json.Unmarshal(raw, &node) == nil {
				refers(addr, node.After, node.Config)
			}
		}
		for i := range delta.Modifies {
			m := &delta.Modifies[i]
			refers(m.Target, m.DependsOn, nil)
			for _, raw := range m.After {
				var v any
				if json.Unmarshal(raw, &v) == nil {
					refers(m.Target, nil, v)
				}
			}
		}
		for _, in := range p.Resolution.Inputs {
			if in.Kind != inputKindReference {
				continue
			}
			addr, ok := ParseAddress(in.Resource)
			if source, _, is := splitSource(in.Status); ok && is {
				refers(addr, []string{source}, nil)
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
			if json.Unmarshal([]byte(s), &v) != nil {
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
		var doc any
		if json.Unmarshal([]byte(s), &doc) != nil {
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
// below at, which goes on into a string of JSON.
func EachReference(v any, at string, visit func(path, from string)) {
	eachComputed(v, at, func(path string, marker any) {
		if s, is := marker.(string); is {
			var doc any
			if json.Unmarshal([]byte(s), &doc) == nil {
				EachReference(doc, path, visit)
			}
			return
		}
		for _, from := range ComputedFrom(marker) {
			visit(path, from)
		}
	})
}
