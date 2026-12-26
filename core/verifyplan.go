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
// Nor may it create at an address that another proposal has made live since
// it was planned, by an applied create or an adoption. Two plans can both
// create an address if both are approved before either is applied. Applying
// the second would make a second resource, and the ledger would hold only
// one of them (UBI-348). This is the one check that reads the ledger as it
// is now, and what p itself has created does not count (madeLiveSince).
//
// An adoption, or a drift_adopt, may not record a lookup that another live
// resource of the same type in the stack has: the two addresses would be one
// resource, and destroying either would destroy it (ErrAlreadyManaged).
//
// CheckOwnStack and CheckEntries are part of it, because a proposal may have
// been accepted before Validate made those two checks.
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
// The rest reads the ledger up to p's parent, which is what p was planned on,
// so this works for a draft and for an accepted proposal alike. A target p
// has already applied is passed over: nothing more will be done to it.
func (l *Ledger) VerifyPlan(p *Proposal, declared func(source string) bool) error {
	if err := p.CheckOwnStack(); err != nil {
		return err
	}
	if err := p.CheckEntries(); err != nil {
		return err
	}
	if err := l.checkAgainstLedger(p, declared); err != nil {
		return err
	}
	return l.checkAdoptedLookups(p)
}

func (l *Ledger) checkAgainstLedger(p *Proposal, declared func(source string) bool) error {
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

	now := chain
	if len(creates) > 0 {
		if now, err = l.Chain(); err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
	}

	var wrong []string
	check := func(t planTarget, applied func() (bool, error)) error {
		says, err := l.disagreements(chain, p, t, declared)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if len(says) == 0 {
			return nil
		}
		done, err := applied()
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if !done {
			wrong = append(wrong, t.addr.String()+": "+strings.Join(says, ", "))
		}
		return nil
	}
	for _, raw := range creates {
		addr, err := createdAddress(raw)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if _, _, _, done, err := l.shippedCreateFold(id, addr); err != nil {
			return fmt.Errorf("verify plan: %w", err)
		} else if done {
			continue
		}
		says, err := l.createDisagreements(chain, now, id, p.Parent, addr, raw)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if len(says) > 0 {
			wrong = append(wrong, addr.String()+": "+strings.Join(says, ", "))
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

// createDisagreements is what is wrong with one create of a change, whose
// hash is id, given the ledger as the change was planned on it, on parent,
// and as it is now. A "state" key is looked for as the executor decodes a
// create, so it counts however it is capitalized and whatever it holds.
func (l *Ledger) createDisagreements(planned, now []*Proposal, id, parent string, addr Address, raw json.RawMessage) ([]string, error) {
	var create struct {
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(raw, &create); err != nil {
		return nil, fmt.Errorf("decode create: %w", err)
	}
	var says []string
	fold, err := l.foldStateOverChain(planned, addr)
	if err != nil {
		return nil, err
	}
	if fold.Found {
		says = append(says, fmt.Sprintf("it creates the resource, and the ledger already holds a live one there, from proposal %s", fold.CreatedBy.ID))
	} else if by, live, err := l.madeLiveSince(now, id, parent, addr); err != nil {
		return nil, err
	} else if live {
		says = append(says, fmt.Sprintf("it creates the resource, and proposal %s has made one live there since, so this would be a second one", by.ID))
	} else if by != nil {
		says = append(says, fmt.Sprintf("it creates the resource, and proposal %s has made one live there since, which was destroyed again, so the ledger would not hold what this older change creates", by.ID))
	}
	if len(create.State) > 0 {
		says = append(says, "it creates the resource and states what it is, which only an adoption does")
	}
	return says, nil
}

// madeLiveSince is the proposal that made addr live since the change with
// hash id was planned on parent, or nil if none did. live is whether addr
// still is.
//
// It matters if it is not, too. The ledger is read in the order proposals
// were accepted, not applied, so a create that runs after a later proposal's
// destroy still counts as before it, and what it made would not be there.
func (l *Ledger) madeLiveSince(chain []*Proposal, id, parent string, addr Address) (by *Proposal, live bool, err error) {
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil {
		return nil, false, err
	}
	if fold.Found {
		return fold.CreatedBy, true, nil
	}
	later, since := parent == "", false
	for _, q := range chain {
		if q.ID != id {
			made, err := l.foldStateOverChain([]*Proposal{q}, addr)
			if err != nil {
				return nil, false, err
			}
			if made.Found {
				by, since = q, since || later
			}
			for i := range q.Delta.Destroys {
				if q.Delta.Destroys[i].Address != addr {
					continue
				}
				_, destroyed, err := l.shippedDestroyFold(q.ID, addr)
				if err != nil {
					return nil, false, err
				}
				since = since || later && destroyed
			}
		}
		later = later || q.ID == parent
	}
	if !since {
		return nil, false, nil
	}
	return by, false, nil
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
