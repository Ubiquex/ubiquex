package core

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// What a restore (UBI-227, UBI-317) records of itself in the proposal, beside
// the intent source that names its target. The intent is the author's account,
// and these are what ubx worked out, so the page can say them as such. Both
// are resolution inputs of a new kind with fields that an older ubx knows, so
// it can still read the ledger.
const (
	// IntentSourceRestore is the kind of the intent source of a restore. Its
	// ref is the proposal that the stack is taken back to.
	IntentSourceRestore = "restore"

	// inputKindRestoreTarget has the target in From, and in Status what
	// became of it (effectOf).
	inputKindRestoreTarget = "restore_target"

	// inputKindNotRestored has a resource, the path of one of its attributes
	// in From, and in Status why the restore does not put it back.
	inputKindNotRestored = "restore_left"

	// inputKindOldValue has a resource, the path of one of its attributes in
	// From, and in Status "sent" or "kept" and the attribute of another
	// resource, with its address, that the provider had made that value for
	// (UBI-358).
	inputKindOldValue = "restore_old_value"

	// inputKindSettingsKept has in From the last proposal that changed the
	// stack's settings since the target (UBI-382).
	inputKindSettingsKept = "restore_settings_kept"
)

// Why a restore does not put an attribute back.
const (
	// NotRestoredNewValue: the resource is created again, and the provider
	// gives the attribute a value itself.
	NotRestoredNewValue = "provider_makes_new_value"
	// NotRestoredProviderSets: the provider can set the attribute itself, so
	// a modify leaves it as it is now.
	NotRestoredProviderSets = "provider_can_set_it"
	// NotRestoredNotReturned: it was not set then, and the provider doesn't
	// return it, so nothing shows that a modify has to take it away.
	NotRestoredNotReturned = "provider_does_not_return_it"
)

// NotRestored is the resolution input that says that a restore does not put
// the attribute at path of addr back.
func NotRestored(addr Address, path, why string) ResolutionInput {
	return ResolutionInput{Kind: inputKindNotRestored, Resource: addr.String(), From: path, Status: why}
}

// IsNotRestored reports whether in is what NotRestored returns.
func (in ResolutionInput) IsNotRestored() bool { return in.Kind == inputKindNotRestored }

// WhyNotRestored is what a person reads about a NotRestored input, after the
// name of the attribute.
func WhyNotRestored(why string) string {
	switch why {
	case NotRestoredNewValue:
		return "the resource is created again, and the provider gives this a new value"
	case NotRestoredProviderSets:
		return "it was different then, but the provider can set it itself, so it stays as it is now"
	case NotRestoredNotReturned:
		return "it was not set then, but the provider does not return it, so it may still have the value it was given since"
	}
	return why
}

// OldValue is the resolution input that says that the attribute at path of
// addr has the value that the provider had made for attr of another resource,
// which is not that one any more, and that nothing says where the value came
// from. sent is false if the restore leaves it there and does not send it.
func OldValue(addr Address, path string, sent bool, of Address, attr string) ResolutionInput {
	status := "kept "
	if sent {
		status = "sent "
	}
	return ResolutionInput{Kind: inputKindOldValue, Resource: addr.String(), From: path, Status: status + of.String() + "." + attr}
}

// OldValueSays is what a person reads about an OldValue input, after the name
// of the attribute, and ok is false for any other input.
func (in ResolutionInput) OldValueSays() (says string, ok bool) {
	if in.Kind != inputKindOldValue {
		return "", false
	}
	return oldValueSays(in.Status), true
}

func oldValueSays(status string) string {
	what, of, _ := strings.Cut(status, " ")
	parts := strings.SplitN(of, ".", 4)
	if len(parts) != 4 || what != "sent" && what != "kept" {
		return status
	}
	had := strings.Join(parts[:3], ".") + " had as its " + parts[3]
	if what == "sent" {
		return "the old value is sent, which " + had
	}
	return "it still has the old value, which " + had
}

// WhyOldValue is what a person reads about OldValue inputs together.
const WhyOldValue = "The ledger does not say where these values came from. Each is one that the provider had made for another resource, which this restore creates again, or which has been since. It has a new one then. " +
	"If the old one was meant to refer to that resource, it refers to nothing any more, and the provider can refuse it"

// RestoredFrom is the proposal that p, a restore, takes its stack back to, or
// "" if p is no restore.
func (p *Proposal) RestoredFrom() string {
	for _, s := range p.Intent.Sources {
		if s.Kind == IntentSourceRestore {
			return s.Ref
		}
	}
	return ""
}

