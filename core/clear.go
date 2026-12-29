package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// Values recorded in clear (UBI-355). A ledger can hold the value of a
// sensitive attribute: one that somebody typed into a plan, or one that an
// older ubx did not know to be sensitive. The ledger is append-only, so it
// stays in the files. Everything that reads the ledger gets a fingerprint in
// its place, the same one that a read of the resource has.
//
// What is sensitive is for a provider's schema to say, and most readers of a
// ledger have none. So a caller that has one says it to LearnSensitive. If
// the ledger holds such a value, the names of the type's sensitive attributes
// are kept beside it, and from then on every Ledger opened on it knows them.

// RecordedInClear is one sensitive attribute whose value the ledger's files
// hold.
type RecordedInClear struct {
	Address  Address
	Path     string // with a list element's index or a map's key as a segment
	Proposal string // the first that has it, itself or in its apply records
}

// clearPlaces is what a Ledger, and every view of it, knows of the sensitive
// attributes of the types whose values it holds in clear.
type clearPlaces struct {
	mu      sync.Mutex
	loaded  bool
	types   map[string][]string // by resource type, as provider.Sensitivity.Places gives them
	learned map[string]bool     // what LearnSensitive has looked for
	salt    []byte
	unsaved []byte // SaltToLook's, if the store has none
	newer   string // a field in clearPlacesFile that this ubx does not know, or ""
}

// clearPlacesFile is what is kept beside the ledger. It has names only.
type clearPlacesFile struct {
	Comment string              `json:"comment"`
	Types   map[string][]string `json:"types"`
}

// ErrClearPlacesNewerFormat means that a clearPlacesFile has something that this
// ubx does not know, and was not written for that.
var ErrClearPlacesNewerFormat = errors.New("it was made by a newer ubx")

const clearPlacesComment = "This ledger holds values of sensitive attributes in clear. ubx hides them wherever it shows the ledger, by this list of the attributes of each type. They have to be rotated. Keep this file with the ledger."

func (l *Ledger) loadClearPlaces() error {
	if l.clear.loaded {
		return nil
	}
	raw, found, err := l.store.ReadSensitivePlaces(context.Background())
	if err != nil {
		return fmt.Errorf("read which sensitive attributes this ledger holds in clear: %w", err)
	}
	var f clearPlacesFile
	if found {
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("the list of the sensitive attributes this ledger holds in clear (.ubx/sensitive.json) can't be read, so nothing is shown: %w. Restore it from version control, or delete it and run `ubx scan` on the stack", err)
		}
	}
	l.clear.newer, _ = unknownField(raw, new(clearPlacesFile))
	l.clear.types, l.clear.loaded = f.Types, true
	if l.clear.types == nil {
		l.clear.types = map[string][]string{}
	}
	return nil
}

// places is the known places of a type, and the salt to fingerprint with.
func (l *Ledger) places(typeName string) (places [][]string, salt []byte, err error) {
	if l.clear == nil {
		return nil, nil, nil
	}
	l.clear.mu.Lock()
	defer l.clear.mu.Unlock()
	if err := l.loadClearPlaces(); err != nil {
		return nil, nil, err
	}
	known := l.clear.types[typeName]
	if len(known) == 0 {
		return nil, nil, nil
	}
	if l.clear.salt == nil {
		// Never made here: only a read of the resource needs one.
		if l.clear.salt, _, err = l.store.ReadSalt(context.Background()); err != nil {
			return nil, nil, fmt.Errorf("read ledger salt: %w", err)
		}
	}
	return splitPlaces(known), l.clear.salt, nil
}

func splitPlaces(places []string) [][]string {
	out := make([][]string, len(places))
	for i, p := range places {
		out[i] = strings.Split(p, ".")
	}
	return out
}

// SensitivePlacer is an optional StateReader capability: it says which
// attributes of a resource type are sensitive, by dot-path, with * for the
// key of a map. ok is false if it can't say.
type SensitivePlacer interface {
	SensitivePlaces(resourceSchema any, typeName string) (places []string, ok bool)
}

