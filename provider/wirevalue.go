package provider

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
	"github.com/zclconf/go-cty/cty"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// Values whose elements differ in an open attribute, one that the schema calls
// dynamic. In cty an open value has the type of what is in it, so two such
// elements have two types, and ListVal, SetVal and MapVal panic. On the wire
// each element is written against the type in the schema, with the type of an
// open value beside it, and a provider reads that (terraform-plugin-go does).
//
// So a list or a set of them is a cty tuple here, and a map is a cty object.
// They are an array and a map on the wire, and the same JSON.

// ErrElementsDiffer is for an attribute whose elements are open themselves.
// There terraform-plugin-go refuses more than one type in a list or a set, and
// panics in the provider for a map.
var ErrElementsDiffer = errors.New("provider: this attribute takes elements of any type, but all of them have to be of the same one")

// elementsAreOpen reports whether the elements of a collection with the element
// type ety have a type of their own for the provider, and not that of the schema.
func elementsAreOpen(ety cty.Type) bool {
	return ety == cty.DynamicPseudoType || (ety.IsListType() || ety.IsSetType()) && elementsAreOpen(ety.ElementType())
}

// oneType refuses what no provider can read. at says where the element i is.
func oneType(ety cty.Type, vals []cty.Value, at func(i int) string) error {
	if !elementsAreOpen(ety) || cty.CanListVal(vals) {
		return nil
	}
	for i, v := range vals {
		if !cty.CanListVal([]cty.Value{vals[0], v}) {
			first, this := vals[0].Type().FriendlyName(), v.Type().FriendlyName()
			if this == first { // two objects, or two lists
				this += " with other things in it"
			}
			return fmt.Errorf("%s: %w: the first one is %s, and this one is %s", at(i), ErrElementsDiffer, first, this)
		}
	}
	return ErrElementsDiffer
}

func listOf(ety cty.Type, vals []cty.Value) cty.Value {
	switch {
	case len(vals) == 0:
		return cty.ListValEmpty(ety)
	case cty.CanListVal(vals):
		return cty.ListVal(vals)
	default:
		return cty.TupleVal(vals)
	}
}

// setOf is a set. Where cty has none, the order is that of the elements' bytes on
// the wire, so that it is the same one however they arrived, and an element that
// is there twice is there once, as in cty's.
func setOf(ety cty.Type, vals []cty.Value) (cty.Value, error) {
	switch {
	case len(vals) == 0:
		return cty.SetValEmpty(ety), nil
	case cty.CanSetVal(vals):
		return cty.SetVal(vals), nil
	}
	type element struct {
		val  cty.Value
		wire []byte
	}
	all := make([]element, len(vals))
	for i, v := range vals {
		wire, err := ctymsgpack.Marshal(v, wireType(v.Type(), ety))
		if err != nil {
			return cty.NilVal, fmt.Errorf("[%d]: %w", i, err)
		}
		all[i] = element{v, wire}
	}
	slices.SortStableFunc(all, func(a, b element) int { return bytes.Compare(a.wire, b.wire) })
	all = slices.CompactFunc(all, func(a, b element) bool {
		return a.val.IsWhollyKnown() && bytes.Equal(a.wire, b.wire)
	})
	out := make([]cty.Value, len(all))
	for i, e := range all {
		out[i] = e.val
	}
	return cty.TupleVal(out), nil
}

func mapOf(ety cty.Type, vals map[string]cty.Value) cty.Value {
	switch {
	case len(vals) == 0:
		return cty.MapValEmpty(ety)
	case cty.CanMapVal(vals):
		return cty.MapVal(vals)
	default:
		return cty.ObjectVal(vals)
	}
}

