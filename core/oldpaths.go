package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// How ubx reads the paths of a proposal or an apply record from before
// UBI-357. A key with a dot in it was joined to the others with a dot like
// any other key, so "tags.x.y" is either y in x in tags or "x.y" in tags.
// Every ubx up to then took each dot for a step, wherever the change was
// meant for, so a change of tags["x.y"] could go to another place and be
// recorded as applied.
//
// What was meant follows from what the change was compared with when it was
// planned, which is the state as that ubx folded it: the paths came from a
// walk over it. A reading fits if everything on the way there is in that
// state, and what the change says was there is. If more than one fits, or
// none, nothing in the ledger says which one was meant. Then each place it
// could be has a marker, which is no value, until a later proposal says what
// is there. An adopted drift does.

const (
	// onePathReading is the first schema_version of a proposal whose paths
	// have one reading.
	onePathReading = 3
	// onePathReadingApplied is the same for an apply record.
	onePathReadingApplied = 2
)

// UnsettledMarkerKey is the key of the object that a state has where the
// ledger doesn't say what is there: {"$unsettled": {"path": ..., "proposal":
// ...}} names the change it is because of. No file in a ledger has one, but
// for the before of a change that settles it.
const UnsettledMarkerKey = "$unsettled"

// ErrUnsettled refuses to use what the ledger does not say.
var ErrUnsettled = errors.New("the ledger does not say what is there: an older ubx recorded a change that can be read as one of either of two attributes, because a key has a dot in it. " +
	"To have it record what is there, keep that: `plan` with `reconcile`, or `ubx scan --propose adopt`")

// TwoReadings is one path of a modify that an older ubx recorded, if it can
// be read in more than one way and ubx took it for another attribute than was
// meant, or may have.
type TwoReadings struct {
	Path  string   // as recorded
	Meant []string // the attributes it can mean, or the one that it does
	Took  string   // the attribute that ubx took it for
}

// settledModify is a modify with its paths as attrpath writes them.
type settledModify struct {
	Modification
	twoReadings []TwoReadings
	names       map[string]string // of the paths of an older ubx that are settled
}

// of is what s is for mod, which has the same paths and may have other
// values: a value in clear is hidden where it is shown.
func (s settledModify) of(mod *Modification) settledModify {
	if s.names == nil {
		s.Modification = *mod
		return s
	}
	s.Modification = *mod
	s.Before, s.After = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for old, path := range s.names {
		if raw, ok := mod.Before[old]; ok {
			s.Before[path] = raw
		}
		if raw, ok := mod.After[old]; ok {
			s.After[path] = raw
		}
	}
	return s
}

// unsettled is the paths that nothing in the ledger settles. The modify has
// no value for them.
func (s settledModify) unsettled() (out []TwoReadings) {
	for _, t := range s.twoReadings {
		if len(t.Meant) != 1 {
			out = append(out, t)
		}
	}
	return out
}

// settle reads mod, of p. then is the resource as the ubx that wrote p folded
// it, up to p.
func settle(p *Proposal, mod *Modification, then map[string]any) (settledModify, error) {
	if p.SchemaVersion >= onePathReading {
		return settledModify{Modification: *mod}, nil
	}
	// A revert was planned the other way around: its after is what was
	// recorded.
	recorded, other := mod.Before, mod.After
	if p.Kind == KindDriftRevert {
		recorded, other = mod.After, mod.Before
	}
	out := settledModify{names: map[string]string{}}
	for _, path := range sortedPaths(recorded, other) {
		readings := attrpath.OldReadings(path)
		if len(readings) > 1 {
			var err error
			if readings, err = fitting(readings, then, recorded[path]); err != nil {
				return out, fmt.Errorf("%s: %w", path, err)
			}
		}
		var could []string
		for _, keys := range readings {
			could = append(could, attrpath.Of(keys...))
		}
		if took := attrpath.Of(strings.Split(path, ".")...); len(could) != 1 || could[0] != took {
			out.twoReadings = append(out.twoReadings, TwoReadings{Path: path, Meant: could, Took: took})
		}
		if len(could) == 1 {
			out.names[path] = could[0]
		}
	}
	return out.of(mod), nil
}