// LearnSensitive says which attributes of each resource type are sensitive,
// as SensitivePlacer does. If the ledger holds the value of one of them,
// every reader of this ledger gets a fingerprint in its place from now on. A
// ledger that holds none is not written to.
//
// Nor is a list that a newer ubx wrote with a field that this one does not know
// (ErrClearPlacesNewerFormat). Writing it without the field could show what that
// ubx hides, and what the field means for the rest of the list is not known here.
func (l *Ledger) LearnSensitive(byType map[string][]string) error {
	if l == nil || l.clear == nil {
		return nil
	}
	asked := map[string][][]string{}
	l.clear.mu.Lock()
	for t, places := range byType {
		key := t + "\x00" + strings.Join(places, "\x00")
		if len(places) > 0 && !l.clear.learned[key] {
			if l.clear.learned == nil {
				l.clear.learned = map[string]bool{}
			}
			l.clear.learned[key] = true
			asked[t] = splitPlaces(places)
		}
	}
	l.clear.mu.Unlock()
	if len(asked) == 0 {
		return nil
	}
	found, err := l.findClear(func(typeName string) [][]string { return asked[typeName] })
	if err != nil || len(found) == 0 {
		return err
	}
	l.clear.mu.Lock()
	defer l.clear.mu.Unlock()
	if err := l.loadClearPlaces(); err != nil {
		return err
	}
	changed := false
	for _, f := range found {
		all := slices.Clone(l.clear.types[f.Address.Type])
		for _, p := range byType[f.Address.Type] {
			if !slices.Contains(all, p) {
				all, changed = append(all, p), true
			}
		}
		sort.Strings(all)
		l.clear.types[f.Address.Type] = all
	}
	if !changed {
		return nil
	}
	if l.clear.newer != "" {
		return fmt.Errorf("this ledger holds values of sensitive attributes in clear (%s), and the list that hides them has to be written, but was not: %w. .ubx/sensitive.json has the field %s, which this ubx does not know and would leave out, and then values that the newer one hides could be shown. Upgrade ubx and run the command again",
			found[0].Address, ErrClearPlacesNewerFormat, l.clear.newer)
	}
	raw, err := json.MarshalIndent(clearPlacesFile{Comment: clearPlacesComment, Types: l.clear.types}, "", "  ")
	if err != nil {
		return err
	}
	if err := l.store.WriteSensitivePlaces(context.Background(), append(raw, '\n')); err != nil {
		return fmt.Errorf("this ledger holds the value of a sensitive attribute in clear (%s: %s), and the list that hides it can't be written: %w", found[0].Address, found[0].Path, err)
	}
	return nil
}

// HideSensitive is LearnSensitive for this Ledger alone: nothing is written.
// It is for a ledger that is another stack's.
func (l *Ledger) HideSensitive(typeName string, places []string) error {
	if l.clear == nil || len(places) == 0 {
		return nil
	}
	l.clear.mu.Lock()
	defer l.clear.mu.Unlock()
	if err := l.loadClearPlaces(); err != nil {
		return err
	}
	l.clear.types[typeName] = append(slices.Clone(l.clear.types[typeName]), places...)
	return nil
}

// ResourceTypes lists the types of the resources that the ledger has a
// create or an adoption for.
func (l *Ledger) ResourceTypes() ([]string, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, err
	}
	var types []string
	for _, p := range chain {
		for _, raw := range p.Delta.Creates {
			if addr, ok := createNodeAddress(raw); ok {
				types = append(types, addr.Type)
			}
		}
	}
	slices.Sort(types)
	return slices.Compact(types), nil
}

// RecordedInClear lists the sensitive attributes whose values the ledger's
// files hold, as far as LearnSensitive has been told, now or by an earlier
// use of this ledger. They have to be rotated.
func (l *Ledger) RecordedInClear() ([]RecordedInClear, error) {
	if l.clear == nil {
		return nil, nil
	}
	l.clear.mu.Lock()
	err := l.loadClearPlaces()
	known := make(map[string][][]string, len(l.clear.types))
	for t, p := range l.clear.types {
		known[t] = splitPlaces(p)
	}
	l.clear.mu.Unlock()
	if err != nil || len(known) == 0 {
		return nil, err
	}
	return l.findClear(func(typeName string) [][]string { return known[typeName] })
}

