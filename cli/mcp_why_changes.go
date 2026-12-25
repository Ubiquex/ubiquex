package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// What each record why returns changed (UBI-337). The values are the
// proposal's own delta, read from the ledger as it was recorded: nothing
// here asks a provider, folds state, or decides a verdict.

// Ops name what the proposal asks for, in the words plan takes, and not
// what happened: a record can be approved and never applied. What
// happened is the outcome beside each one.
const (
	changeOpCreate  = "create"
	changeOpModify  = "modify"
	changeOpDestroy = "destroy"
)

// Outcomes a change has besides the apply record's own resource states
// (applied, failed, in_flight, still_unknown and the rest).
const (
	// changeNotApplied: approved, and no apply has recorded this resource.
	changeNotApplied = "not_applied"
	// changeRecorded: an adoption or adopted drift. The infrastructure was
	// already so; the proposal records it and there is nothing to apply.
	changeRecorded = "recorded"
)

// An answer goes into a model's context, so what grows without bound is
// limited, and whatever is left out is named in the answer.
const (
	// whyMaxValueBytes is how much of one answer the changes' attributes
	// may take, as JSON.
	whyMaxValueBytes = 48 << 10
	// whyMaxRecords is how many of an address's records are returned,
	// newest first, besides the ones set_by and destroyed_by point to.
	whyMaxRecords = 50
	// omittedIDLen is how much of a left-out record's id is given. why
	// takes a unique prefix, and refuses one that is not.
	omittedIDLen = 12
)

type whyServedChange struct {
	Address    string                `json:"address"`
	Op         string                `json:"op"`
	Outcome    string                `json:"outcome"`
	Attributes []whyServedAttrChange `json:"attributes,omitempty"`
	// AttributesOmitted is how many attributes changed when their values
	// did not fit in the answer. Attributes is then empty, never partial.
	AttributesOmitted int `json:"attributes_omitted,omitempty"`
}

