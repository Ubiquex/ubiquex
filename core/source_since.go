package core

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// sourceUse is one thing that a proposal needs of another resource: what is at
// attr of source, for path of resource, or only that source is there.
type sourceUse struct {
	resource, source Address
	path, attr       string // "" for a depends_on
}

func (u sourceUse) from() string { return u.source.String() + "." + u.attr }

func (u sourceUse) says(what string) string {
	if u.attr == "" {
		return fmt.Sprintf("it depends on %s, and %s", u.source, what)
	}
	return fmt.Sprintf("%s comes from %s.%s, and %s", u.path, u.source, u.attr, what)
}

// usesInside is what p's own entries need of each other: a $computed marker,
// and a depends_on that no marker of the same entry explains.
func (p *Proposal) usesInside() []sourceUse {
	if p.Kind != KindChange {
		return nil
	}
	var out []sourceUse
	add := func(addr Address, set map[string]any, after []string) {
		shown := map[string]bool{}
		for _, at := range sortedPathsOf(set) {
			EachReference(set[at], at, func(path, from string) {
				source, attr, _ := splitSource(from)
				if other, ok := ParseAddress(source); ok {
					shown[source] = true
					out = append(out, sourceUse{resource: addr, source: other, path: path, attr: attr})
				}
			})
		}
		for _, on := range after {
			if other, ok := ParseAddress(on); ok && !shown[on] {
				out = append(out, sourceUse{resource: addr, source: other})
			}
		}
	}
	for _, raw := range p.Delta.Creates {
		if addr, config, after, ok := createdWith(raw); ok {
			add(addr, map[string]any{"": config}, after)
		}
	}
	for i := range p.Delta.Modifies {
		m := &p.Delta.Modifies[i]
		set := map[string]any{}
		for path, raw := range m.After {
			if v, err := decodePlain(raw); err == nil {
				set[path] = v
			}
		}
		add(m.Target, set, m.DependsOn)
	}
	return out
}

// event is what one proposal did to a resource, and what the ledger has for the
// resource then.
type event struct {
	at    int // in the chain
	by    *Proposal
	sure  bool           // or it may have, and nothing below is known
	state map[string]any // nil if the resource is not there any more
	life  int            // how often it had been destroyed before
	// createdBy is what put the resource there that is there then.
	createdBy *Proposal
}

// history is what has been done to addr, by the proposals in s.now.
func (s *plannedStates) history(addr Address) ([]event, error) {
	if h, ok := s.histories[addr]; ok {
		return h, nil
	}
	var h []event
	life := 0
	var touched []*Proposal // no other one makes a difference to the fold
	for _, i := range s.l.about(s.now, addr) {
		q := s.now[i]
		did, sure, err := s.l.changeTo(q, addr)
		if err != nil {
			return nil, err
		}
		if did == "" {
			continue
		}
		touched = append(touched, q)
		e := event{at: i, by: q, sure: sure}
		if sure {
			fold, err := s.l.foldStateOverChain(touched, addr)
			if err != nil {
				return nil, err
			}
			e.life = life
			if !fold.Found {
				life++
			} else if err := decimal.Unmarshal(fold.State, &e.state); err != nil {
				return nil, err
			}
			e.createdBy = fold.CreatedBy
		}
		h = append(h, e)
	}
	s.histories[addr] = h
	return h, nil
}

