package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/zclconf/go-cty/cty"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/provider/tfplugin5"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// Plan is what ubx takes from a provider's answer to PlanResourceChange. What the
// provider would set besides isn't in it.
type Plan struct {
	// Replace is what the change can't have without a new resource, as sorted paths.
	Replace []string

	// Unknown is what the provider named too and what has something in it that
	// nobody knows yet, so that nobody can say whether it changes.
	Unknown []string

	// Private goes unread into the ApplyResourceChange of the same change.
	Private []byte
}

// step goes from a value to one in it: by the name of an attribute or the key of a
// map, or, if it has none, by the index in a list.
type step struct {
	key     string
	index   int64
	inOrder bool
}

func pathV5(p *tfplugin5.AttributePath) []step {
	var out []step
	for _, s := range p.GetSteps() {
		switch at := s.GetSelector().(type) {
		case *tfplugin5.AttributePath_Step_AttributeName:
			out = append(out, step{key: at.AttributeName})
		case *tfplugin5.AttributePath_Step_ElementKeyString:
			out = append(out, step{key: at.ElementKeyString})
		case *tfplugin5.AttributePath_Step_ElementKeyInt:
			out = append(out, step{index: at.ElementKeyInt, inOrder: true})
		}
	}
	return out
}

func pathV6(p *tfplugin6.AttributePath) []step {
	var out []step
	for _, s := range p.GetSteps() {
		switch at := s.GetSelector().(type) {
		case *tfplugin6.AttributePath_Step_AttributeName:
			out = append(out, step{key: at.AttributeName})
		case *tfplugin6.AttributePath_Step_ElementKeyString:
			out = append(out, step{key: at.ElementKeyString})
		case *tfplugin6.AttributePath_Step_ElementKeyInt:
			out = append(out, step{index: at.ElementKeyInt, inOrder: true})
		}
	}
	return out
}

// planOf is a provider's answer to the change from prior to proposed. planned is
// the state that it answered with.
//
// A provider may name an attribute that is as it was. That one needs nothing.
func planOf(block Block, prior, proposed, planned, private []byte, paths [][]step) (*Plan, error) {
	out := &Plan{Private: private}
	if len(paths) == 0 {
		return out, nil
	}
	ty, err := blockObjectType(block)
	if err != nil {
		return nil, err
	}
	if len(planned) == 0 {
		planned = proposed // it answered without a state, or with one as JSON
	}
	was, err := readPlanned(prior, ty)
	if err != nil {
		return nil, fmt.Errorf("decode the prior state: %w", err)
	}
	is, err := readPlanned(planned, ty)
	if err != nil {
		return nil, fmt.Errorf("decode the plan: %w", err)
	}
	if was.IsNull() || is.IsNull() {
		return out, nil // a create or a destroy
	}
	for _, path := range paths {
		a, b := was, is
		var keys []string
		for _, s := range path {
			keys = append(keys, s.name())
		}
		for _, s := range path {
			x, okX := s.into(a)
			y, okY := s.into(b)
			if !okX || !okY {
				break // it names an element of a set, so the whole set is compared
			}
			a, b = x, y
		}
		switch {
		case differ(a, b):
			out.Replace = append(out.Replace, attrpath.Of(keys...))
		case !b.IsWhollyKnown():
			out.Unknown = append(out.Unknown, attrpath.Of(keys...))
		}
	}
	slices.Sort(out.Replace)
	slices.Sort(out.Unknown)
	out.Replace, out.Unknown = slices.Compact(out.Replace), slices.Compact(out.Unknown)
	return out, nil
}

// differ reports whether planned can't be the same as prior, whatever is in the
// place of what isn't known in it.
func differ(prior, planned cty.Value) bool {
	switch {
	case !planned.IsKnown():
		return false
	case prior.IsNull() || planned.IsNull():
		return prior.IsNull() != planned.IsNull()
	case planned.IsWhollyKnown():
		return !prior.RawEquals(planned)
	}
	a, b := prior.Type(), planned.Type()
	keyed := func(ty cty.Type) bool { return ty.IsObjectType() || ty.IsMapType() }
	listed := func(ty cty.Type) bool { return ty.IsListType() || ty.IsTupleType() }
	switch {
	case keyed(a) && keyed(b):
		had, has := prior.AsValueMap(), planned.AsValueMap()
		for k, v := range has {
			if was, there := had[k]; !there || differ(was, v) {
				return true
			}
		}
		return len(had) != len(has)
	case listed(a) && listed(b):
		had, has := prior.AsValueSlice(), planned.AsValueSlice()
		if len(had) != len(has) {
			return true
		}
		for i := range has {
			if differ(had[i], has[i]) {
				return true
			}
		}
	}
	return false
}

func (s step) name() string {
	if s.inOrder {
		return strconv.FormatInt(s.index, 10)
	}
	return s.key
}

// into is what v has at s, which is null if v is null or has nothing there. ok is
// false if v is nothing that s can go into.
func (s step) into(v cty.Value) (in cty.Value, ok bool) {
	null := cty.NullVal(cty.DynamicPseudoType)
	if !v.IsKnown() {
		return cty.DynamicVal, true
	}
	if v.IsNull() {
		return null, true
	}
	ty, key := v.Type(), cty.StringVal(s.key)
	if s.inOrder {
		key = cty.NumberIntVal(s.index)
	}
	switch {
	case !s.inOrder && ty.IsObjectType():
		if !ty.HasAttribute(s.key) {
			return cty.NilVal, false
		}
		return v.GetAttr(s.key), true
	case !s.inOrder && ty.IsMapType(), s.inOrder && (ty.IsListType() || ty.IsTupleType()):
		if v.HasIndex(key).False() {
			return null, true
		}
		return v.Index(key), true
	}
	return cty.NilVal, false
}