// findClear walks what the files hold.
func (l *Ledger) findClear(placesOf func(typeName string) [][]string) ([]RecordedInClear, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, err
	}
	var found []RecordedInClear
	seen := map[string]bool{}
	for _, p := range chain {
		p = p.InFiles()
		note := func(addr Address, path string) {
			if key := addr.String() + "\x00" + path; !seen[key] {
				seen[key] = true
				found = append(found, RecordedInClear{Address: addr, Path: path, Proposal: p.ID})
			}
		}
		look := func(addr Address) maskFunc {
			return func(places [][]string, path string, v any) (any, bool, error) {
				return maskValue(places, path, v, nil, func(at string, _ any) { note(addr, at) })
			}
		}
		if _, _, err := maskDelta(p, placesOf, look); err != nil {
			return nil, err
		}
		attempts, err := l.applyAttempts(p.ID)
		if err != nil {
			return nil, err
		}
		for _, a := range attempts {
			for _, ra := range a.Resources {
				if places := placesOf(ra.Address.Type); len(places) > 0 {
					if _, _, err := maskRaw(ra.ProviderResult, places, look(ra.Address)); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return found, nil
}

// InFiles is p as the ledger's files have it, for what checks it or applies
// it. Never show it.
func (p *Proposal) InFiles() *Proposal {
	if p.unmasked != nil {
		return p.unmasked
	}
	return p
}

// Masked reports whether p is not what the ledger's files hold, since they
// have the value of a sensitive attribute in clear.
func (p *Proposal) Masked() bool { return p.unmasked != nil }

// mask is p with a fingerprint for each value it has in clear.
func (l *Ledger) mask(p *Proposal) (*Proposal, error) {
	p = p.InFiles()
	delta, changed, err := l.maskProposal(p, nil)
	if err != nil || !changed {
		return p, err
	}
	out := *p
	out.Delta, out.unmasked = delta, p
	return &out, nil
}

type clearVisit func(addr Address, path string, v any)

func (l *Ledger) maskProposal(p *Proposal, visit clearVisit) (Delta, bool, error) {
	var failed error
	var salt []byte
	placesOf := func(typeName string) [][]string {
		places, s, err := l.places(typeName)
		if err != nil {
			failed = err
		}
		if s != nil {
			salt = s
		}
		return places
	}
	delta, changed, err := maskDelta(p, placesOf, func(addr Address) maskFunc {
		return func(places [][]string, path string, v any) (any, bool, error) {
			return maskValue(places, path, v, salt, func(at string, v any) {
				if visit != nil {
					visit(addr, at, v)
				}
			})
		}
	})
	return delta, changed, errors.Join(failed, err)
}

// maskState is a state of the type with a fingerprint for each clear value.
func (l *Ledger) maskState(typeName string, state json.RawMessage) (json.RawMessage, error) {
	places, salt, err := l.places(typeName)
	if err != nil || len(places) == 0 {
		return state, err
	}
	out, _, err := maskRaw(state, places, func(places [][]string, path string, v any) (any, bool, error) {
		return maskValue(places, path, v, salt, nil)
	})
	return out, err
}

// maskAttempts is what ApplyAttempts and ReadApply return. A provider's error
// can quote what it was sent, so the values go from the texts as well.
func (l *Ledger) maskAttempts(records []*ApplyRecord) ([]*ApplyRecord, error) {
	out := slices.Clone(records)
	for i, rec := range records {
		var quoted map[Address][]string
		copied := false
		for j, ra := range rec.Resources {
			places, salt, err := l.places(ra.Address.Type)
			if err != nil {
				return nil, err
			}
			if len(places) == 0 {
				continue
			}
			if quoted == nil {
				if quoted, err = l.clearTexts(rec); err != nil {
					return nil, err
				}
			}
			masked := *ra
			result, changed, err := maskRaw(ra.ProviderResult, places, func(places [][]string, path string, v any) (any, bool, error) {
				return maskValue(places, path, v, salt, nil)
			})
			if err != nil {
				return nil, err
			}
			masked.ProviderResult = result
			clean := func(s *string) {
				for _, v := range quoted[ra.Address] {
					if strings.Contains(*s, v) {
						*s, changed = strings.ReplaceAll(*s, v, "(sensitive value)"), true
					}
				}
			}
			masked.Errors, masked.Transitions, masked.Reconciliation = slices.Clone(ra.Errors), slices.Clone(ra.Transitions), slices.Clone(ra.Reconciliation)
			for k := range masked.Errors {
				clean(&masked.Errors[k].Message)
			}
			for k := range masked.Transitions {
				clean(&masked.Transitions[k].Detail)
			}
			for k := range masked.Reconciliation {
				clean(&masked.Reconciliation[k].Detail)
			}
			if !changed {
				continue
			}
			if !copied {
				r := *rec
				r.Resources = slices.Clone(rec.Resources)
				out[i], copied = &r, true
			}
			out[i].Resources[j] = &masked
		}
	}
	return out, nil
}

// clearTexts is the clear values that rec's proposal and rec itself have, by
// resource, in the forms an error could quote them in. One that is so short
// that it could be part of any word is left out.
func (l *Ledger) clearTexts(rec *ApplyRecord) (map[Address][]string, error) {
	out := map[Address][]string{}
	add := func(addr Address, _ string, v any) {
		eachValue(v, "", func(_ string, el any) bool {
			if s, ok := el.(string); ok && len(s) >= 4 {
				inJSON, _ := json.Marshal(s)
				out[addr] = append(out[addr], s, string(inJSON[1:len(inJSON)-1]))
			}
			return true
		})
	}
	p, _, err := l.readUnverified(rec.Proposal)
	switch {
	case errors.Is(err, ErrProposalNotFound):
	case err != nil:
		return nil, err
	default:
		if _, _, err := l.maskProposal(p, add); err != nil {
			return nil, err
		}
	}
	for _, ra := range rec.Resources {
		places, _, err := l.places(ra.Address.Type)
		if err != nil {
			return nil, err
		}
		if _, _, err := maskRaw(ra.ProviderResult, places, func(places [][]string, path string, v any) (any, bool, error) {
			return maskValue(places, path, v, nil, func(at string, v any) { add(ra.Address, at, v) })
		}); err != nil {
			return nil, err
		}
	}
	// Longest first, so a value that holds another goes whole.
	for _, texts := range out {
		sort.Slice(texts, func(i, j int) bool { return len(texts[i]) > len(texts[j]) })
	}
	return out, nil
}

// maskFunc is v, which is at path in a resource, without its clear values.
// places are what is sensitive in v.
type maskFunc func(places [][]string, path string, v any) (any, bool, error)

// maskDelta is p's delta with what maskOf returns for each resource in the
// place of its config, state or changed values. p stays as it is.
func maskDelta(p *Proposal, placesOf func(typeName string) [][]string, maskOf func(Address) maskFunc) (Delta, bool, error) {
	under := placesUnder
	if p.SchemaVersion < onePathReading {
		under = placesUnderOld
	}
	d := &p.Delta
	out, changed := *d, false
	for i, raw := range d.Creates {
		addr, ok := createNodeAddress(raw)
		if !ok {
			continue
		}
		places := placesOf(addr.Type)
		if len(places) == 0 {
			continue
		}
		var node map[string]json.RawMessage
		if err := json.Unmarshal(raw, &node); err != nil {
			continue // as every fold does
		}
		nodeChanged := false
		for _, key := range []string{"config", "state"} {
			masked, did, err := maskRaw(node[key], places, maskOf(addr))
			if err != nil {
				return out, false, err
			}
			if did {
				node[key], nodeChanged = masked, true
			}
		}
		if !nodeChanged {
			continue
		}
		b, err := json.Marshal(node)
		if err != nil {
			return out, false, err
		}
		out.Creates = slices.Clone(out.Creates)
		out.Creates[i], changed = b, true
	}
	for i := range d.Modifies {
		m := d.Modifies[i]
		places := placesOf(m.Target.Type)
		if len(places) == 0 {
			continue
		}
		modChanged := false
		for _, side := range []*map[string]json.RawMessage{&m.Before, &m.After} {
			masked := make(map[string]json.RawMessage, len(*side))
			sideChanged := false
			for path, raw := range *side {
				masked[path] = raw
				in := under(places, path)
				if len(in) == 0 || len(raw) == 0 {
					continue
				}
				v, err := decodeAny(raw)
				if err != nil {
					return out, false, fmt.Errorf("%s: %s: %w", m.Target, path, err)
				}
				after, did, err := maskOf(m.Target)(in, path, v)
				if err != nil {
					return out, false, err
				}
				if did {
					if masked[path], err = json.Marshal(after); err != nil {
						return out, false, err
					}
					sideChanged = true
				}
			}
			if sideChanged {
				*side, modChanged = masked, true
			}
		}
		if modChanged {
			out.Modifies = slices.Clone(out.Modifies)
			out.Modifies[i], changed = m, true
		}
	}
	for i := range d.Destroys {
		e := d.Destroys[i]
		places := placesOf(e.Address.Type)
		if len(places) == 0 {
			continue
		}
		masked, did, err := maskRaw(e.State, places, maskOf(e.Address))
		if err != nil {
			return out, false, err
		}
		if did {
			e.State = masked
			out.Destroys = slices.Clone(out.Destroys)
			out.Destroys[i], changed = e, true
		}
	}
	return out, changed, nil
}

func maskRaw(raw json.RawMessage, places [][]string, mask maskFunc) (json.RawMessage, bool, error) {
	if len(raw) == 0 || len(places) == 0 {
		return raw, false, nil
	}
	v, err := decodeAny(raw)
	if err != nil {
		return nil, false, err
	}
	out, changed, err := mask(places, "", v)
	if err != nil || !changed {
		return raw, false, err
	}
	b, err := json.Marshal(out)
	return b, true, err
}

func decodeAny(raw json.RawMessage) (v any, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return v, dec.Decode(&v)
}

// maskValue is v, which is at path, with a fingerprint for each clear value
// at one of places, which are relative to v. visit is told of each.
func maskValue(places [][]string, path string, v any, salt []byte, visit func(path string, v any)) (any, bool, error) {
	if len(places) == 0 || v == nil {
		return v, false, nil
	}
	if slices.ContainsFunc(places, func(p []string) bool { return len(p) == 0 }) {
		clear, refers := clearParts(v)
		if !clear {
			return v, false, nil
		}
		if refers {
			// A list or a map with a reference in it: the reference stays.
			return maskParts(v, path, salt, visit)
		}
		if visit != nil {
			visit(path, v)
		}
		marker, err := hiddenAs(salt, v)
		return marker, true, err
	}
	changed := false
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, el := range t {
			var in [][]string
			for _, p := range places {
				if p[0] == k || p[0] == "*" {
					in = append(in, p[1:])
				}
			}
			masked, did, err := maskValue(in, attrpath.Join(path, k), el, salt, visit)
			if err != nil {
				return nil, false, err
			}
			out[k], changed = masked, changed || did
		}
		return out, changed, nil
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			masked, did, err := maskValue(places, attrpath.Join(path, strconv.Itoa(i)), el, salt, visit)
			if err != nil {
				return nil, false, err
			}
			out[i], changed = masked, changed || did
		}
		return out, changed, nil
	}
	return v, false, nil
}

func maskParts(v any, path string, salt []byte, visit func(path string, v any)) (any, bool, error) {
	changed := false
	part := func(at string, el any) (any, error) {
		clear, refers := clearParts(el)
		if !clear {
			return el, nil
		}
		changed = true
		if refers {
			out, _, err := maskParts(el, at, salt, visit)
			return out, err
		}
		if visit != nil {
			visit(at, el)
		}
		return hiddenAs(salt, el)
	}
	var err error
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, el := range t {
			if out[k], err = part(attrpath.Join(path, k), el); err != nil {
				return nil, false, err
			}
		}
		return out, changed, nil
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			if out[i], err = part(attrpath.Join(path, strconv.Itoa(i)), el); err != nil {
				return nil, false, err
			}
		}
		return out, changed, nil
	}
	return v, false, nil
}

