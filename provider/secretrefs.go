package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// secretMarkerKey matches core.SecretMarkerKey, a wire-format convention
// that both sides keep, like redactedMarkerKey.
const secretMarkerKey = "$secret"

// secretName is the name in v if v is exactly {"$secret": {"name": "..."}}.
func secretName(v any) (string, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return "", false
	}
	inner, ok := m[secretMarkerKey].(map[string]any)
	if !ok || len(inner) != 1 {
		return "", false
	}
	name, ok := inner["name"].(string)
	return name, ok && name != ""
}

// SecretUse is one sensitive attribute of a request that is set from a
// declared secret. It holds no value (core.SecretUse).
type SecretUse struct {
	// Reference is the attribute as the plan has it: {"$secret": ...}, or an
	// object or list with such references in it. A value that is written out
	// beside one is a fingerprint here.
	Reference json.RawMessage
	// SHA256 is the fingerprint of the attribute as it was sent.
	SHA256 string
}

// Declare remembers the value of the declared secret name, which Fill puts
// into requests. Clean finds it from here on.
func (s *Secrets) Declare(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.declared == nil {
		s.declared = map[string]string{}
	}
	s.declared[name] = value
	s.learn(value)
}

// Fill is state, an object shaped by block, with every reference to a
// declared secret replaced by the secret's value. uses has the attributes
// it set, by dot-path. A reference anywhere but in a sensitive attribute
// (SensitivityOf) is an error: Redact would leave the value in the ledger.
func (s *Secrets) Fill(source, typeName string, block Block, salt []byte, state json.RawMessage) (filled json.RawMessage, uses map[string]SecretUse, err error) {
	if !strings.Contains(string(state), secretMarkerKey) {
		return state, nil, nil
	}
	var decoded any
	if err := decodeNumbers(state, &decoded); err != nil {
		return nil, nil, fmt.Errorf("decode: %w", err)
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		return state, nil, nil
	}
	uses = map[string]SecretUse{}
	if err := SensitivityOf(source, typeName, block).Each(m, func(holder map[string]any, name, path string) error {
		planned := holder[name]
		if !holdsSecret(planned) {
			return nil
		}
		value, err := s.fill(planned)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		ref, err := referenceForm(salt, planned)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		use := SecretUse{}
		if use.Reference, err = json.Marshal(ref); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if use.SHA256, err = fingerprint(salt, value); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		holder[name], uses[path] = value, use
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if path, ok := findSecret(planned{m, uses}, ""); ok {
		return nil, nil, fmt.Errorf("%s refers to a secret, and nothing says that it is sensitive: not the provider's schema, and not ubx's own list", path)
	}
	filled, err = json.Marshal(m)
	return filled, uses, err
}

// FillSettings is config, a provider's own settings, with every reference to a
// declared secret replaced by the secret's value. Unlike Fill it takes one
// anywhere: nothing records these settings again, and not every provider says
// which of them are sensitive.
func (s *Secrets) FillSettings(config json.RawMessage) (json.RawMessage, error) {
	var decoded any
	if err := decodeNumbers(config, &decoded); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	filled, err := s.fill(decoded)
	if err != nil {
		return nil, err
	}
	return json.Marshal(filled)
}

// WrittenOut lists what the schema of the provider source, block, calls
// sensitive in config, its own settings, and what has a value there instead of
// a reference to a secret. The paths are sorted, and no value is in them.
func WrittenOut(source string, block Block, config json.RawMessage) ([]string, error) {
	var decoded any
	if err := decodeNumbers(config, &decoded); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	m, _ := decoded.(map[string]any)
	var paths []string
	err := SensitivityOf(source, "", block).Each(m, func(holder map[string]any, name, path string) error {
		if holdsWrittenOut(holder[name]) {
			paths = append(paths, path)
		}
		return nil
	})
	slices.Sort(paths)
	return paths, err
}

// holdsWrittenOut reports whether something in v is neither a reference to a
// secret nor empty.
func holdsWrittenOut(v any) bool {
	if _, ok := secretName(v); ok {
		return false
	}
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	case map[string]any:
		return slices.ContainsFunc(slices.Collect(maps.Values(t)), holdsWrittenOut)
	case []any:
		return slices.ContainsFunc(t, holdsWrittenOut)
	}
	return true
}

// planned is a request's object, and which of its attributes are filled in
// and so are not to be searched: a secret's value is not a reference.
type planned struct {
	v    any
	uses map[string]SecretUse
}

func findSecret(p planned, path string) (string, bool) {
	if _, done := p.uses[path]; done && path != "" {
		return "", false
	}
	switch t := p.v.(type) {
	case map[string]any:
		if _, ok := t[secretMarkerKey]; ok {
			return path, true
		}
		for k, v := range t {
			if at, ok := findSecret(planned{v, p.uses}, attrpath.Join(path, k)); ok {
				return at, true
			}
		}
	case []any:
		for i, v := range t {
			if at, ok := findSecret(planned{v, p.uses}, attrpath.Join(path, strconv.Itoa(i))); ok {
				return at, true
			}
		}
	}
	return "", false
}

func holdsSecret(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[secretMarkerKey]; ok {
			return true
		}
		for _, el := range t {
			if holdsSecret(el) {
				return true
			}
		}
	case []any:
		for _, el := range t {
			if holdsSecret(el) {
				return true
			}
		}
	}
	return false
}