// fitting is those of readings that could have come from comparing then with
// something else. was is what the change says then has there, or empty if it
// says that nothing is. If no reading fits, it is all of them.
func fitting(readings [][]string, then map[string]any, was json.RawMessage) ([][]string, error) {
	var there, sameValue [][]string
	var want any
	if len(was) > 0 {
		if err := json.Unmarshal(was, &want); err != nil {
			return nil, err
		}
	}
	for _, keys := range readings {
		if !objectsUpTo(then, keys) {
			continue
		}
		now, has := valueAtKeys(then, keys)
		if has != (len(was) > 0) {
			continue
		}
		there = append(there, keys)
		// A fingerprint and the reference it stands for can't be compared.
		if reflect.DeepEqual(now, want) || holdsMarker(now) || holdsMarker(want) {
			sameValue = append(sameValue, keys)
		}
	}
	switch {
	case len(there) == 0:
		return readings, nil
	case len(there) > 1 && len(sameValue) > 0:
		return sameValue, nil
	}
	return there, nil
}

// objectsUpTo reports whether a comparison of two states goes into what keys
// lead to in v, but for the last.
func objectsUpTo(v map[string]any, keys []string) bool {
	for _, k := range keys[:len(keys)-1] {
		next, ok := v[k].(map[string]any)
		if !ok || isAtomic(next) {
			return false
		}
		v = next
	}
	return true
}

func holdsMarker(v any) bool {
	_, refers := clearParts(v)
	return refers
}

// foldInto makes the change s, of p, to state. p is nil if s has one reading.
func (s settledModify) foldInto(state map[string]any, p *Proposal) error {
	for _, path := range sortedPaths(s.After) {
		keys, err := attrpath.Split(path)
		if err != nil {
			return err
		}
		var v any
		if err := json.Unmarshal(s.After[path], &v); err != nil {
			return fmt.Errorf("bad after[%q]: %w", path, err)
		}
		putAt(state, keys, v)
	}
	for _, path := range sortedPaths(s.Before) {
		if _, stays := s.After[path]; stays {
			continue
		}
		keys, err := attrpath.Split(path)
		if err != nil {
			return err
		}
		removeAt(state, keys)
	}
	for _, t := range s.unsettled() {
		for _, could := range t.Meant {
			keys, err := attrpath.Split(could)
			if err != nil {
				return err
			}
			// In the first thing on the way there that is no object.
			for i := range keys {
				if in, ok := valueAtKeys(state, keys[:i+1]); !ok || i == len(keys)-1 || !goesInto(in) {
					putAt(state, keys[:i+1], unsettledBy(p, t.Path))
					break
				}
			}
		}
	}
	return nil
}

// takesFingerprints is each value that s takes away from had, if it has a
// fingerprint in it, in the objects it was in.
func (s settledModify) takesFingerprints(had map[string]any) (out []map[string]any) {
	for path := range s.Before {
		if _, stays := s.After[path]; stays {
			continue
		}
		keys, err := attrpath.Split(path)
		if err != nil {
			continue
		}
		if v, ok := valueAtKeys(had, keys); ok && holdsFingerprint(v) {
			in := map[string]any{}
			putAt(in, keys, v)
			out = append(out, in)
		}
	}
	return out
}

func holdsFingerprint(v any) bool {
	raw, err := json.Marshal(v)
	return err != nil || strings.Contains(string(raw), RedactedMarkerKey)
}

// UnsettledOnTheWayTo reports whether path would be in something in state that
// the ledger does not say.
func UnsettledOnTheWayTo(state map[string]any, path string) bool {
	keys, err := attrpath.Split(path)
	for i := range keys {
		if in, ok := valueAtKeys(state, keys[:i+1]); err == nil && ok {
			if m, ok := in.(map[string]any); ok && m[UnsettledMarkerKey] != nil {
				return true
			}
		}
	}
	return false
}