// What became of a restore's target, the first word of its Status. The time
// follows, if there is one.
const (
	effectAll     = "applied"
	effectPart    = "partially_applied"
	effectNone    = "not_applied"
	effectUnknown = "unknown"
)

// RestoreTarget is the resolution input that names target as what a restore
// takes the stack back to, and says when target took effect.
func (l *Ledger) RestoreTarget(target *Proposal) (ResolutionInput, error) {
	effect, err := l.effectOf(target)
	if err != nil {
		return ResolutionInput{}, fmt.Errorf("restore target: %w", err)
	}
	return ResolutionInput{Kind: inputKindRestoreTarget, From: target.ID, Status: effect}, nil
}

func (l *Ledger) effectOf(p *Proposal) (string, error) {
	if p.Kind.OnlyRecords() {
		if p.Acceptance == nil || p.Acceptance.AcceptedAt == "" {
			return effectAll, nil
		}
		return effectAll + " " + p.Acceptance.AcceptedAt, nil
	}
	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		return "", err
	}
	total, applied, unknown, at := 0, 0, 0, ""
	for _, addr := range p.targets() {
		total++
		switch last := lastCall(attempts, addr); {
		case last == ResourceApplied:
			applied++
			if t := appliedAt(attempts, addr); t > at {
				at = t
			}
		case resultUnknown(last):
			unknown++
		}
	}
	switch {
	case total == 0:
		// It changes nothing, so it is over once somebody has run it.
		for _, a := range attempts {
			if a.Summary != nil {
				return strings.TrimSpace(effectAll + " " + a.Summary.FinishedAt), nil
			}
		}
		return effectNone, nil
	case applied == total:
		return strings.TrimSpace(effectAll + " " + at), nil
	case applied > 0:
		return strings.TrimSpace(effectPart + " " + at), nil
	case unknown > 0:
		return effectUnknown, nil
	}
	return effectNone, nil
}

// targets is every resource that p changes.
func (p *Proposal) targets() []Address {
	var out []Address
	for _, raw := range p.Delta.Creates {
		if addr, err := createdAddress(raw); err == nil {
			out = append(out, addr)
		}
	}
	for i := range p.Delta.Modifies {
		out = append(out, p.Delta.Modifies[i].Target)
	}
	for i := range p.Delta.Destroys {
		out = append(out, p.Delta.Destroys[i].Address)
	}
	return out
}

func appliedAt(attempts []*ApplyRecord, addr Address) string {
	at := ""
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address != addr {
				continue
			}
			for _, t := range ra.Transitions {
				if t.State == ResourceApplied {
					at = t.At
				}
			}
		}
	}
	return at
}

// SettingsKept is the resolution input that says that a restore to target leaves
// the stack's settings as they are, if they have changed since.
func (l *Ledger) SettingsKept(target *Proposal) (in ResolutionInput, changed bool, err error) {
	chain, err := l.Chain()
	if err != nil {
		return ResolutionInput{}, false, fmt.Errorf("restore target: %w", err)
	}
	in, changed = settingsKept(chain, target)
	return in, changed, nil
}

func settingsKept(chain []*Proposal, target *Proposal) (ResolutionInput, bool) {
	for i, q := range chain {
		if q.ID != target.ID {
			continue
		}
		if _, last := settingsIn(chain[i+1:], target.Stack); last != nil {
			return ResolutionInput{Kind: inputKindSettingsKept, From: last.ID}, true
		}
	}
	return ResolutionInput{}, false
}

// SettingsKeptSays is what a person reads about a SettingsKept input, and ok is
// false for any other input.
func (in ResolutionInput) SettingsKeptSays() (says string, ok bool) {
	if in.Kind != inputKindSettingsKept {
		return "", false
	}
	return fmt.Sprintf(settingsKeptText, in.From), true
}

const settingsKeptText = "The settings of the stack have changed since, last with proposal %s, and a restore does not put them back. " +
	"It works with the providers, and the versions of them, that the stack has now."

