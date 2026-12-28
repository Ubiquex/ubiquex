package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// What a plan that settles a difference between the ledger and live
// infrastructure records of itself (UBI-352, ADR 0014). It is a drift_adopt, a
// drift_revert or a destroy like any other. These resolution inputs say what
// was asked for and what the read did not settle, for the page and for the
// apply. They are ubx's own statements. An older ubx knows their fields, so it
// can still read the ledger.
const (
	// inputKindReconcile has the resource, and in Status which of the
	// Reconcile words it is. From is the source of the provider it was read
	// through, if that has one.
	inputKindReconcile = "reconcile"

	// inputKindReconcileNotKnown has a sensitive attribute of the resource in
	// From that the provider returned no value for.
	inputKindReconcileNotKnown = "reconcile_not_known"

	// inputKindReconcileLeft has an attribute of the resource in From that
	// differs and that an undo does not put back, because only the provider
	// can set it.
	inputKindReconcileLeft = "reconcile_left"
)

// olderUbxNote is the resource of a data_source input that a plan to record a
// resource as gone has, and that is no data source (UBI-359). It is for a ubx
// built before 20 December 2026 (commit f6e04454), which drops a field it
// doesn't know and would destroy a resource that is back. Every ubx built since
// 25 August 2026 (commit 0fe29e3b) checks a change's data sources before
// anything else, and refuses one whose resource is not an address with that
// text in the message. No release that can destroy a resource is older. (If the
// stack has a table of providers, it stops one step before that, and says only
// that provider "" is not declared.)
//
// It must not parse as an address, and entries hold it, so it stays as it is.
const olderUbxNote = "upgrade ubx: this only records a resource as gone, and this version would destroy it"

func (in ResolutionInput) isOlderUbxNote() bool {
	return in.Kind == inputKindDataSource && in.Resource == olderUbxNote
}

// IsDataSource reports whether in is a read of a data source.
func (in ResolutionInput) IsDataSource() bool {
	return in.Kind == inputKindDataSource && !in.isOlderUbxNote()
}

// What a reconcile does about the difference.
const (
	ReconcileKeep = "keep" // the ledger records what is there
	ReconcileUndo = "undo" // an apply puts back what the ledger recorded
	ReconcileGone = "gone" // the ledger records that the resource is gone
)

var (
	// ErrNoSecretToUndo means a revert would have to set a sensitive attribute
	// that the ledger has no declared secret for.
	ErrNoSecretToUndo = errors.New("the ledger keeps only a fingerprint of a sensitive value, and has no declared secret to set it from again")

	// ErrOnlyProviderSets means that everything that differs is the
	// provider's own to set.
	ErrOnlyProviderSets = errors.New("only the provider itself can set what differs, so it can't be put back")
)

// AsReconcile makes p, which settles addr in the way action names, say so.
// source is the provider it was read through, and notKnown what that read did
// not know.
func (p *Proposal) AsReconcile(addr Address, action, source string, notKnown []string) {
	inputs := []ResolutionInput{{Kind: inputKindReconcile, Resource: addr.String(), From: source, Status: action}}
	for _, path := range notKnown {
		inputs = append(inputs, ResolutionInput{Kind: inputKindReconcileNotKnown, Resource: addr.String(), From: path})
	}
	if action == ReconcileGone {
		inputs = append(inputs, ResolutionInput{Kind: inputKindDataSource, Resource: olderUbxNote})
		for i := range p.Delta.Destroys {
			if d := &p.Delta.Destroys[i]; d.Address == addr {
				d.OnlyIfGone = true
			}
		}
	}
	p.Resolution.Inputs = append(p.Resolution.Inputs, inputs...)
}

// Reconciles is the resource that p settles and which of the Reconcile words
// it is. ok is false if p is not what AsReconcile makes.
func (p *Proposal) Reconciles() (addr Address, action string, ok bool) {
	for _, in := range p.Resolution.Inputs {
		if in.Kind == inputKindReconcile {
			addr, ok = ParseAddress(in.Resource)
			return addr, in.Status, ok
		}
	}
	return Address{}, "", false
}

// RecordsGone reports whether p's destroy of addr only records that the
// resource is gone. If it is there, it is not destroyed. Either of the two
// ways to say so is enough: the first entries have no OnlyIfGone.
func (p *Proposal) RecordsGone(addr Address) bool {
	if at, action, ok := p.Reconciles(); ok && action == ReconcileGone && at == addr {
		return true
	}
	return slices.ContainsFunc(p.Delta.Destroys, func(d DestroyEntry) bool { return d.OnlyIfGone && d.Address == addr })
}