// StandIns is prior and planned, two states of a resource as the ledger has them,
// in a form that a provider can be asked about while a change is planned, without a
// secret being read for it. A text stands for each value that the ledger has only
// a name or a fingerprint of, and the same one in both states if the change leaves
// the value alone. One that it sets is unknown: the ledger can't tell whether the
// new value is another one. stood reports whether there was any of these.
//
// made is where planned has a value that another resource gets first. That one is
// unknown too, and it is another one than the resource has now.
func StandIns(block Block, prior, planned json.RawMessage) (outPrior, outPlanned json.RawMessage, made []string, stood bool, err error) {
	var was, is any
	if err := decimal.Unmarshal(prior, &was); err != nil {
		return nil, nil, nil, false, err
	}
	if err := decimal.Unmarshal(planned, &is); err != nil {
		return nil, nil, nil, false, err
	}
	s := standIns{texts: map[string]string{}}
	if was, err = s.block(block, was, ""); err != nil {
		return nil, nil, nil, false, err
	}
	s.after = true
	if is, err = s.block(block, is, ""); err != nil {
		return nil, nil, nil, false, err
	}
	if outPrior, err = json.Marshal(was); err != nil {
		return nil, nil, nil, false, err
	}
	if outPlanned, err = json.Marshal(is); err != nil {
		return nil, nil, nil, false, err
	}
	outPrior, outPlanned, err = fitBoth(block, outPrior, outPlanned)
	return outPrior, outPlanned, s.made, s.stood, err
}

// fitBoth is FitState for the state before and after a change. What prior loses,
// planned loses too, if the change leaves it alone.
func fitBoth(block Block, prior, planned json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	fits := FitState(block, prior)
	if fits == nil {
		return nil, nil, errors.New("the ledger has no state of the resource")
	}
	var had, has, will map[string]json.RawMessage
	for _, side := range []struct {
		in json.RawMessage
		to *map[string]json.RawMessage
	}{{prior, &had}, {fits, &has}, {planned, &will}} {
		if err := json.Unmarshal(side.in, side.to); err != nil {
			return nil, nil, err
		}
	}
	for k, v := range had {
		if _, stays := has[k]; !stays && bytes.Equal(v, will[k]) {
			delete(will, k)
		}
	}
	planned, err := json.Marshal(will)
	return fits, planned, err
}

type standIns struct {
	texts map[string]string // by the name or the fingerprint that it stands for
	after bool              // it is at the planned state
	stood bool
	made  []string
}

func (s *standIns) block(b Block, v any, at string) (any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return v, nil
	}
	for _, a := range b.Attributes {
		el, there := m[a.Name]
		if !there {
			continue
		}
		ty, err := a.CtyType()
		if err != nil {
			return nil, err
		}
		if m[a.Name], err = s.value(ty, el, attrpath.Join(at, a.Name)); err != nil {
			return nil, err
		}
	}
	for _, nb := range b.NestedBlocks {
		var err error
		in := attrpath.Join(at, nb.TypeName)
		switch el := m[nb.TypeName].(type) {
		case []any:
			for i := range el {
				if el[i], err = s.block(nb.Block, el[i], attrpath.Join(in, strconv.Itoa(i))); err != nil {
					return nil, err
				}
			}
		case map[string]any:
			if nb.Nesting != NestingMap {
				if _, err = s.block(nb.Block, el, in); err != nil {
					return nil, err
				}
				continue
			}
			for k := range el {
				if el[k], err = s.block(nb.Block, el[k], attrpath.Join(in, k)); err != nil {
					return nil, err
				}
			}
		}
	}
	return m, nil
}

func (s *standIns) value(ty cty.Type, v any, at string) (any, error) {
	unknown := map[string]any{computedMarkerKey: map[string]any{}}
	var err error
	switch v := v.(type) {
	case map[string]any:
		if isComputedMarker(v) {
			s.made = append(s.made, at)
			return v, nil
		}
		if _, isSecret := secretName(v); isSecret || isRedactedMarker(v) {
			s.stood = true
			key, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			text, ok := s.texts[string(key)]
			switch {
			case s.after && !ok:
				return unknown, nil
			case !ok:
				text = fmt.Sprintf("secret-%d", len(s.texts)+1)
				s.texts[string(key)] = text
			}
			switch {
			case ty == cty.String || ty == cty.DynamicPseudoType:
				return text, nil
			case s.after:
				return unknown, nil
			}
			return nil, nil // no text can stand for it
		}
		for k, el := range v {
			in := cty.DynamicPseudoType
			switch {
			case ty.IsObjectType() && ty.HasAttribute(k):
				in = ty.AttributeType(k)
			case ty.IsMapType():
				in = ty.ElementType()
			}
			if v[k], err = s.value(in, el, attrpath.Join(at, k)); err != nil {
				return nil, err
			}
		}
	case []any:
		in := cty.DynamicPseudoType
		if ty.IsListType() || ty.IsSetType() {
			in = ty.ElementType()
		}
		for i := range v {
			if v[i], err = s.value(in, v[i], attrpath.Join(at, strconv.Itoa(i))); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}