// whyServedAttrChange is one attribute's recorded values. One that is
// missing was not recorded, which is not the same as a recorded null.
type whyServedAttrChange struct {
	Path   string          `json:"path"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
}

// servedChanges lists what p's delta does: for every resource, or for addr
// alone when it is given, and then others is how many more resources p
// names. A modify holds the attributes that differ, a create or an
// adoption the ones it sets, and a destroy everything the resource had.
func servedChanges(p *core.Proposal, addr *core.Address, attempts []*core.ApplyRecord) (changes []whyServedChange, others int, err error) {
	changes = []whyServedChange{}
	other := map[core.Address]bool{}
	add := func(a core.Address, op string, attributes func() ([]whyServedAttrChange, error)) error {
		if addr != nil && a != *addr {
			other[a] = true
			return nil
		}
		attrs, err := attributes()
		if err != nil {
			return fmt.Errorf("%s %s in proposal %s: %w", op, a, p.ID, err)
		}
		changes = append(changes, whyServedChange{Address: a.String(), Op: op, Outcome: changeOutcome(p.Kind, attempts, a), Attributes: attrs})
		return nil
	}

	for _, raw := range p.Delta.Creates {
		var node struct {
			Stack  string          `json:"stack"`
			Type   string          `json:"type"`
			Name   string          `json:"name"`
			Config json.RawMessage `json:"config"`
			State  json.RawMessage `json:"state"`
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			return nil, 0, fmt.Errorf("proposal %s records a create that cannot be read: %w", p.ID, err)
		}
		after := node.Config
		if after == nil {
			after = node.State
		}
		err := add(core.Address{Stack: node.Stack, Type: node.Type, Name: node.Name}, changeOpCreate, func() ([]whyServedAttrChange, error) {
			return attrChanges(nil, map[string]json.RawMessage{"": after})
		})
		if err != nil {
			return nil, 0, err
		}
	}
	for _, m := range p.Delta.Modifies {
		err := add(m.Target, changeOpModify, func() ([]whyServedAttrChange, error) { return attrChanges(m.Before, m.After) })
		if err != nil {
			return nil, 0, err
		}
	}
	for _, d := range p.Delta.Destroys {
		err := add(d.Address, changeOpDestroy, func() ([]whyServedAttrChange, error) {
			return attrChanges(map[string]json.RawMessage{"": d.State}, nil)
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return changes, len(other), nil
}

// changeOutcome is what became of p's change to addr. The apply record
// keeps a state per resource, and the latest one across attempts is the
// answer, the same rule core's own fold uses to decide whether a change
// took effect. The proposal's overall outcome cannot stand in for it:
// partially_applied does not say which resources were.
func changeOutcome(kind core.ProposalKind, attempts []*core.ApplyRecord, addr core.Address) string {
	if kind == core.KindAdoption || kind == core.KindDriftAdopt {
		return changeRecorded
	}
	outcome := changeNotApplied
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address != addr {
				continue
			}
			if st, ok := ra.LastState(); ok {
				outcome = string(st)
			}
		}
	}
	return outcome
}

// attrChanges pairs before and after by leaf path, sorted.
func attrChanges(before, after map[string]json.RawMessage) ([]whyServedAttrChange, error) {
	was, now := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for path, raw := range before {
		if err := recordedLeaves(path, raw, was); err != nil {
			return nil, err
		}
	}
	for path, raw := range after {
		if err := recordedLeaves(path, raw, now); err != nil {
			return nil, err
		}
	}
	var out []whyServedAttrChange
	for _, path := range sortedAttributePaths(was, now) {
		out = append(out, whyServedAttrChange{Path: path, Before: was[path], After: now[path]})
	}
	return out, nil
}

// recordedLeaves splits raw into dotted leaf paths, the same paths
// attributes lists. The values are the recorded bytes and never go
// through a Go number, which would round a large integer. A list, an
// empty object and a single-key "$" envelope ($redacted, $computed,
// $secret) are leaves.
func recordedLeaves(path string, raw json.RawMessage, out map[string]json.RawMessage) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		out[path] = raw
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	envelope := false
	for k := range obj {
		envelope = len(obj) == 1 && strings.HasPrefix(k, "$")
	}
	if envelope || len(obj) == 0 {
		if path != "" {
			out[path] = raw
		}
		return nil
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sub := k
		if path != "" {
			sub = path + "." + k
		}
		if err := recordedLeaves(sub, obj[k], out); err != nil {
			return err
		}
	}
	return nil
}

// limitValues leaves out the attributes of the changes that do not fit in
// max bytes, going through records in order, newest first. The change
// itself stays, with its address, op and outcome.
func limitValues(records []whyServedRecord, max int) error {
	left := max
	for i := range records {
		for j := range records[i].Changes {
			c := &records[i].Changes[j]
			b, err := json.Marshal(c.Attributes)
			if err != nil {
				return err
			}
			if len(b) > left {
				c.AttributesOmitted, c.Attributes = len(c.Attributes), nil
				continue
			}
			left -= len(b)
		}
	}
	return nil
}

// limitRecords keeps an address's max newest records and every record an
// attribute's set_by or destroyed_by points to, so no index in the answer
// is left without its record. The ids of the rest go in RecordsOmitted.
// The verdict was decided before this, over all of them.
func limitRecords(out *whyServedJSON, max int) {
	if len(out.Records) <= max {
		return
	}
	needed := map[int]bool{}
	if out.DestroyedBy != nil {
		needed[*out.DestroyedBy] = true
	}
	for _, a := range out.Attributes {
		if a.SetBy != nil {
			needed[*a.SetBy] = true
		}
	}
	var kept []whyServedRecord
	moved := map[int]int{}
	for i, rec := range out.Records {
		if i >= max && !needed[i] {
			out.RecordsOmitted = append(out.RecordsOmitted, rec.Proposal[:omittedIDLen])
			continue
		}
		moved[i] = len(kept)
		kept = append(kept, rec)
	}
	out.Records = kept
	reindex := func(at *int) *int {
		if at == nil {
			return nil
		}
		i := moved[*at]
		return &i
	}
	out.DestroyedBy = reindex(out.DestroyedBy)
	for i := range out.Attributes {
		out.Attributes[i].SetBy = reindex(out.Attributes[i].SetBy)
	}
}
