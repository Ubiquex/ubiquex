package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// SecretMarkerKey is the key of a reference to a secret that the stack's
// settings name: {"$secret": {"name": "db_password"}} (ADR 0013). A plan, the
// ledger and an apply record hold the reference and never the value, which
// is read when the change is applied.
const SecretMarkerKey = "$secret"

// SecretRef is the reference to the declared secret name.
func SecretRef(name string) map[string]any {
	return map[string]any{SecretMarkerKey: map[string]any{"name": name}}
}

// SecretName is the name in v if v is exactly a reference as SecretRef
// makes it.
func SecretName(v any) (name string, ok bool) {
	m, isObject := v.(map[string]any)
	if !isObject || len(m) != 1 {
		return "", false
	}
	inner, isObject := m[SecretMarkerKey].(map[string]any)
	if !isObject || len(inner) != 1 {
		return "", false
	}
	name, ok = inner["name"].(string)
	return name, ok && name != ""
}

// SecretUse is one sensitive attribute that a request set from a declared
// secret, as an apply record keeps it.
type SecretUse struct {
	// Reference is the attribute's value as approved: the reference, or an
	// object or list that holds some. A value written out beside one is a
	// fingerprint.
	Reference json.RawMessage `json:"reference"`
	// SHA256 is the fingerprint of the whole attribute as it was sent, made
	// like every $redacted one. The state holds the same one if the provider
	// gave back what it was sent.
	SHA256 string `json:"sha256"`
}

// SecretNames returns, sorted, the names of the declared secrets that raw
// refers to at any depth. ok is false if something in raw has the $secret
// key and is no reference.
func SecretNames(raw json.RawMessage) (names []string, ok bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, true
	}
	seen := map[string]bool{}
	ok = collectSecretNames(v, seen)
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, ok
}

func collectSecretNames(v any, seen map[string]bool) bool {
	ok := true
	switch t := v.(type) {
	case map[string]any:
		if name, isRef := SecretName(t); isRef {
			seen[name] = true
			return true
		}
		if _, has := t[SecretMarkerKey]; has {
			return false
		}
		for _, el := range t {
			ok = collectSecretNames(el, seen) && ok
		}
	case []any:
		for _, el := range t {
			ok = collectSecretNames(el, seen) && ok
		}
	}
	return ok
}

// ErrBadSecretRef means a proposal has the $secret key in something that is
// not a reference to a declared secret.
var ErrBadSecretRef = errors.New(`not a reference to a declared secret, which is {"$secret": {"name": "..."}}`)

