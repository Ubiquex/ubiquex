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
//   - The declared secrets a modify says its attributes were set from, or
//     may be sent again from, with the recorded ones.
//   - The provider source, with that of the last applied change. A
//     resource only ever adopted has none recorded. The version is not
//     compared with the ledger's: it can change from one plan to the next.
//     What the stack has now is below.
//
// A change may not create at an address the ledger holds as live, nor carry
// the state of what it creates: the fold takes a create that has one as the
// resource's current state from the moment it is accepted, which is what an
// adoption is for. No verb makes either (UBI-346).
//
// Nothing may touch an address that another proposal has changed since p was
// planned: by an apply, an adoption or a drift record. The ledger is read in
// the order proposals were accepted, so applying p after a newer change of
// the same resource would leave the provider with p's values and the ledger
// with the newer ones. And a resource that was destroyed and made again can
// look exactly like the one p was planned on (UBI-353). For a create it is
// enough that another proposal has made the address live, because applying
// this one would make a second resource (UBI-348). These checks read the
// ledger as it is now, and what p itself has done does not count
// (changedSince, madeLiveSince).
//
// A create also has to name every earlier create of its address that may
// have gone through (UnknownCreates). Whoever approved one that does not was
// not told that there may be a resource there already.
//
// A value that p says it took from another resource has to be the one that
// resource had when p was planned, or gets from p itself, and what it depends
// on has to have been there. Neither may have been destroyed since, and the
// value has to be the same still (checkReferences, UBI-362). This reads the
// ledger as it is now too. And p may not destroy what another resource has come
// to need since (UBI-361).
//
// An adoption, or a drift_adopt, may not record a lookup that another live
// resource of the same type in the stack has: the two addresses would be one
// resource, and destroying either would destroy it (ErrAlreadyManaged).
//
// A reconcile has to do what it says it does (checkReconcile). A restore has to name a proposal that its stack had then, and a draft of one
// what has become of it (checkRestore).
//
// A ledger that has settings is one stack's. New settings have to say what the
// ledger does about the ones before, and may not leave out a provider that a live
// resource needs (checkSettings, UBI-382).
//
// CheckOwnStack and CheckEntries are part of it, because a proposal may have
// been accepted before Validate made those two checks.
//
// Every resolution input about the target is compared, so two that
// disagree with each other are refused.
//
// A drift_revert restores what the ledger recorded, so there it is the
// after values that are compared, with a reference to a declared secret
// standing for what the ledger recorded with it. Its before values and observed_hash are
// what a scan has just read. So are a drift_adopt's after values, hash and
// lookup. Those are only compared with the proposal's other inputs.
//
// stack is what the stack declares now. If it does not declare the recorded
// provider, another may take the resource over. If it has another version of a
// provider than p was made with, p is refused (StackProviders.Check). Only an
// apply sends anything, so a proposal that needs none is not.
//
// The rest reads the ledger up to p's parent, which is what p was planned on.
// All of it works for a draft and for an accepted proposal alike. A target p
// has already applied is passed over: nothing more will be done to it.
//
// An apply that runs at the same time could still change the ledger after
// this has read it. executor.Ship calls it with the stack's apply lock held
// (LockApply).
func (l *Ledger) VerifyPlan(p *Proposal, stack StackProviders) error {
	if err := p.CheckOwnStack(); err != nil {
		return err
	}
	if err := p.CheckEntries(); err != nil {
		return err
	}
	if err := l.checkSettings(p); err != nil {
		return err
	}
	if err := l.checkRestore(p); err != nil {
		return err
	}
	if err := p.checkReconcile(); err != nil {
		return err
	}
	// Compared as the ledger is read: with no value in clear.
	p, err := l.mask(p)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	if err := l.checkAgainstLedger(p, stack); err != nil {
		return err
	}
	if err := l.checkReferences(p); err != nil {
		return err
	}
	return l.checkAdoptedLookups(p)
}