// HoldsUnsettled reports whether raw, a value from a state, has something in
// it that the ledger does not say (UnsettledMarkerKey).
func HoldsUnsettled(raw json.RawMessage) bool {
	if !strings.Contains(string(raw), UnsettledMarkerKey) {
		return false
	}
	v, _ := decodeAny(raw)
	found := false
	eachValue(v, "", func(_ string, v any) bool {
		if m, ok := v.(map[string]any); ok {
			_, has := m[UnsettledMarkerKey]
			found = found || has
		}
		return !found
	})
	return found
}

func goesInto(v any) bool {
	m, ok := v.(map[string]any)
	return ok && !isAtomic(m)
}

func unsettledBy(p *Proposal, path string) map[string]any {
	return map[string]any{UnsettledMarkerKey: map[string]any{"path": path, "proposal": p.ID}}
}

// foldAsThen is what every ubx up to UBI-357 made of mod: it took each dot
// for a step, and it kept what a change took away.
func foldAsThen(then map[string]any, p *Proposal, mod *Modification) error {
	for _, path := range sortedPaths(mod.After) {
		keys := strings.Split(path, ".")
		if p.SchemaVersion >= onePathReading {
			var err error
			if keys, err = attrpath.Split(path); err != nil {
				return err
			}
		}
		var v any
		if err := json.Unmarshal(mod.After[path], &v); err != nil {
			return fmt.Errorf("bad after[%q]: %w", path, err)
		}
		putAt(then, keys, v)
	}
	return nil
}

// foldsAsThen reports whether foldAsThen makes the same of s as foldInto.
func (s settledModify) foldsAsThen() bool {
	for path := range s.Before {
		if _, stays := s.After[path]; !stays {
			return false
		}
	}
	return len(s.twoReadings) == 0
}