// SecretsOf returns, by resource, the names of the declared secrets that
// applying p sets something from. Resources that skip, if not nil,
// says yes to are left out.
func SecretsOf(p *Proposal, skip func(Address) bool) (map[Address][]string, error) {
	out := map[Address][]string{}
	add := func(addr Address, raws ...json.RawMessage) error {
		if skip != nil && skip(addr) {
			return nil
		}
		seen := map[string]bool{}
		for _, raw := range raws {
			names, ok := SecretNames(raw)
			if !ok {
				return fmt.Errorf("%s: %w", addr, ErrBadSecretRef)
			}
			for _, n := range names {
				if !seen[n] {
					seen[n] = true
					out[addr] = append(out[addr], n)
				}
			}
		}
		sort.Strings(out[addr])
		return nil
	}
	if !p.Kind.NeedsApply() {
		return out, nil
	}
	for _, raw := range p.Delta.Creates {
		var node struct {
			Config json.RawMessage `json:"config"`
		}
		if addr, ok := createNodeAddress(raw); ok && json.Unmarshal(raw, &node) == nil && len(node.Config) > 0 {
			if err := add(addr, node.Config); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range p.Delta.Modifies {
		raws := make([]json.RawMessage, 0, len(m.After))
		for _, raw := range m.After {
			raws = append(raws, raw)
		}
		if err := add(m.Target, raws...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SecretReferences returns the references behind the live resource at addr:
// by the dot-path of a sensitive attribute, with a list element's index as a
// segment, what it was last set from (SecretUse.Reference). The state holds
// the fingerprint at the same path, or null if the provider gives no value
// back. An attribute that something else has changed since, such as an
// adopted drift, has none.
//
// A name is all it keeps. The value sent under it then may not be the one it
// has now.
func (l *Ledger) SecretReferences(addr Address) (map[string]json.RawMessage, error) {
	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("secret references: %w", err)
	}
	return l.SecretReferencesAt(head, addr)
}

// SecretReferencesAt is SecretReferences as of an earlier head, as
// FoldStateAt is to FoldState.
func (l *Ledger) SecretReferencesAt(headID string, addr Address) (map[string]json.RawMessage, error) {
	chain, err := l.ChainFrom(headID)
	if err != nil {
		return nil, fmt.Errorf("secret references: %w", err)
	}
	r, err := l.foldStateOverChain(chain, addr)
	return referencesOf(r.Secrets), err
}

func referencesOf(uses map[string]SecretUse) map[string]json.RawMessage {
	if uses == nil {
		return nil
	}
	refs := make(map[string]json.RawMessage, len(uses))
	for path, use := range uses {
		refs[path] = use.Reference
	}
	return refs
}

// secretUsesOf is what proposalID's applies of addr sent, and the last state
// the provider answered with. A later attempt that sent it again has the
// last word on both.
//
// sent is what the proposal sets, as secretsSentBy takes it.
func (l *Ledger) secretUsesOf(proposalID string, addr Address, sent map[string]json.RawMessage) (map[string]SecretUse, json.RawMessage, error) {
	attempts, err := l.ApplyAttempts(proposalID)
	if err != nil {
		return nil, nil, err
	}
	var uses map[string]SecretUse
	var result json.RawMessage
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address != addr {
				continue
			}
			if len(ra.Secrets) > 0 {
				if uses, err = secretsSentBy(a, ra, sent); err != nil {
					return nil, nil, err
				}
			}
			if len(ra.ProviderResult) > 0 {
				result = ra.ProviderResult
			}
		}
	}
	return uses, result, nil
}

// fingerprintAsRecorded is observed, a read of addr, with a fingerprint
// wherever the ledger holds one. A provider can copy a password into an
// attribute that its schema does not call sensitive. The apply that sent it
// fingerprints the copy, and nothing else knows what it is. A provider can
// also go on returning what a change took away.
//
// The other way round, a reader fingerprints whatever holds a secret that the
// stack declares now (UBI-378). Where the ledger has that same text written
// out, from before, it stays written out. It is no news, and no drift.
func (l *Ledger) fingerprintAsRecorded(addr Address, observed json.RawMessage) (json.RawMessage, error) {
	if l == nil {
		return observed, nil
	}
	chain, err := l.Chain()
	if err != nil {
		return nil, err
	}
	recorded, err := l.foldStateOverChain(chain, addr)
	if err != nil || !recorded.Found || len(recorded.takenAway) == 0 && !strings.Contains(string(recorded.State)+string(observed), RedactedMarkerKey) {
		return observed, err
	}
	var now, was any
	dec := json.NewDecoder(bytes.NewReader(observed))
	dec.UseNumber()
	if err := dec.Decode(&now); err != nil {
		return nil, fmt.Errorf("decode observed state: %w", err)
	}
	if err := json.Unmarshal(recorded.State, &was); err != nil {
		return nil, fmt.Errorf("decode recorded state: %w", err)
	}
	for _, v := range slices.Backward(recorded.takenAway) {
		was = withMissing(was, v)
	}
	salt, err := l.Salt()
	if err != nil {
		return nil, err
	}
	changed := false
	var walk func(now, was any) (any, error)
	walk = func(now, was any) (any, error) {
		if m, ok := was.(map[string]any); ok && isRedactedMarker(m) {
			if m, ok := now.(map[string]any); now == nil || ok && isRedactedMarker(m) {
				return now, nil
			}
			changed = true
			return fingerprintOf(salt, now)
		}
		switch t := now.(type) {
		case map[string]any:
			if text, ok := was.(string); ok && isRedactedMarker(t) {
				same, err := fingerprintOf(salt, text)
				if err != nil || !reflect.DeepEqual(same, now) {
					return now, err
				}
				changed = true
				return text, nil
			}
			w, _ := was.(map[string]any)
			for k, el := range t {
				if t[k], err = walk(el, w[k]); err != nil {
					return nil, err
				}
			}
		case []any:
			w, _ := was.([]any)
			for i, el := range t {
				var from any
				if i < len(w) {
					from = w[i]
				}
				if t[i], err = walk(el, from); err != nil {
					return nil, err
				}
			}
		}
		return now, nil
	}
	out, err := walk(now, was)
	if err != nil || !changed {
		return observed, err
	}
	return json.Marshal(out)
}

// withMissing is v with what only had has.
func withMissing(v, had any) any {
	if v == nil {
		return had
	}
	h, _ := had.(map[string]any)
	in, ok := v.(map[string]any)
	if !ok || isAtomic(in) {
		return v
	}
	out := maps.Clone(in)
	for k, el := range h {
		out[k] = withMissing(in[k], el)
	}
	return out
}

// fingerprintOf is v as the provider package's Redact writes it.
func fingerprintOf(salt []byte, v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var plain any
	if err := json.Unmarshal(raw, &plain); err != nil {
		return nil, err
	}
	if raw, err = json.Marshal(plain); err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(salt)
	h.Write(raw)
	return redactedAs(hex.EncodeToString(h.Sum(nil))), nil
}

// redactedAs is the marker a state holds for sha.
func redactedAs(sha string) map[string]any {
	return map[string]any{RedactedMarkerKey: map[string]any{"sha256": sha}}
}

// placeUses says where in state each use is: at the path it was sent at, or,
// if a list came back in another order, at the path of the same attribute of
// the element that has its fingerprint. A use whose value the provider gave
// back changed, or not at all, stays at its own path, unless another one was
// found there.
func placeUses(state any, uses map[string]SecretUse) map[string]string {
	at := map[string]string{}
	taken := map[string]bool{}
	paths := make([]string, 0, len(uses))
	for p := range uses {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var left []string
	for _, p := range paths {
		if v, ok := valueAt(state, p); ok && reflect.DeepEqual(v, redactedAs(uses[p].SHA256)) {
			at[p], taken[p] = p, true
		} else {
			left = append(left, p)
		}
	}
	if len(left) == 0 {
		return at
	}
	var held []string // every fingerprint in state
	eachValue(state, "", func(path string, v any) bool {
		m, ok := v.(map[string]any)
		if ok && isRedactedMarker(m) {
			held = append(held, path)
			return false
		}
		return true
	})
	sort.Strings(held)
	var lost []string
next:
	for _, p := range left {
		for _, h := range held {
			if taken[h] || pathShape(h) != pathShape(p) {
				continue
			}
			if v, _ := valueAt(state, h); reflect.DeepEqual(v, redactedAs(uses[p].SHA256)) {
				at[p], taken[h] = h, true
				continue next
			}
		}
		lost = append(lost, p)
	}
	for _, p := range lost {
		if !taken[p] {
			at[p], taken[p] = p, true
		}
	}
	return at
}

// WithoutKeptSecrets is config, a resource's as planned, with each sensitive
// attribute that is set from what the ledger recorded for it (refs, as
// SecretReferences returns them) replaced by what state holds there. What is
// left of a difference between config and state is then a change. Whether a
// secret has another value by now is not something it can tell.
func WithoutKeptSecrets(config map[string]any, state json.RawMessage, refs map[string]json.RawMessage) (map[string]any, error) {
	if len(refs) == 0 {
		return config, nil
	}
	var now any
	if err := json.Unmarshal(state, &now); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	was := make(map[string]any, len(refs))
	paths := make([]string, 0, len(refs))
	for p, raw := range refs {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("decode reference at %s: %w", p, err)
		}
		was[p] = v
		paths = append(paths, p)
	}
	sort.Strings(paths)
	// The path of config's value v at path, in state, if it was kept.
	keptAt := func(path string, v any) (string, bool) {
		if ref, ok := was[path]; ok && reflect.DeepEqual(ref, v) {
			return path, true
		}
		for _, p := range paths {
			if pathShape(p) == pathShape(path) && reflect.DeepEqual(was[p], v) {
				return p, true
			}
		}
		return "", false
	}
	var walk func(path string, v any) (out any, keep bool)
	walk = func(path string, v any) (any, bool) {
		if path != "" {
			if p, ok := keptAt(path, v); ok {
				return valueAt(now, p)
			}
		}
		switch t := v.(type) {
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, el := range t {
				if el, keep := walk(attrpath.Join(path, k), el); keep {
					out[k] = el
				}
			}
			return out, true
		case []any:
			out := make([]any, len(t))
			for i, el := range t {
				out[i], _ = walk(attrpath.Join(path, strconv.Itoa(i)), el)
			}
			return out, true
		}
		return v, true
	}
	out, _ := walk("", config)
	return out.(map[string]any), nil
}

// SecretsUnder is the part of refs at the attributes that a modify with this
// before and after changes or removes.
func SecretsUnder(refs map[string]json.RawMessage, before, after map[string]json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	for p, ref := range refs {
		if !touches(before, p) && !touches(after, p) {
			continue
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
		out[p] = ref
	}
	return out
}

// removes reports whether a modify with this before and after takes away
// what is at path, or what it is in.
func removes(before, after map[string]json.RawMessage, path string) bool {
	for k := range before {
		if _, set := after[k]; !set && attrpath.Within(path, k) {
			return true
		}
	}
	return false
}

// touches reports whether a key of side is path, or lies above or below it.
func touches(side map[string]json.RawMessage, path string) bool {
	for k := range side {
		if attrpath.Within(path, k) || attrpath.Within(k, path) {
			return true
		}
	}
	return false
}

// pathShape is path with a * for every list index in it, so that the same
// attribute of two elements has the same one. A * is a key that a map can
// have too, but this is only used to compare one with another.
func pathShape(path string) string {
	keys, err := attrpath.Split(path)
	if err != nil {
		return path
	}
	for i, k := range keys {
		if isIndex(k) {
			keys[i] = "*"
		}
	}
	return attrpath.Of(keys...)
}

func isIndex(key string) bool {
	return key != "" && strings.Trim(key, "0123456789") == ""
}

// eachValue calls visit for every value in v, with its dot-path, and goes
// into one only if visit says so.
func eachValue(v any, path string, visit func(path string, v any) bool) {
	if !visit(path, v) {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		for k, el := range t {
			eachValue(el, attrpath.Join(path, k), visit)
		}
	case []any:
		for i, el := range t {
			eachValue(el, attrpath.Join(path, strconv.Itoa(i)), visit)
		}
	}
}

// AsSent is mod, a modify that sent uses, as a read of the resource can show
// it: with the fingerprints of what was sent in place of the references.
//
// A provider may give no value back for a sensitive attribute. Then observed
// has null there, which says nothing about the change, and unseen has its
// path. The attribute is taken out of the comparison. If nothing is left of
// mod, observed can't tell whether the change was made.
func AsSent(mod Modification, uses map[string]SecretUse, observed json.RawMessage) (sent Modification, unseen []string, err error) {
	if len(uses) == 0 {
		return mod, nil, nil
	}
	var state any
	if err := json.Unmarshal(observed, &state); err != nil {
		return mod, nil, fmt.Errorf("decode observed state: %w", err)
	}
	sides := [2]map[string]any{}
	for i, side := range []map[string]json.RawMessage{mod.Before, mod.After} {
		sides[i] = make(map[string]any, len(side))
		for k, raw := range side {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				return mod, nil, fmt.Errorf("decode %s: %w", k, err)
			}
			sides[i][k] = v
		}
	}
	before, after := sides[0], sides[1]
	set := func(side map[string]any, path string, v any) {
		switch k, ok := oneIn(side, path); {
		case ok && k == path:
			side[k] = v
		case ok:
			setValueAt(side[k], attrpath.Rel(path, k), v)
		}
	}
	for path, use := range uses {
		set(after, path, redactedAs(use.SHA256))
		if v, _ := valueAt(state, path); v != nil {
			continue
		}
		unseen = append(unseen, path)
		for _, side := range sides {
			delete(side, path)
			set(side, path, nil)
		}
	}
	sort.Strings(unseen)
	sent = mod
	sent.Before, sent.After = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for i, out := range []map[string]json.RawMessage{sent.Before, sent.After} {
		for k, v := range sides[i] {
			b, inBefore := before[k]
			if a, inAfter := after[k]; len(unseen) > 0 && inBefore && inAfter && reflect.DeepEqual(a, b) {
				continue // only what can't be seen changed here
			}
			if out[k], err = json.Marshal(v); err != nil {
				return mod, nil, err
			}
		}
	}
	return sent, unseen, nil
}