// checkOnlyIfGone refuses p if what tells this ubx that p only records a
// resource as gone, and what tells an older one, do not agree.
func (p *Proposal) checkOnlyIfGone() error {
	addr, action, ok := p.Reconciles()
	gone := ok && action == ReconcileGone
	for _, d := range p.Delta.Destroys {
		if want := gone && d.Address == addr; d.OnlyIfGone != want {
			return fmt.Errorf("delta.destroys entry for %q: only_if_gone is %v, and has to be %v. Plan it again", d.Address, d.OnlyIfGone, want)
		}
	}
	notes := 0
	for _, in := range p.Resolution.Inputs {
		if in.isOlderUbxNote() {
			notes++
		}
	}
	if gone && notes != 1 || !gone && notes != 0 {
		return fmt.Errorf("resolution.inputs has the note to an older ubx %d time(s), and only a plan that records a resource as gone has it, once. Plan it again", notes)
	}
	return nil
}

// ReadThrough is the source of the provider that p, a reconcile, read addr
// through, or "".
func (p *Proposal) ReadThrough(addr Address) string {
	for _, in := range p.Resolution.Inputs {
		if in.Kind == inputKindReconcile && in.Resource == addr.String() {
			return in.From
		}
	}
	return ""
}

// ReadWith is the provider, with its version, that the read of addr that p was
// made from went through. It is nil if p says none, as one from before UBI-381
// does.
func (p *Proposal) ReadWith(addr Address) *ProviderRef {
	for i := range p.Resolution.Inputs {
		if in := &p.Resolution.Inputs[i]; in.Provider != nil && in.Resource == addr.String() {
			return in.Provider
		}
	}
	return nil
}

// NotUndone lists the attributes of addr that differ and that p, a
// drift_revert, does not put back.
func (p *Proposal) NotUndone(addr Address) []string {
	return p.reconcilePaths(inputKindReconcileLeft, addr)
}

// NotKnownThen lists the sensitive attributes of addr that the read p was
// planned on has no value for.
func (p *Proposal) NotKnownThen(addr Address) []string {
	return p.reconcilePaths(inputKindReconcileNotKnown, addr)
}

func (p *Proposal) reconcilePaths(kind string, addr Address) []string {
	var paths []string
	for _, in := range p.Resolution.Inputs {
		if in.Kind == kind && in.Resource == addr.String() {
			paths = append(paths, in.From)
		}
	}
	return paths
}

// checkReconcile refuses a proposal that says it settles something it does
// not. An accepted one can be from before OnlyIfGone: then the resolution
// input says enough, and it is applied by that.
func (p *Proposal) checkReconcile() error {
	if err := p.checkOnlyIfGone(); err != nil {
		if _, action, _ := p.Reconciles(); p.Acceptance == nil || action != ReconcileGone {
			return fmt.Errorf("%w: %w", ErrDisagreesWithLedger, err)
		}
	}
	var said []ResolutionInput
	for _, in := range p.Resolution.Inputs {
		if in.Kind == inputKindReconcile {
			said = append(said, in)
		}
	}
	if len(said) == 0 {
		return nil
	}
	refuse := func(why string) error {
		return fmt.Errorf("%w: %s. Plan it again", ErrDisagreesWithLedger, why)
	}
	if len(said) > 1 {
		return refuse("it names two resources to reconcile")
	}
	in, targets := said[0], p.targets()
	if len(targets) != 1 || targets[0].String() != in.Resource {
		return refuse(fmt.Sprintf("it says it reconciles %s, and that is not the one resource it is about", in.Resource))
	}
	kind := map[string]ProposalKind{ReconcileKeep: KindDriftAdopt, ReconcileUndo: KindDriftRevert, ReconcileGone: KindChange}[in.Status]
	if p.Kind != kind || in.Status == ReconcileGone && len(p.Delta.Destroys) != 1 {
		return refuse(fmt.Sprintf("it says it reconciles %s with %q, and does something else", in.Resource, in.Status))
	}
	return nil
}