// changed is what has happened to what u needs since p took it, or "". want is
// the value that p has for it, if the source is not one of p's own.
//
// If it is one of p's own, p took it when it applied the source. Until then
// there is nothing here to compare: checkAgainstLedger answers for the source.
func (s *plannedStates) changed(u sourceUse, want any) (string, error) {
	after := len(s.chain)
	own := s.p.opOn(u.source)
	switch own {
	case "":
	case OpDestroy:
		return "", nil
	default:
		if done, err := s.l.hasApplied(s.p, u.source.String()); err != nil || !done {
			return "", err
		}
		id, err := Hash(s.p)
		if err != nil {
			return "", err
		}
		for i, q := range s.now {
			if q.ID == id {
				after = i + 1
			}
		}
	}
	h, err := s.history(u.source)
	if err != nil {
		return "", err
	}
	var took, now *event // the last that is known before p took it, and of all
	for i := range h {
		if h[i].sure {
			now = &h[i]
			if h[i].at < after {
				took = now
			}
		}
	}
	if now == nil {
		return "", nil
	}
	if own != "" {
		if took == nil {
			return "", nil
		}
		want, _ = AttributeAt(took.state, u.attr)
	}
	has := func(e *event) (bool, error) {
		if e.state == nil || u.attr == "" {
			return e.state != nil, nil
		}
		v, _ := AttributeAt(e.state, u.attr)
		return s.same(want, v)
	}
	still, err := has(now)
	if err != nil {
		return "", err
	}
	if still && (took == nil || took.state == nil || took.life == now.life) {
		for _, e := range h {
			if e.sure || e.at < after || e.at < now.at {
				continue
			}
			if e.by.destroys(u.source.String()) {
				return u.says(fmt.Sprintf("proposal %s may have destroyed %s since", e.by.ID, u.source)), nil
			}
			if u.attr != "" && e.by.sets(u.source, u.attr) {
				return u.says(fmt.Sprintf("proposal %s may have changed that since", e.by.ID)), nil
			}
		}
		return "", nil
	}
	if now.state == nil {
		// Unless the source never had what p says.
		for i := range h {
			if had, err := has(&h[i]); err != nil {
				return "", err
			} else if had {
				return u.says(fmt.Sprintf("proposal %s has destroyed %s since", now.by.ID, u.source)), nil
			}
		}
		return "", nil
	}
	another := u.says(fmt.Sprintf("%s was destroyed since, and proposal %s has created another one there", u.source, now.createdBy.ID))
	if still {
		return another, nil
	}
	var had, ended *event
	for i := range h {
		if !h[i].sure {
			continue
		}
		if is, err := has(&h[i]); err != nil {
			return "", err
		} else if is {
			had, ended = &h[i], nil
		} else if ended == nil {
			ended = &h[i]
		}
	}
	switch {
	case had == nil:
		return "", nil
	case had.life != now.life:
		return another, nil
	}
	return u.says(fmt.Sprintf("proposal %s has changed that since", ended.by.ID)), nil
}

// sets reports whether p's modify of addr is about what is at path.
func (p *Proposal) sets(addr Address, path string) bool {
	for i := range p.Delta.Modifies {
		if m := &p.Delta.Modifies[i]; m.Target == addr && (touches(m.Before, path) || touches(m.After, path)) {
			return true
		}
	}
	return false
}

// same reports whether set, which a resource has or is given, is want. In a
// sensitive attribute that a change leaves as it is, it is a fingerprint.
func (s *plannedStates) same(set, want any) (bool, error) {
	if m, is := set.(map[string]any); is && isRedactedMarker(m) {
		salt, err := s.l.Salt()
		if err != nil {
			return false, err
		}
		if want, err = fingerprintOf(salt, want); err != nil {
			return false, err
		}
	}
	return reflect.DeepEqual(set, want), nil
}

// createdWith is the resource that raw, an entry of Delta.Creates, makes, with its
// config and what it waits for.
func createdWith(raw json.RawMessage) (addr Address, config any, after []string, ok bool) {
	addr, err := createdAddress(raw)
	var node struct {
		Config json.RawMessage `json:"config"`
		After  []string        `json:"depends_on"`
	}
	if err != nil || json.Unmarshal(raw, &node) != nil || len(node.Config) > 0 && decimal.Unmarshal(node.Config, &config) != nil {
		return Address{}, nil, nil, false
	}
	return addr, config, node.After, true
}