func (l *Ledger) checkAgainstLedger(p *Proposal, stack StackProviders) error {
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

	now, err := l.Chain()
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}

	orphaned, err := l.orphanedSince(now, id, p)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}

	var wrong []string
	var otherVersion error // said last: what disagrees with the ledger has to be planned again anyway
	sameVersion := func(planned *ProviderRef) error {
		if !p.Kind.NeedsApply() {
			return nil
		}
		return stack.Check(planned)
	}
	check := func(t planTarget, applied func() (bool, error)) error {
		says, err := l.disagreements(chain, p, t, stack)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		by, how, err := l.changedSince(now, id, p.Parent, t.addr)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if by != nil {
			says = append(says, fmt.Sprintf("proposal %s %s it since this change was planned", by.ID, how))
		}
		if t.destroy != nil {
			for _, d := range orphaned[t.addr.String()] {
				says = append(says, d.String()+" has come to need it since this change was planned")
			}
		}
		planned := t.provider
		if planned == nil {
			planned = p.ReadWith(t.addr) // a revert, which is applied with that
		}
		other := sameVersion(planned)
		if len(says) == 0 && other == nil {
			return nil
		}
		done, err := applied()
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if done {
			return nil
		}
		if len(says) > 0 {
			wrong = append(wrong, t.addr.String()+": "+strings.Join(says, ", "))
		}
		if otherVersion == nil {
			otherVersion = other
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
		says, err := l.createDisagreements(chain, now, id, p, addr, raw)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if len(says) > 0 {
			wrong = append(wrong, addr.String()+": "+strings.Join(says, ", "))
		}
		if otherVersion == nil {
			otherVersion = sameVersion(createNodeProvider(raw))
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
		return otherVersion
	}
	again := "Plan the change again"
	if _, _, ok := p.Reconciles(); ok {
		again = "Plan it again"
	} else if p.Kind == KindDriftRevert || p.Kind == KindDriftAdopt {
		again = "Run `ubx scan --propose` on the resource again, without --lookup, or call `plan` with `reconcile`"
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

// createDisagreements is what is wrong with one create of p, whose hash is
// id, given the ledger as p was planned on it and as it is now. A "state"
// key counts whatever it holds.
func (l *Ledger) createDisagreements(planned, now []*Proposal, id string, p *Proposal, addr Address, raw json.RawMessage) ([]string, error) {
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
	} else if by, live, err := l.madeLiveSince(now, id, p.Parent, addr); err != nil {
		return nil, err
	} else if live {
		says = append(says, fmt.Sprintf("it creates the resource, and proposal %s has made one live there since, so this would be a second one", by.ID))
	} else if by != nil {
		says = append(says, fmt.Sprintf("it creates the resource, and proposal %s has made one live there since, which was destroyed again, so the ledger would not hold what this older change creates", by.ID))
	}
	unknown, err := l.unknownCreatesOver(now, id, addr)
	if err != nil {
		return nil, err
	}
	for _, by := range unknown {
		if !p.namesEarlierCreate(addr, by) {
			says = append(says, fmt.Sprintf("it creates the resource, and nobody knows whether proposal %s has created it already, which this change does not say", by))
		}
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

// changedSince is the last proposal that changed addr since the one with
// hash id was planned on parent, and what it did, or nil if none has. Only
// what the ledger counts as a change does: an applied create, modify or
// destroy, and an adoption or a drift record once it is accepted.
//
// One whose call to the provider has no known result may have changed it.
// It counts, unless another has for certain.
func (l *Ledger) changedSince(chain []*Proposal, id, parent string, addr Address) (by *Proposal, how string, err error) {
	since, certain := parent == "", false
	for _, q := range chain {
		if since && q.ID != id {
			did, sure, err := l.changeTo(q, addr)
			if err != nil {
				return nil, "", err
			}
			if did != "" && (sure || !certain) {
				by, how, certain = q, did, sure
			}
		}
		since = since || q.ID == parent
	}
	return by, how, nil
}

// changeTo is what q has done to addr, in words that go between its id and
// the resource, or "" for nothing. sure is false if it may not have.
func (l *Ledger) changeTo(q *Proposal, addr Address) (did string, sure bool, err error) {
	op := q.opOn(addr)
	switch {
	case op == "":
		return "", false, nil
	case q.Kind == KindAdoption:
		return "has adopted", true, nil
	case q.Kind == KindDriftAdopt:
		return "has recorded a drift of", true, nil
	}
	attempts, err := l.ApplyAttempts(q.ID)
	if err != nil {
		return "", false, err
	}
	verb := map[string]string{OpCreate: "created", OpModify: "modified", OpDestroy: "destroyed"}[op]
	switch last := lastCall(attempts, addr); {
	case last == ResourceApplied:
		return "has " + verb, true, nil
	case resultUnknown(last):
		return "may have " + verb, false, nil
	}
	return "", false, nil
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
func (l *Ledger) disagreements(chain []*Proposal, p *Proposal, t planTarget, stack StackProviders) ([]string, error) {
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
	// What p was planned on. An older ubx took a dot in a key for a step, and
	// so did its plans.
	recorded := fold.State
	if fold.then != nil && p.SchemaVersion < onePathReading {
		raw, err := json.Marshal(fold.then)
		if err != nil {
			return nil, err
		}
		if recorded, err = l.maskState(t.addr.Type, raw); err != nil {
			return nil, err
		}
	}
	stateHash, err := ObservedHash(recorded)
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

	var modify Modification
	if t.modify != nil {
		var then map[string]any
		if err := json.Unmarshal(recorded, &then); err != nil {
			return nil, err
		}
		settled, err := settle(p, t.modify, then)
		if err != nil {
			return nil, err
		}
		modify = settled.Modification
		for _, two := range settled.twoReadings {
			switch {
			case len(two.Meant) != 1:
				say(fmt.Sprintf("an older ubx planned it, and %s in it can be read as %s, which the ledger does not settle", two.Path, strings.Join(two.Meant, " or as ")))
			case p.Acceptance == nil:
				say(fmt.Sprintf("an older ubx planned it, and what it calls %s is %s, which whoever approves it would not see", two.Path, two.Meant[0]))
			}
		}
	}

	var paths []string
	switch {
	case t.destroy != nil:
		paths = differingState(recorded, t.destroy.State)
	case p.Kind == KindDriftRevert:
		var after map[string]json.RawMessage
		if after, err = asRecordedThere(modify.After, fold.Secrets, recorded); err == nil {
			paths, err = differingAttributes(recorded, after, modify.Before)
		}
	default:
		paths, err = differingAttributes(recorded, modify.Before, modify.After)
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

	if t.modify != nil {
		recorded := referencesOf(fold.Secrets)
		beforeSecrets, unchangedSecrets := refsAsNow(p, t.modify.BeforeSecrets, fold.Secrets), refsAsNow(p, t.modify.UnchangedSecrets, fold.Secrets)
		var paths []string
		_, _, reconciles := p.Reconciles()
		if p.Kind == KindChange || p.Kind == KindDriftAdopt && (reconciles || len(beforeSecrets) > 0) {
			paths = differingReferences(SecretsUnder(recorded, modify.Before, modify.After), beforeSecrets)
		}
		// One that is missing here is not wrong: a plan made before UBI-355
		// has none. Ship does not send what the plan does not name.
		unchanged := UnchangedSecrets(recorded, modify.Before, modify.After)
		for path, ref := range unchangedSecrets {
			if !sameJSON(ref, unchanged[path]) {
				paths = append(paths, path)
			}
		}
		if len(paths) > 0 {
			sort.Strings(paths)
			say("it names other secrets than were recorded at " + nameSome(paths))
		}
	}

	if fold.ProviderSource != "" && stack.Declares(fold.ProviderSource) {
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

// differingReferences names the paths at which two sets of references to
// declared secrets differ.
func differingReferences(recorded, says map[string]json.RawMessage) []string {
	differ := map[string]json.RawMessage{}
	for path, ref := range recorded {
		if !sameJSON(ref, says[path]) {
			differ[path] = nil
		}
	}
	for path := range says {
		if _, ok := recorded[path]; !ok {
			differ[path] = nil
		}
	}
	return sortedPaths(differ)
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
	differ := map[string]json.RawMessage{}
	for path, raw := range says {
		v, err := decodeAsWritten(raw)
		if held, ok := valueAt(state, path); err != nil || !ok || !reflect.DeepEqual(held, v) {
			differ[path] = nil
		}
	}
	for path := range other {
		if _, ok := says[path]; !ok {
			if _, held := valueAt(state, path); held {
				differ[path] = nil
			}
		}
	}
	return sortedPaths(differ), nil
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