// withSecretsBack is after, what a revert sets, with the declared secret in
// the place of every fingerprint that has one in refs, the resource's
// references. noSecret lists the ones that have none.
func withSecretsBack(after, refs map[string]json.RawMessage) (out map[string]json.RawMessage, noSecret []string, err error) {
	out = make(map[string]json.RawMessage, len(after))
	for key, raw := range after {
		v, err := decodeAsWritten(raw)
		if err != nil {
			return nil, nil, err
		}
		for path, ref := range refs {
			if !attrpath.Within(path, key) || !completeReference(ref) {
				continue
			}
			to, err := decodeAsWritten(ref)
			if err != nil {
				return nil, nil, err
			}
			if path == key {
				v = to
			} else {
				setValueAt(v, attrpath.Rel(path, key), to)
			}
		}
		if out[key], err = json.Marshal(v); err != nil {
			return nil, nil, err
		}
	}
	return out, RedactedPathsIn(out), nil
}

// asRecordedThere is after, what a revert sets, with what recorded has in the
// place of every reference that is the one the ledger holds.
func asRecordedThere(after map[string]json.RawMessage, uses map[string]SecretUse, recorded json.RawMessage) (map[string]json.RawMessage, error) {
	if len(uses) == 0 {
		return after, nil
	}
	state, err := decodeAsWritten(recorded)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(after))
	for key, raw := range after {
		v, err := decodeAsWritten(raw)
		if err != nil {
			return nil, err
		}
		for path, use := range uses {
			if !attrpath.Within(path, key) {
				continue
			}
			is, ok := v, true
			if path != key {
				is, ok = valueAt(v, attrpath.Rel(path, key))
			}
			got, err := json.Marshal(is)
			if err != nil {
				return nil, err
			}
			if !ok || !sameJSON(got, use.Reference) {
				continue
			}
			was, _ := valueAt(state, path)
			if path == key {
				v = was
			} else {
				setValueAt(v, attrpath.Rel(path, key), was)
			}
		}
		if out[key], err = json.Marshal(v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// providerSets takes the attributes that only the provider can set out of
// before and after, and lists them.
func providerSets(before, after map[string]json.RawMessage, resourceSchema any) (left []string) {
	owned, ok := resourceSchema.(AttrOwnership)
	if !ok {
		return nil
	}
	for _, path := range sortedPaths(before, after) {
		keys, err := attrpath.Split(path)
		if err != nil || !owned.IsAttrProviderOwned(keys[0]) {
			continue
		}
		left = append(left, path)
		delete(before, path)
		delete(after, path)
	}
	return left
}

// asRead is the state that p, a drift_adopt or a drift_revert, was planned on
// for addr: what the ledger recorded, with the difference that was read.
func (p *Proposal) asRead(addr Address, recorded json.RawMessage) (json.RawMessage, error) {
	for _, m := range p.Delta.Modifies {
		if m.Target != addr {
			continue
		}
		if p.Kind == KindDriftRevert {
			m.Before, m.After = m.After, m.Before
		}
		return ApplyAfter(recorded, m)
	}
	return nil, fmt.Errorf("it has no entry for %s", addr)
}

// changedAgain lists what observed, a read of addr, has different from what
// p, a drift_adopt or a drift_revert, was planned on. What the provider alone
// sets and p leaves is not counted.
func (p *Proposal) changedAgain(addr Address, recorded, observed json.RawMessage, resourceSchema any) ([]string, error) {
	then, err := p.asRead(addr, recorded)
	if err != nil {
		return nil, err
	}
	before, after, err := DiffAttributes(then, observed)
	if err != nil {
		return nil, err
	}
	before, after = FilterNormalizationNoise(before, after, resourceSchema)
	left := p.NotUndone(addr)
	paths := slices.DeleteFunc(sortedPaths(before, after), func(path string) bool { return slices.Contains(left, path) })
	sort.Strings(paths)
	return paths, nil
}

// SameAsPlanned refuses p, a drift_adopt or a drift_revert, if res, a new scan
// of its resource, is not what it was planned on.
func (p *Proposal) SameAsPlanned(l *Ledger, res *ScanResult) error {
	if in, ok := p.ResourceInput(res.Address); ok && in.ObservedHash == res.ObservedHash {
		return nil
	}
	recorded, _, err := l.FoldState(res.Address)
	if err != nil {
		return err
	}
	changed, err := p.changedAgain(res.Address, recorded, res.Observed, res.ResourceSchema)
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	return staleSettlement(res.Address, changed)
}

func staleSettlement(addr Address, changed []string) error {
	return fmt.Errorf("%w: %s changed again since this was planned, at %s. Plan it again", ErrStaleObservation, addr, nameSome(changed))
}

// noSecretError names the attributes that a revert can't set.
func noSecretError(addr Address, paths []string) error {
	return fmt.Errorf("%s: %s: %w. Plan a change that sets it from a declared secret, or keep the value that is there", addr, strings.Join(paths, ", "), ErrNoSecretToUndo)
}
