package core

import (
	"encoding/json"
	"fmt"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// What a modify sends for a sensitive attribute that it does not change and
// the provider gives no value for (UBI-355). A provider that writes the whole
// resource would clear it, so the declared secret is sent again, as it was. If
// that can't be done, the resource is not modified. Only a value that the
// provider made itself is left out: nobody has it to send.

// Unchanged is a sensitive attribute that a modify does not touch and that a
// read gave no value for.
type Unchanged struct {
	Path string // in the read

	// Secret is what it was last set from, with the fingerprint of what was
	// sent then, or nil if there is no complete reference to send again.
	Secret *SecretUse

	// Approved is set if the modify names Secret for it.
	Approved bool

	// SetByChange is set if a change gave it its value: from something that
	// left no reference, if Secret is nil.
	SetByChange bool
}

// UnchangedNotKnown is what read, made just before mod, does not know of what
// mod leaves as it is.
func (l *Ledger) UnchangedNotKnown(read *Observation, mod Modification) ([]Unchanged, error) {
	var out []Unchanged
	var fold foldResult
	var chain []*Proposal
	for _, path := range read.NotKnown {
		at := read.recordedAt[path]
		if touches(mod.Before, at) || touches(mod.After, at) {
			continue
		}
		if chain == nil {
			var err error
			if chain, err = l.Chain(); err != nil {
				return nil, err
			}
			if fold, err = l.foldStateOverChain(chain, mod.Target); err != nil {
				return nil, err
			}
		}
		u := Unchanged{Path: path}
		if use, ok := fold.Secrets[at]; ok && completeReference(use.Reference) {
			u.Secret = &use
			u.Approved = sameJSON(use.Reference, mod.UnchangedSecrets[at])
		} else {
			var err error
			if u.SetByChange, err = l.setByChange(chain, fold.Modifies, mod.Target, at); err != nil {
				return nil, err
			}
		}
		out = append(out, u)
	}
	return out, nil
}

// UnchangedSecrets is the part of refs, a resource's references, that a modify
// with this before and after leaves as it is and that can be sent again.
func UnchangedSecrets(refs map[string]json.RawMessage, before, after map[string]json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	for path, ref := range refs {
		if touches(before, path) || touches(after, path) || !completeReference(ref) {
			continue
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
		out[path] = ref
	}
	return out
}

// completeReference reports whether ref has a declared secret for every value
// in it. A value that was written out beside one is only a fingerprint.
func completeReference(ref json.RawMessage) bool {
	names, ok := SecretNames(ref)
	return ok && len(names) > 0 && len(RedactedPaths(ref)) == 0
}

// setByChange reports whether what addr has at path came from an applied
// change, as of chain. Which element of a list path is in is not looked at:
// what one element was set to, another could be. modifies is the fold's.
func (l *Ledger) setByChange(chain []*Proposal, modifies map[string]settledModify, addr Address, path string) (set bool, err error) {
	shape := pathShape(path)
	holds := func(at string, raw json.RawMessage) (bool, error) {
		v, err := decodeAny(raw)
		if err != nil {
			return false, fmt.Errorf("%s: %w", addr, err)
		}
		found := false
		eachValue(v, at, func(p string, el any) bool {
			m, isObject := el.(map[string]any)
			switch got := pathShape(p); {
			case el == nil:
			case attrpath.Within(got, shape):
				found = true
			case attrpath.Within(shape, got):
				found = isObject && isValueMarker(m) // for all of what path is in
			}
			return !found
		})
		return found, nil
	}
	for _, p := range chain {
		for _, raw := range p.Delta.Creates {
			at, ok := createNodeAddress(raw)
			if !ok || at != addr {
				continue
			}
			var node struct {
				Config json.RawMessage `json:"config"`
				State  json.RawMessage `json:"state"`
			}
			if err := json.Unmarshal(raw, &node); err != nil {
				return false, fmt.Errorf("%s: %w", addr, err)
			}
			if len(node.State) > 0 {
				set = false // adopted
				continue
			}
			_, _, _, applied, err := l.shippedCreateFold(p.ID, addr)
			if err != nil {
				return false, err
			}
			if applied && len(node.Config) > 0 {
				if set, err = holds("", node.Config); err != nil {
					return false, err
				}
			}
		}
		if p.Kind != KindChange {
			continue // records what somebody else did
		}
		if mod, ok := modifies[p.ID]; ok && (touches(mod.Before, path) || touches(mod.After, path)) {
			_, applied, err := l.shippedModifyFold(p.ID, addr)
			if err != nil {
				return false, err
			}
			if !applied {
				continue
			}
			set = false
			for at, raw := range mod.After {
				has, err := holds(at, raw)
				if err != nil {
					return false, err
				}
				set = set || has
			}
		}
	}
	return set, nil
}

// SetReference puts u's reference at its path in state, a request's.
func (u Unchanged) SetReference(state json.RawMessage) (json.RawMessage, error) {
	v, err := decodeAny(state)
	if err != nil {
		return nil, err
	}
	ref, err := decodeAny(u.Secret.Reference)
	if err != nil {
		return nil, err
	}
	if !setValueAt(v, u.Path, ref) {
		return nil, fmt.Errorf("there is no place for %s", u.Path)
	}
	return json.Marshal(v)
}