func (s *Secrets) fill(v any) (any, error) {
	if name, ok := secretName(v); ok {
		s.mu.Lock()
		value, known := s.declared[name]
		s.mu.Unlock()
		if !known {
			return nil, fmt.Errorf("the secret %q has not been read", name)
		}
		return value, nil
	}
	return mapParts(v, func(m map[string]any) error {
		if _, ok := m[secretMarkerKey]; ok {
			return errors.New(`not a well-formed secret reference, which is {"$secret": {"name": "..."}}`)
		}
		return nil
	}, s.fill)
}

// mapParts is v with f applied to each value directly in it, if v is an
// object that check lets pass or a list.
func mapParts(v any, check func(map[string]any) error, f func(any) (any, error)) (any, error) {
	var err error
	switch t := v.(type) {
	case map[string]any:
		if err := check(t); err != nil {
			return nil, err
		}
		out := make(map[string]any, len(t))
		for k, el := range t {
			if out[k], err = f(el); err != nil {
				return nil, err
			}
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			if out[i], err = f(el); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// referenceForm is v with every value that is written out in it replaced by
// a fingerprint, which leaves the references.
func referenceForm(salt []byte, v any) (any, error) {
	if _, ok := secretName(v); ok || v == nil {
		return v, nil
	}
	switch v.(type) {
	case map[string]any, []any:
		return mapParts(v, func(map[string]any) error { return nil }, func(el any) (any, error) { return referenceForm(salt, el) })
	}
	return redactValue(salt, v)
}

// fingerprint is the sha256 that Redact gives v. It takes numbers the way
// Redact reads them.
func fingerprint(salt []byte, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var plain any
	if err := decimal.Unmarshal(raw, &plain); err != nil {
		return "", err
	}
	marker, err := redactValue(salt, plain)
	if err != nil {
		return "", err
	}
	return markerSHA(marker), nil
}

func markerSHA(marker any) string {
	m, _ := marker.(map[string]any)
	inner, _ := m[redactedMarkerKey].(map[string]any)
	sha, _ := inner["sha256"].(string)
	return sha
}

// place is an attribute that was read with a value whose fingerprint is sha.
type place struct{ typeName, path, sha string }

// Read remembers what is at each place of state, which the provider has just
// answered a read with, for Restore. The ledger can hold a fingerprint of
// something that the schema does not call sensitive (Hide), and then core
// has one there too.
func (s *Secrets) Read(typeName string, salt []byte, state json.RawMessage) {
	var decoded any
	if decodeNumbers(state, &decoded) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.read == nil {
		s.read = map[place]any{}
	}
	eachLeaf(decoded, "", func(path string, v any) {
		if sha, err := fingerprint(salt, v); err == nil {
			s.read[place{typeName, path, sha}] = v
		}
	})
}

func eachLeaf(v any, path string, visit func(path string, v any)) {
	switch t := v.(type) {
	case map[string]any:
		for k, el := range t {
			eachLeaf(el, attrpath.Join(path, k), visit)
		}
	case []any:
		for i, el := range t {
			eachLeaf(el, attrpath.Join(path, strconv.Itoa(i)), visit)
		}
	case nil:
	default:
		visit(path, v)
	}
}

// Restore is state with the fingerprints of values this has seen, by the
// same salt, replaced by those values. What ubx has just read from the
// provider is redacted by the time it comes back as the prior state of the
// next request, and a fingerprint can't be sent as the value of a string.
//
// In a sensitive attribute that is any value Learn has seen. Elsewhere it is
// only one that was read at the very same place, so that a fingerprint
// someone put where nothing is sensitive does not send the value there.
func (s *Secrets) Restore(source, typeName string, block Block, salt []byte, state json.RawMessage) json.RawMessage {
	if !strings.Contains(string(state), redactedMarkerKey) {
		return state
	}
	var decoded, sensitive any
	if decodeNumbers(state, &decoded) != nil {
		return state
	}
	// With a string in place of each fingerprint, Redact says which of them
	// are in a sensitive attribute.
	marked, err := json.Marshal(replaceMarkers(decoded, "", func(string, any) any { return "x" }))
	if err != nil {
		return state
	}
	marked, err = Redact(source, typeName, block, salt, marked)
	if err != nil || decodeNumbers(marked, &sensitive) != nil {
		return state
	}
	s.mu.Lock()
	restored := replaceMarkers(decoded, "", func(path string, marker any) any {
		sha := markerSHA(marker)
		if v, ok := s.read[place{typeName, path, sha}]; ok {
			return v
		}
		if v, ok := s.byPrint[sha]; ok && markedAt(sensitive, path) {
			return v
		}
		return marker
	})
	s.mu.Unlock()
	raw, err := json.Marshal(restored)
	if err != nil {
		return state
	}
	return raw
}

// replaceMarkers is v with each fingerprint in it replaced by what with says.
func replaceMarkers(v any, path string, with func(path string, marker any) any) any {
	if isRedactedMarker(v) {
		return with(path, v)
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, el := range t {
			out[k] = replaceMarkers(el, attrpath.Join(path, k), with)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = replaceMarkers(el, attrpath.Join(path, strconv.Itoa(i)), with)
		}
		return out
	}
	return v
}

// markedAt reports whether v has a fingerprint at path or at something path
// is in.
func markedAt(v any, path string) bool {
	keys, err := attrpath.Split(path)
	for ; err == nil && len(keys) > 0 && !isRedactedMarker(v); keys = keys[1:] {
		switch t := v.(type) {
		case map[string]any:
			v = t[keys[0]]
		case []any:
			i, err := strconv.Atoi(keys[0])
			if err != nil || i < 0 || i >= len(t) {
				return false
			}
			v = t[i]
		default:
			return false
		}
	}
	return isRedactedMarker(v)
}

// Hide is redacted, a result Redact has been through, without the values of
// declared secrets that are still in it: a provider can put a password into
// a connection string as well, which its schema does not call sensitive. A
// string that holds one becomes a fingerprint. sent is what the plan has. A
// string that is written out there too is in the ledger already, and stays.
// What sent has as a fingerprint becomes one, whatever it is by now.
func (s *Secrets) Hide(salt []byte, redacted, sent json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	var only Secrets
	for _, v := range s.declared {
		only.learn(v)
	}
	s.mu.Unlock()
	if len(only.forms) == 0 && !strings.Contains(string(sent), redactedMarkerKey) {
		return redacted, nil
	}
	var result, plan any
	if err := decodeNumbers(redacted, &result); err != nil {
		return nil, err
	}
	if len(sent) > 0 {
		if err := decodeNumbers(sent, &plan); err != nil {
			return nil, err
		}
	}
	found := false
	var hide func(v, sent any) (any, error)
	hide = func(v, sent any) (any, error) {
		if isRedactedMarker(sent) && v != nil && !isRedactedMarker(v) {
			found = true
			sha, err := fingerprint(salt, v)
			return map[string]any{redactedMarkerKey: map[string]any{"sha256": sha}}, err
		}
		switch t := v.(type) {
		case string:
			if s, ok := sent.(string); ok && s == t || only.clean(t) == t {
				return t, nil
			}
			found = true
			return redactValue(salt, t)
		case map[string]any:
			if isRedactedMarker(t) {
				return t, nil
			}
			was, _ := sent.(map[string]any)
			out := make(map[string]any, len(t))
			for k, el := range t {
				hidden, err := hide(el, was[k])
				if err != nil {
					return nil, err
				}
				out[k] = hidden
			}
			return out, nil
		case []any:
			was, _ := sent.([]any)
			out := make([]any, len(t))
			for i, el := range t {
				var from any
				if i < len(was) {
					from = was[i]
				}
				hidden, err := hide(el, from)
				if err != nil {
					return nil, err
				}
				out[i] = hidden
			}
			return out, nil
		}
		return v, nil
	}
	hidden, err := hide(result, plan)
	if err != nil || !found {
		return redacted, err
	}
	return json.Marshal(hidden)
}