// secretsSentBy is what ra, an entry of rec, set from declared secrets. sent
// is what the proposal sets, by path: a whole config at "", or an after. A
// secret in a record of an older ubx is left out if sent has two of them at
// what the record calls by one path.
func secretsSentBy(rec *ApplyRecord, ra *ResourceApply, sent map[string]json.RawMessage) (map[string]SecretUse, error) {
	if rec.SchemaVersion >= onePathReadingApplied || len(ra.Secrets) == 0 {
		return ra.Secrets, nil
	}
	at := map[string]map[string]any{} // by the path an older ubx had for it
	for path, raw := range sent {
		if !strings.Contains(string(raw), SecretMarkerKey) {
			continue
		}
		v, err := decodeAny(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		eachValue(v, path, func(path string, v any) bool {
			names := map[string]bool{}
			if collectSecretNames(v, names); len(names) == 0 {
				return false
			}
			keys, _ := attrpath.Split(path)
			old := attrpath.Old(keys)
			if at[old] == nil {
				at[old] = map[string]any{}
			}
			at[old][path] = v
			return true
		})
	}
	out := map[string]SecretUse{}
	for old, use := range ra.Secrets {
		could := slices.Collect(maps.Keys(at[old]))
		if len(could) > 1 {
			could = slices.DeleteFunc(could, func(path string) bool {
				raw, err := json.Marshal(at[old][path])
				return err != nil || !sameJSON(raw, use.Reference)
			})
		}
		if len(could) == 1 {
			out[could[0]] = use
		}
	}
	return out, nil
}

// refsAsNow is refs, which a proposal has by path, by the paths that recorded
// has. A path of an older ubx that recorded has two of, or none, is kept.
func refsAsNow(p *Proposal, refs map[string]json.RawMessage, recorded map[string]SecretUse) map[string]json.RawMessage {
	if p.SchemaVersion >= onePathReading || len(refs) == 0 {
		return refs
	}
	at := map[string][]string{}
	for path := range recorded {
		keys, _ := attrpath.Split(path)
		at[attrpath.Old(keys)] = append(at[attrpath.Old(keys)], path)
	}
	out := make(map[string]json.RawMessage, len(refs))
	for old, ref := range refs {
		if len(at[old]) == 1 {
			old = at[old][0]
		}
		out[old] = ref
	}
	return out
}

// SecretsSent is what ra, an entry of r for a modify with this after, set from
// declared secrets.
func (r *ApplyRecord) SecretsSent(ra *ResourceApply, after map[string]json.RawMessage) (map[string]SecretUse, error) {
	return secretsSentBy(r, ra, after)
}

// AsMeant is p, which VerifyPlan has nothing against, with the paths of its
// modifies as attrpath writes them. It is p itself unless an older ubx planned
// it. Its hash is not p's.
func (l *Ledger) AsMeant(p *Proposal) (*Proposal, error) {
	if p.SchemaVersion >= onePathReading {
		return p, nil
	}
	chain, err := l.chainUpTo(p.Parent)
	if err != nil {
		return nil, err
	}
	out := *p
	out.Delta.Modifies = slices.Clone(p.Delta.Modifies)
	for i := range out.Delta.Modifies {
		mod := &out.Delta.Modifies[i]
		fold, err := l.foldStateOverChain(chain, mod.Target)
		if err != nil {
			return nil, err
		}
		settled, err := fold.settle(p, mod)
		if err != nil {
			return nil, err
		}
		settled.BeforeSecrets = refsAsNow(p, mod.BeforeSecrets, fold.Secrets)
		settled.UnchangedSecrets = refsAsNow(p, mod.UnchangedSecrets, fold.Secrets)
		*mod = settled.Modification
	}
	return &out, nil
}

// settle reads mod, of p, which was planned on what r folds.
func (r foldResult) settle(p *Proposal, mod *Modification) (settledModify, error) {
	then := r.then
	if then == nil && r.Found {
		if err := json.Unmarshal(r.State, &then); err != nil {
			return settledModify{}, err
		}
	}
	return settle(p, mod, then)
}

// Misplaced is a change that an older ubx recorded as applied although it, or
// one attribute of it, went to another place than it was meant for (UBI-357).
type Misplaced struct {
	Proposal string
	Address  Address
	At       string // when it was recorded as applied
	Removed  bool   // it was to take the attribute away
	TwoReadings
}

// MisplacedChanges is every such change in the ledger, or in the proposals with
// these ids, oldest first. If Meant
// has more than one attribute then the ledger doesn't say which was meant, and
// the change went to the right place if it was the one that ubx took it for.
//
// It is about what ubx sent, and reads the ledger only. What is there now may
// have been put right since.
func (l *Ledger) MisplacedChanges(ids ...string) ([]Misplaced, error) {
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("misplaced changes: %w", err)
	}
	var out []Misplaced
	folds := map[Address]foldResult{}
	for _, p := range chain {
		if p.SchemaVersion >= onePathReading || p.Kind != KindChange && p.Kind != KindDriftRevert || len(ids) > 0 && !slices.Contains(ids, p.ID) {
			continue
		}
		for i := range p.Delta.Modifies {
			mod := &p.Delta.Modifies[i]
			if !slices.ContainsFunc(mod.paths(), func(path string) bool { return strings.Count(path, ".") > 1 }) {
				continue
			}
			at, sent, err := l.appliedByOlder(p.ID, mod.Target)
			if err != nil {
				return nil, fmt.Errorf("misplaced changes: %w", err)
			}
			if !sent {
				continue
			}
			fold, ok := folds[mod.Target]
			if !ok {
				if fold, err = l.foldStateOverChain(chain, mod.Target); err != nil {
					return nil, fmt.Errorf("misplaced changes: %w", err)
				}
				folds[mod.Target] = fold
			}
			for _, two := range fold.Modifies[p.ID].twoReadings {
				_, stays := mod.After[two.Path]
				out = append(out, Misplaced{Proposal: p.ID, Address: mod.Target, At: at, Removed: !stays, TwoReadings: two})
			}
		}
	}
	return out, nil
}

// appliedByOlder reports whether an ubx from before UBI-357 made the last
// attempt at proposalID's change of addr, and recorded it as applied.
func (l *Ledger) appliedByOlder(proposalID string, addr Address) (at string, applied bool, err error) {
	attempts, err := l.applyAttempts(proposalID)
	if err != nil {
		return "", false, err
	}
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if state, ok := ra.LastState(); ok && ra.Address == addr {
				applied = state == ResourceApplied && a.SchemaVersion < onePathReadingApplied
				at = ra.Transitions[len(ra.Transitions)-1].At
			}
		}
	}
	return at, applied, nil
}
