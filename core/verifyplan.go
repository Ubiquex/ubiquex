package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// ErrDisagreesWithLedger means a proposal says something about a resource
// it changes or destroys that the ledger does not, or creates one the ledger
// already holds.
var ErrDisagreesWithLedger = errors.New("this proposal disagrees with the ledger")

// VerifyPlan refuses a proposal that says something about a resource it
// modifies, destroys or creates, as it is now, that the ledger does not
// (ErrDisagreesWithLedger). A plan states what should change, which a
// person approves, and what is there now, which the ledger knows. The
// executor finds the resource by the second kind, so a plan file edited by
// hand could show one resource and act on another (UBI-345).
//
// Compared for every resource it modifies or destroys, which the ledger must
// hold as live:
//
//   - The lookup, with the one the ledger recorded. This also refuses a
//     plan from before UBI-339 that copied a data source's lookup.
//   - The observed_hash, with that of the recorded state.
//   - The state a destroy carries, or the before values of a modify, with
//     the recorded state.
//   - The provider source, with that of the last applied change. A
//     resource only ever adopted has none recorded. The version is not
//     compared: it comes from the stack's config, and changes with it.
//
// A change may not create at an address the ledger holds as live, nor carry
// the state of what it creates: the fold takes a create that has one as the
// resource's current state from the moment it is accepted, which is what an
// adoption is for. No verb makes either (UBI-346).
//
// Every resolution input about the target is compared, so two that
// disagree with each other are refused.
//
// A drift_revert restores what the ledger recorded, so there it is the
// after values that are compared. Its before values and observed_hash are
// what a scan has just read. So are a drift_adopt's after values, hash and
// lookup. Those are only compared with the proposal's other inputs.
//
// declared reports whether the stack's config still declares a provider
// source. If it does not declare the recorded one, another may take the
// resource over. nil counts every source as declared.
//
// The ledger is read up to p's parent, which is what p was planned on, so
// this works for a draft and for an accepted proposal alike. A target p
// has already applied is passed over: nothing more will be done to it.
func (l *Ledger) VerifyPlan(p *Proposal, declared func(source string) bool) error {
	var creates []json.RawMessage
	if p.Kind == KindChange {
		creates = p.Delta.Creates
	}
	if len(creates)+len(p.Delta.Modifies)+len(p.Delta.Destroys) == 0 {
		return nil
	}
	chain, err := l.chainUpTo(p.Parent)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	// Not p.ID, which a plan file can set to anything.
	id, err := Hash(p)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}

	var wrong []string
	report := func(addr Address, says []string, applied func() (bool, error)) error {
		if len(says) == 0 {
			return nil
		}
		done, err := applied()
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if !done {
			wrong = append(wrong, addr.String()+": "+strings.Join(says, ", "))
		}
		return nil
	}
	check := func(t planTarget, applied func() (bool, error)) error {
		says, err := l.disagreements(chain, p, t, declared)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		return report(t.addr, says, applied)
	}
	for _, raw := range creates {
		addr, says, err := l.createDisagreements(chain, raw)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if err := report(addr, says, func() (bool, error) {
			_, _, _, done, err := l.shippedCreateFold(id, addr)
			return done, err
		}); err != nil {
			return err
		}
	}
	for i := range p.Delta.Modifies {
		m := &p.Delta.Modifies[i]
		if err := check(planTarget{addr: m.Target, provider: m.Provider, modify: m}, func() (bool, error) {
			_, done, err := l.shippedModifyFold(id, m.Target)
			return done, err
		}); err != nil {
			return err
		}
	}
	for i := range p.Delta.Destroys {
		d := &p.Delta.Destroys[i]
		if err := check(planTarget{addr: d.Address, provider: d.Provider, destroy: d}, func() (bool, error) {
			_, done, err := l.shippedDestroyFold(id, d.Address)
			return done, err
		}); err != nil {
			return err
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	again := "Plan the change again"
	if p.Kind == KindDriftRevert || p.Kind == KindDriftAdopt {
		again = "Run ubx scan on the resource again, without --lookup"
	}
	return fmt.Errorf("%w about %s. Either it was edited after it was made, or the ledger has moved on. %s",
		ErrDisagreesWithLedger, strings.Join(wrong, "; "), again)
}

// chainUpTo is the chain ending at parent. If parent is not in the chain,
// it is all of it.
func (l *Ledger) chainUpTo(parent string) ([]*Proposal, error) {
	if parent == "" {
		return nil, nil
	}
	chain, err := l.Chain()
	if err != nil {
		return nil, err
	}
	for i := range chain {
		if chain[i].ID == parent {
			return chain[:i+1], nil
		}
	}
	return chain, nil
}

// createDisagreements is what is wrong with one create of a change. It is
// decoded as the executor decodes it, so the address checked is the one that
// would be created, and a "state" key counts however it is capitalized and
// whatever it holds.
func (l *Ledger) createDisagreements(chain []*Proposal, raw json.RawMessage) (Address, []string, error) {
	var create struct {
		Stack string          `json:"stack"`
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(raw, &create); err != nil {
		return Address{}, nil, fmt.Errorf("decode create: %w", err)
	}
	addr := Address{Stack: create.Stack, Type: create.Type, Name: create.Name}
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil {
		return addr, nil, err
	}
	var says []string
	if fold.Found {
		says = append(says, "it creates the resource, and the ledger already holds a live one there")
	}
	if len(create.State) > 0 {
		says = append(says, "it creates the resource and states what it is, which only an adoption does")
	}
	return addr, says, nil
}

// planTarget is one resource a proposal modifies or destroys.
type planTarget struct {
	addr     Address
	provider *ProviderRef
	modify   *Modification // or
	destroy  *DestroyEntry
}

// disagreements names what p says about t that the ledger, as of chain,
// does not. It names attributes and never their values, which can be
// sensitive.
func (l *Ledger) disagreements(chain []*Proposal, p *Proposal, t planTarget, declared func(string) bool) ([]string, error) {
	fold, err := l.foldStateOverChain(chain, t.addr)
	if err != nil {
		return nil, err
	}
	if !fold.Found {
		return []string{"the ledger holds no live resource there"}, nil
	}
	trail, err := l.lookupTrailOver(chain, t.addr)
	if err != nil {
		return nil, err
	}
	stateHash, err := ObservedHash(fold.State)
	if err != nil {
		return nil, err
	}

	var inputs []ResolutionInput
	target, destroyTarget := t.addr.String(), false
	for _, in := range p.Resolution.Inputs {
		if in.Resource != target {
			continue
		}
		trail.read(in)
		if in.AboutResource() {
			inputs = append(inputs, in)
			destroyTarget = destroyTarget || in.Kind == "destroy_target"
		}
	}
	if len(inputs) == 0 || t.destroy != nil && !destroyTarget {
		return []string{"it does not say how to find the resource"}, nil
	}

	// What a scan has just read is compared with p's other inputs only.
	lookup, hash := trail.lookup, stateHash
	if p.Kind == KindDriftRevert || p.Kind == KindDriftAdopt {
		hash = inputs[0].ObservedHash
	}
	if p.Kind == KindDriftAdopt {
		lookup = inputs[0].Lookup
	}
	var says []string
	say := func(what string) {
		for _, s := range says {
			if s == what {
				return
			}
		}
		says = append(says, what)
	}
	for _, in := range inputs {
		if len(lookup) == 0 && p.Kind != KindDriftAdopt {
			say("the ledger has no lookup for the resource")
		} else if trail.misdirected(in.Lookup) && p.Kind != KindDriftAdopt {
			say("its lookup is a data source's lookup, for a data source with the same address")
		} else if len(lookup)+len(in.Lookup) > 0 && !SameLookup(in.Lookup, lookup) {
			say("its lookup differs")
		}
		if in.ObservedHash != hash {
			say("its observed_hash differs")
		}
	}

	var paths []string
	switch {
	case t.destroy != nil:
		paths = differingState(fold.State, t.destroy.State)
	case p.Kind == KindDriftRevert:
		paths, err = differingAttributes(fold.State, t.modify.After, t.modify.Before)
	default:
		paths, err = differingAttributes(fold.State, t.modify.Before, t.modify.After)
	}
	if err != nil {
		return nil, err
	}
	if len(paths) > 0 {
		side := "before values differ"
		if t.destroy != nil {
			side = "state differs"
		} else if p.Kind == KindDriftRevert {
			side = "after values differ"
		}
		say(fmt.Sprintf("its %s at %s", side, nameSome(paths)))
	}

	if fold.ProviderSource != "" && (declared == nil || declared(fold.ProviderSource)) {
		switch {
		case t.provider == nil:
			if p.Kind == KindChange {
				say("it names no provider")
			}
		// A plan made with --provider <path> has an empty source. Nothing
		// but the one provider of a single-provider stack can run it.
		case t.provider.Source != "" && t.provider.Source != fold.ProviderSource:
			say("its provider source differs")
		}
	}
	return says, nil
}

// differingState names the attributes at which two full states differ.
func differingState(recorded, planned json.RawMessage) []string {
	if sameJSON(recorded, planned) {
		return nil
	}
	before, after, err := DiffAttributes(recorded, planned)
	if err != nil || len(before)+len(after) == 0 {
		return []string{"some attribute"}
	}
	return sortedPaths(before, after)
}

// differingAttributes names the attributes of a modify that do not agree
// with the recorded state. says holds the values the modify claims are
// recorded. other is its other side: an attribute only other has is one
// the modify claims is not recorded.
func differingAttributes(recorded json.RawMessage, says, other map[string]json.RawMessage) ([]string, error) {
	state, err := decodeAsWritten(recorded)
	if err != nil {
		return nil, err
	}
	held := map[string][]any{}
	if attrs, ok := state.(map[string]any); ok {
		pathsOf("", attrs, held)
	}

	differ := map[string]json.RawMessage{}
	for path, raw := range says {
		v, err := decodeAsWritten(raw)
		agrees := false
		for _, h := range held[path] {
			agrees = agrees || err == nil && reflect.DeepEqual(h, v)
		}
		if !agrees {
			differ[path] = nil
		}
	}
	for path := range other {
		if _, ok := says[path]; !ok && len(held[path]) > 0 {
			differ[path] = nil
		}
	}
	return sortedPaths(differ), nil
}

// pathsOf adds every value in m, at every depth, to held under the path
// DiffAttributes gives it. A key may hold a dot itself, so one path can
// name two values.
func pathsOf(prefix string, m map[string]any, held map[string][]any) {
	for k, v := range m {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		held[path] = append(held[path], v)
		if sub, ok := v.(map[string]any); ok {
			pathsOf(path, sub, held)
		}
	}
}

func sortedPaths(sides ...map[string]json.RawMessage) []string {
	seen := map[string]bool{}
	var paths []string
	for _, side := range sides {
		for path := range side {
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

// nameSome keeps a message readable when most of a resource differs.
func nameSome(paths []string) string {
	const most = 10
	if len(paths) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(paths[:most], ", "), len(paths)-most)
	}
	return strings.Join(paths, ", ")
}
