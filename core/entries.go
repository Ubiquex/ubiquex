package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ErrTwoEntries refuses a proposal with more than one entry for an address.
var ErrTwoEntries = errors.New("a proposal may hold one entry per address")

// ErrAmbiguousKeys refuses a proposal whose JSON gives one field twice.
var ErrAmbiguousKeys = errors.New("two keys name one field, and only one of them would count")

// ErrMisspelledKey refuses a create with a key that is one of its fields in
// another case, such as "Config".
var ErrMisspelledKey = errors.New("a key has to be spelled as the field is, or not everything that reads the ledger finds it")

// CheckEntries refuses p if a delta does not say one thing about each
// address (UBI-348). No verb makes such a proposal, but a file can be
// written by hand:
//
//   - Two entries for one address, in any of creates, modifies and
//     destroys. The executor keeps the last and drops the other.
//   - A create with two keys that differ only in case, such as "config"
//     and "Config". A decode ignores case and keeps the last.
//   - A create with one such key in the wrong case. The executor would
//     create the resource, and the fold, which does not ignore case, would
//     never find it (UBI-353).
//
// Only a create can still hold two such keys by the time p is a Proposal.
// DecodeProposal checks the rest of the JSON.
func (p *Proposal) CheckEntries() error {
	seen := map[string]string{}
	entry := func(verb string, addr Address) error {
		key := addr.String() // what the executor keeps entries by
		if other, ok := seen[key]; ok {
			return fmt.Errorf("it has two entries for %s, one that %s it and one that %s it: %w", addr, other, verb, ErrTwoEntries)
		}
		seen[key] = verb
		return nil
	}
	for i, raw := range p.Delta.Creates {
		if err := checkKeys(raw, reflect.TypeFor[createEntry](), fmt.Sprintf("delta.creates[%d]", i), true); err != nil {
			return err
		}
		addr, err := createdAddress(raw)
		if err != nil {
			return err
		}
		if err := entry("creates", addr); err != nil {
			return err
		}
	}
	for _, m := range p.Delta.Modifies {
		if err := entry("modifies", m.Target); err != nil {
			return err
		}
	}
	for _, d := range p.Delta.Destroys {
		if err := entry("destroys", d.Address); err != nil {
			return err
		}
	}
	return nil
}

// ErrProposalNewerFormat means that a proposal in a file has something that
// this ubx does not know.
var ErrProposalNewerFormat = errors.New("this proposal was made by a newer ubx")

// DecodeProposal decodes a proposal someone wrote to a file. It refuses one
// that gives any of a proposal's own fields twice, in the same case or
// not, because the decode would keep the last without a word (UBI-348).
//
// The keys of a value are the resource's and not a proposal's, so they are
// left alone: a config, a state, a lookup, or the attribute paths of a
// modify. Tags named "Env" and "env" are two tags.
//
// It refuses a field that this ubx does not know, as reading the ledger does
// (ADR 0009). The decode drops one without a word, and what is recorded then
// is not what the file says and somebody approved (UBI-381). A create stays as
// it was written, so nothing in one is dropped.
func DecodeProposal(data []byte) (*Proposal, error) {
	var p Proposal
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if field, ok := unknownLedgerField(data); ok {
		return nil, fmt.Errorf("%w: it has the field %s, which this ubx does not know and would leave out, so what it records would not be what was approved. "+
			"Nothing was recorded or applied. Upgrade ubx and run the command again. If the file was written by hand, look at how the field is spelled", ErrProposalNewerFormat, field)
	}
	if err := checkKeys(data, reflect.TypeFor[Proposal](), "", false); err != nil {
		return nil, err
	}
	return &p, nil
}

// createEntry has every field an element of delta.creates can carry, for a
// change and for an adoption. Only its shape is used.
type createEntry struct {
	Stack     string          `json:"stack"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Provider  *ProviderRef    `json:"provider"`
	Config    json.RawMessage `json:"config"`
	State     json.RawMessage `json:"state"`
	DependsOn []string        `json:"depends_on"`
	Sources   []IntentSource  `json:"sources"`
}

// createdAddress is the address of a create, decoded as the executor
// decodes it, so it is the one that would be created.
func createdAddress(raw json.RawMessage) (Address, error) {
	var create struct {
		Stack string `json:"stack"`
		Type  string `json:"type"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(raw, &create); err != nil {
		return Address{}, fmt.Errorf("decode create: %w", err)
	}
	return Address(create), nil
}

// checkKeys refuses raw if an object in it that decodes into a struct has
// two keys for one field, or, if exact is set, a key for a field in another
// case than the field's own. at says where raw is. It follows t, so it stops
// at a field t does not type further. raw has to be valid JSON; anything in
// it that is not the shape t has is left for the decode to refuse.
func checkKeys(raw json.RawMessage, t reflect.Type, at string, exact bool) error {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == reflect.TypeFor[json.RawMessage]():
		return nil
	case t.Kind() == reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return nil
		}
		for i, item := range items {
			if err := checkKeys(item, t.Elem(), fmt.Sprintf("%s[%d]", at, i), exact); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Struct:
		dec := json.NewDecoder(bytes.NewReader(raw))
		if open, err := dec.Token(); err != nil || open != json.Delim('{') {
			return nil
		}
		var keys []string
		var misspelled error // said last, so that two keys for one field are refused as that
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return err
			}
			key := tok.(string)
			where := "it has"
			if at != "" {
				where = at + " has"
			}
			for _, other := range keys {
				if strings.EqualFold(other, key) {
					return fmt.Errorf("%s both %q and %q: %w", where, other, key, ErrAmbiguousKeys)
				}
			}
			keys = append(keys, key)
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return err
			}
			name, field, ok := fieldFor(t, key)
			if !ok {
				continue
			}
			if exact && key != name && misspelled == nil {
				misspelled = fmt.Errorf("%s %q, which has to be %q: %w", where, key, name, ErrMisspelledKey)
			}
			if err := checkKeys(value, field, strings.TrimPrefix(at+"."+key, "."), exact); err != nil {
				return err
			}
		}
		return misspelled
	}
	return nil
}

// fieldFor is the name and the type of the field of t that a decode puts
// key in.
func fieldFor(t reflect.Type, key string) (string, reflect.Type, bool) {
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if strings.EqualFold(name, key) {
			return name, t.Field(i).Type, true
		}
	}
	return "", nil, false
}