// checkRestore refuses a restore that names a target the stack's ledger, up
// to p's parent, does not have, or two of them. A draft also has to say about
// it what the ledger does: whoever approves it reads that. The target of an
// accepted one can have been applied further since.
func (l *Ledger) checkRestore(p *Proposal) error {
	var target *ResolutionInput
	for i, in := range p.Resolution.Inputs {
		if in.Kind != inputKindRestoreTarget {
			continue
		}
		if target != nil {
			return fmt.Errorf("%w: it names two proposals to restore. Plan the restore again", ErrDisagreesWithLedger)
		}
		target = &p.Resolution.Inputs[i]
	}
	if target == nil {
		return nil
	}
	if from := p.RestoredFrom(); from != target.From {
		return fmt.Errorf("%w: its intent names %q as the proposal it restores, and its resolution %q. Plan the restore again", ErrDisagreesWithLedger, from, target.From)
	}
	chain, err := l.chainUpTo(p.Parent)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	for _, q := range chain {
		if q.ID != target.From || q.Stack != p.Stack {
			continue
		}
		if p.Acceptance != nil {
			return nil
		}
		effect, err := l.effectOf(q)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		if effect != target.Status {
			return fmt.Errorf("%w about proposal %s, which it restores: what became of that one has changed. Plan the restore again", ErrDisagreesWithLedger, q.ID)
		}
		var says []ResolutionInput
		for _, in := range p.Resolution.Inputs {
			if in.Kind == inputKindSettingsKept {
				says = append(says, in)
			}
		}
		if kept, changed := settingsKept(chain, q); changed != (len(says) == 1) || len(says) > 1 || changed && says[0].From != kept.From {
			return fmt.Errorf("%w about whether the settings of the stack have changed since proposal %s, which it restores. Plan the restore again", ErrDisagreesWithLedger, q.ID)
		}
		return nil
	}
	return fmt.Errorf("%w: it restores proposal %q, which stack %s did not have when this was planned. Plan the restore again", ErrDisagreesWithLedger, target.From, p.Stack)
}

// SetByChangeAt answers, for the attributes of addr as of an earlier head,
// whether what is at path came from an applied change. If not, the provider
// made the value or somebody adopted it.
func (l *Ledger) SetByChangeAt(headID string, addr Address) (func(path string) (bool, error), error) {
	chain, err := l.ChainFrom(headID)
	if err != nil {
		return nil, err
	}
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil {
		return nil, err
	}
	return func(path string) (bool, error) { return l.setByChange(chain, fold.Modifies, addr, path) }, nil
}

// ChangedSince reports whether a change after headID was applied to addr and
// touched what is at path.
func (l *Ledger) ChangedSince(headID string, addr Address, path string) (bool, error) {
	chain, err := l.Chain()
	if err != nil {
		return false, err
	}
	fold, err := l.foldStateOverChain(chain, addr)
	if err != nil {
		return false, err
	}
	after := false
	for _, p := range chain {
		mod, ok := fold.Modifies[p.ID]
		if after && p.SetsOutToCreate(addr) {
			return true, nil // it is another resource by now
		}
		if after && ok && (touches(mod.Before, path) || touches(mod.After, path)) {
			_, applied, err := l.shippedModifyFold(p.ID, addr)
			if err != nil || applied {
				return applied, err
			}
		}
		after = after || p.ID == headID
	}
	return false, nil
}

// CompleteReference reports whether ref, as SecretReferences returns it, has a
// declared secret for every value in it, so that it can be sent again.
func CompleteReference(ref json.RawMessage) bool { return completeReference(ref) }

// ValueAt is the value at path in v, a decoded state.
func ValueAt(v any, path string) (any, bool) { return valueAt(v, path) }

// SetValueAt sets what is at path in v, a decoded state, if there is
// something, or if only the last key is missing.
func SetValueAt(v any, path string, to any) bool { return setValueAt(v, path, to) }

// RemoveValueAt takes away the attribute at path in v, a decoded state. An
// element of a list stays, as null.
func RemoveValueAt(v any, path string) {
	keys, err := attrpath.Split(path)
	if err != nil {
		return
	}
	last := len(keys) - 1
	switch in, _ := valueAtKeys(v, keys[:last]); t := in.(type) {
	case map[string]any:
		delete(t, keys[last])
	case []any:
		if i, ok := indexIn(t, keys[last]); ok {
			t[i] = nil
		}
	}
}

// UnsettledPaths is where raw, a state, has something that the ledger does not
// say (UnsettledMarkerKey), sorted.
func UnsettledPaths(raw json.RawMessage) []string {
	if !HoldsUnsettled(raw) {
		return nil
	}
	v, _ := decodeAny(raw)
	found := map[string]json.RawMessage{}
	eachValue(v, "", func(path string, el any) bool {
		m, _ := el.(map[string]any)
		if _, has := m[UnsettledMarkerKey]; has {
			found[path] = nil
			return false
		}
		return true
	})
	return sortedPaths(found)
}