// wireType is the type that a value of type got is written against, where the
// schema has want: want itself, with a tuple or an object where got has one in
// place of a collection.
func wireType(got, want cty.Type) cty.Type {
	switch {
	case (want.IsListType() || want.IsSetType()) && got.IsTupleType():
		var in []cty.Type
		for _, e := range got.TupleElementTypes() {
			in = append(in, wireType(e, want.ElementType()))
		}
		return cty.Tuple(in)
	case want.IsMapType() && got.IsObjectType():
		in := map[string]cty.Type{}
		for k, e := range got.AttributeTypes() {
			in[k] = wireType(e, want.ElementType())
		}
		return cty.Object(in)
	case want.IsListType() && got.IsListType():
		return cty.List(wireType(got.ElementType(), want.ElementType()))
	case want.IsSetType() && got.IsSetType():
		return cty.Set(wireType(got.ElementType(), want.ElementType()))
	case want.IsMapType() && got.IsMapType():
		return cty.Map(wireType(got.ElementType(), want.ElementType()))
	case want.IsObjectType() && got.IsObjectType():
		in := map[string]cty.Type{}
		for k, w := range want.AttributeTypes() {
			if in[k] = w; got.HasAttribute(k) {
				in[k] = wireType(got.AttributeType(k), w)
			}
		}
		return cty.Object(in)
	default:
		return want
	}
}

// readWire is the value of type ty that a provider wrote. ctymsgpack.Unmarshal
// panics at elements that differ, and makes room for as many elements as the
// provider says that there are.
func readWire(wire []byte, ty cty.Type) (cty.Value, error) {
	return readValue(&wireReader{Decoder: msgpack.NewDecoder(bytes.NewReader(wire))}, ty)
}

// readPlanned is readWire for a state that can have values in it that nobody knows
// yet.
func readPlanned(wire []byte, ty cty.Type) (cty.Value, error) {
	return readValue(&wireReader{Decoder: msgpack.NewDecoder(bytes.NewReader(wire)), planned: true}, ty)
}

type wireReader struct {
	*msgpack.Decoder
	planned bool
}

func readValue(dec *wireReader, ty cty.Type) (cty.Value, error) {
	code, err := dec.PeekCode()
	switch {
	case err != nil:
		return cty.NilVal, err
	case msgpcode.IsExt(code) && dec.planned:
		return cty.UnknownVal(ty), dec.Skip()
	case msgpcode.IsExt(code):
		return cty.NilVal, errors.New("the provider says that it doesn't know this value yet")
	case code == msgpcode.Nil:
		return cty.NullVal(ty), dec.Skip()
	case ty == cty.DynamicPseudoType:
		return readOpen(dec)
	case ty == cty.Number:
		return readNumber(dec, code)
	case ty.IsPrimitiveType():
		raw, err := dec.DecodeRaw()
		if err != nil {
			return cty.NilVal, err
		}
		return ctymsgpack.Unmarshal(raw, ty)
	case ty.IsMapType(), ty.IsObjectType():
		return readKeyed(dec, ty)
	}

	n, err := dec.DecodeArrayLen()
	if err != nil {
		return cty.NilVal, fmt.Errorf("%s is required: %w", ty.FriendlyName(), err)
	}
	if ty.IsTupleType() && n != ty.Length() {
		return cty.NilVal, fmt.Errorf("%d elements are required, and there are %d", ty.Length(), n)
	}
	var vals []cty.Value
	for i := range n {
		var ety cty.Type
		if ty.IsTupleType() {
			ety = ty.TupleElementType(i)
		} else {
			ety = ty.ElementType()
		}
		v, err := readValue(dec, ety)
		if err != nil {
			return cty.NilVal, fmt.Errorf("[%d]: %w", i, err)
		}
		vals = append(vals, v)
	}
	switch {
	case ty.IsListType():
		return listOf(ty.ElementType(), vals), nil
	case ty.IsSetType():
		return setOf(ty.ElementType(), vals)
	default:
		return cty.TupleVal(vals), nil
	}
}