// hiddenAs is what stands for a clear value v. In a copy of the ledger that
// has no salt it says nothing of v: without one a hash of a password can be
// guessed from.
func hiddenAs(salt []byte, v any) (any, error) {
	if len(salt) == 0 {
		return redactedAs(strings.Repeat("0", 64)), nil
	}
	return fingerprintOf(salt, v)
}

// clearParts says whether v has a value of its own in it, and whether it has
// something that stands for one: a fingerprint, or a marker for a secret or
// for another resource's attribute.
func clearParts(v any) (clear, refers bool) {
	switch t := v.(type) {
	case nil:
		return false, false
	case map[string]any:
		if len(t) == 1 {
			for k := range t {
				if slices.Contains(markersInState, k) {
					return false, true
				}
			}
		}
		for _, el := range t {
			c, r := clearParts(el)
			clear, refers = clear || c, refers || r
		}
		return clear, refers
	case []any:
		for _, el := range t {
			c, r := clearParts(el)
			clear, refers = clear || c, refers || r
		}
		return clear, refers
	}
	return true, false
}

// markersInState are the keys of the objects that stand for a value.
var markersInState = []string{RedactedMarkerKey, SecretMarkerKey, UnsettledMarkerKey, "$computed", "$ephemeral"}

// placesUnder is what is sensitive in the value at path, relative to it.
func placesUnder(places [][]string, path string) [][]string {
	keys, err := attrpath.Split(path)
	if err != nil {
		return [][]string{{}} // nobody can say, so all of it is hidden
	}
	return placesUnderKeys(places, keys)
}

// placesUnderOld is placesUnder for a path of an older ubx. Every way to read
// it counts: what may be sensitive is hidden.
func placesUnderOld(places [][]string, path string) [][]string {
	var out [][]string
	for _, keys := range attrpath.OldReadings(path) {
		out = append(out, placesUnderKeys(places, keys)...)
	}
	return out
}

func placesUnderKeys(places [][]string, keys []string) [][]string {
	for _, k := range keys {
		var in [][]string
		for _, p := range places {
			if p[0] == k || p[0] == "*" {
				in = append(in, p[1:])
			}
		}
		if in == nil && isIndex(k) {
			in = places // a list's index
		}
		if slices.ContainsFunc(in, func(p []string) bool { return len(p) == 0 }) {
			return [][]string{{}}
		}
		places = in
	}
	return places
}