// readNumber reads a number. A provider writes one that is neither an int64 nor a
// float64 as text, and cty would write 1e999999999 out. JSON has no NaN and no
// infinity, and cty panics at the first.
func readNumber(dec *wireReader, code byte) (cty.Value, error) {
	if msgpcode.IsString(code) || msgpcode.IsBin(code) {
		s, err := dec.DecodeString()
		if err != nil {
			return cty.NilVal, fmt.Errorf("a number is required: %w", err)
		}
		return numberVal(s)
	}
	if code == msgpcode.Float || code == msgpcode.Double {
		f, err := dec.DecodeFloat64()
		if err != nil {
			return cty.NilVal, fmt.Errorf("a number is required: %w", err)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return cty.NilVal, fmt.Errorf("the provider says %v, which is not a number that can be recorded", f)
		}
		return cty.NumberFloatVal(f), nil
	}
	raw, err := dec.DecodeRaw()
	if err != nil {
		return cty.NilVal, err
	}
	return ctymsgpack.Unmarshal(raw, cty.Number)
}

// numberVal is the number that s is. cty takes numbers that would fill the memory
// as soon as they are written out, and rounds one with more digits than it holds,
// which are about 154.
func numberVal(s string) (cty.Value, error) {
	s, err := decimal.Canonical(s)
	if err != nil {
		return cty.NilVal, err
	}
	v, err := cty.ParseNumberVal(s)
	if err != nil {
		return cty.NilVal, err
	}
	if kept, err := decimal.Canonical(v.AsBigFloat().Text('g', -1)); err != nil || kept != s {
		return cty.NilVal, decimal.ErrTooLong
	}
	return v, nil
}

func readKeyed(dec *wireReader, ty cty.Type) (cty.Value, error) {
	n, err := dec.DecodeMapLen()
	if err != nil {
		return cty.NilVal, fmt.Errorf("%s is required: %w", ty.FriendlyName(), err)
	}
	vals := map[string]cty.Value{}
	for range n {
		key, err := dec.DecodeString()
		if err != nil {
			return cty.NilVal, fmt.Errorf("a key: %w", err)
		}
		var ety cty.Type
		switch {
		case ty.IsMapType():
			ety = ty.ElementType()
		case ty.HasAttribute(key):
			ety = ty.AttributeType(key)
		default:
			return cty.NilVal, fmt.Errorf("the schema has no attribute %q here", key)
		}
		if vals[key], err = readValue(dec, ety); err != nil {
			return cty.NilVal, fmt.Errorf("%s: %w", key, err)
		}
	}
	if ty.IsMapType() {
		return mapOf(ty.ElementType(), vals), nil
	}
	var missing []string
	for name := range ty.AttributeTypes() {
		if _, ok := vals[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return cty.NilVal, fmt.Errorf("the provider left out %q", missing)
	}
	return cty.ObjectVal(vals), nil
}

// readOpen reads an open value, which has its type before it.
func readOpen(dec *wireReader) (cty.Value, error) {
	n, err := dec.DecodeArrayLen()
	if err != nil {
		return cty.NilVal, fmt.Errorf("a type and a value are required: %w", err)
	}
	if n != 2 {
		return cty.NilVal, fmt.Errorf("a type and a value are required, and there are %d parts", n)
	}
	raw, err := dec.DecodeBytes()
	if err != nil {
		return cty.NilVal, fmt.Errorf("the type: %w", err)
	}
	ty, err := readType(raw)
	if err != nil {
		return cty.NilVal, err
	}
	return readValue(dec, ty)
}

// readType is the type in raw. cty panics at some that are wrong.
func readType(raw []byte) (ty cty.Type, err error) {
	defer func() {
		if r := recover(); r != nil {
			ty, err = cty.NilType, fmt.Errorf("the type %q: %v", raw, r)
		}
	}()
	if err := ty.UnmarshalJSON(raw); err != nil {
		return cty.NilType, fmt.Errorf("the type %q: %w", raw, err)
	}
	return ty.WithoutOptionalAttributesDeep(), nil
}
