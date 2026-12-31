package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/zclconf/go-cty/cty"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"
)

// Elements that differ in an open (dynamic) attribute. cty has no list, set or
// map for them, and the wire has.

// openBlock has the same open attribute in a list, a set and a map, once with
// nested attributes, once with nested blocks and once as a plain type.
func openBlock() Block {
	inner := []Attribute{{Name: "name", Type: json.RawMessage(`"string"`), Optional: true}, {Name: "open", Type: json.RawMessage(`"dynamic"`), Optional: true}}
	var b Block
	for name, nesting := range map[string]NestingMode{"list": NestingList, "set": NestingSet, "map": NestingMap} {
		b.Attributes = append(b.Attributes,
			Attribute{Name: "attrs_" + name, Nesting: nesting, NestedAttributes: inner, Optional: true},
			Attribute{Name: "plain_" + name, Type: json.RawMessage(`["` + name + `",["object",{"name":"string","open":"dynamic"}]]`), Optional: true},
			// One level more, where only the elements inside differ.
			Attribute{Name: "deep_" + name, Nesting: nesting, Optional: true, NestedAttributes: []Attribute{{Name: "in", Nesting: nesting, NestedAttributes: inner, Optional: true}}},
			Attribute{Name: "any_" + name, Type: json.RawMessage(`["` + name + `","dynamic"]`), Optional: true},
			Attribute{Name: "any_in_" + name, Type: json.RawMessage(`["list",["` + name + `","dynamic"]]`), Optional: true},
		)
		b.NestedBlocks = append(b.NestedBlocks, NestedBlock{TypeName: "block_" + name, Nesting: nesting, Block: Block{Attributes: inner}})
	}
	return b
}

// openElements are the elements of a test, in the order that a set has them on
// the wire, too.
var openElements = []string{
	`{"name":"a","open":"text"}`,
	`{"name":"b","open":7}`,
	`{"name":"c","open":null}`,
	`{"name":"d","open":{"in":[1,"two",null,{"three":3}]}}`,
	`{"name":"e","open":[]}`,
}

// collection is elements as JSON for an attribute with this name.
func collection(name string, elements ...string) string {
	if !strings.HasSuffix(name, "_map") {
		return "[" + strings.Join(elements, ",") + "]"
	}
	var in []string
	for i, e := range elements {
		in = append(in, fmt.Sprintf(`"k%d":%s`, i, e))
	}
	return "{" + strings.Join(in, ",") + "}"
}

func asJSON(t *testing.T, raw []byte) (v any) {
	t.Helper()
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return v
}

// TestOpenValues_ThereAndBack: elements with different open values, and one
// without, reach the wire and come back as they were.
func TestOpenValues_ThereAndBack(t *testing.T) {
	block := openBlock()
	for _, how := range []string{"attrs", "plain", "deep", "block"} {
		for _, kind := range []string{"list", "set", "map"} {
			name := how + "_" + kind
			t.Run(name, func(t *testing.T) {
				value := collection(name, openElements...)
				if how == "deep" {
					value = collection(name, `{"in":`+value+`}`, `{"in":`+collection(name, openElements[1])+`}`, `{"in":null}`)
				}
				sent := json.RawMessage(`{"` + name + `":` + value + `}`)
				config := func(b Block, in json.RawMessage) ([]byte, error) { return encodeUnknownAwareDynamicValue(b, in, nil) }
				for what, encode := range map[string]func(Block, json.RawMessage) ([]byte, error){"config": config, "state": encodeDynamicValue} {
					wire, err := encode(block, sent)
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					back, err := decodeDynamicValue(block, wire, nil)
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					want, got := asJSON(t, sent).(map[string]any)[name], asJSON(t, back).(map[string]any)[name]
					if kind == "set" {
						want, got = sorted(t, want), sorted(t, got)
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("%s: %v came back, and %v was sent", what, got, want)
					}
				}
			})
		}
	}
}

// sorted is v with the elements of its lists in one order.
func sorted(t *testing.T, v any) any {
	t.Helper()
	switch v := v.(type) {
	case []any:
		byText := map[string]any{}
		for _, e := range v {
			e = sorted(t, e)
			text, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			byText[string(text)] = e
		}
		if len(byText) != len(v) {
			t.Errorf("an element is there twice: %v", v)
		}
		return byText
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			out[k] = sorted(t, e)
		}
		return out
	default:
		return v
	}
}

// TestOpenValues_OnTheWire: the bytes are those of the protocol, which this
// writes itself: an array or a map of the elements, and in each one the type of
// the open value beside it.
func TestOpenValues_OnTheWire(t *testing.T) {
	object := []Attribute{{Name: "open", Type: json.RawMessage(`"dynamic"`), Optional: true}}
	for name, nesting := range map[string]NestingMode{"list": NestingList, "set": NestingSet, "map": NestingMap} {
		var want bytes.Buffer
		w := msgpack.NewEncoder(&want)
		w.UseCompactInts(true)
		must := func(errs ...error) {
			t.Helper()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
		}
		must(w.EncodeMapLen(1), w.EncodeString("at"))
		if nesting == NestingMap {
			must(w.EncodeMapLen(3))
		} else {
			must(w.EncodeArrayLen(3))
		}
		element := func(key string, open ...any) {
			if nesting == NestingMap {
				must(w.EncodeString(key))
			}
			must(w.EncodeMapLen(1), w.EncodeString("open"))
			if open == nil {
				must(w.EncodeNil())
				return
			}
			must(w.EncodeArrayLen(2), w.EncodeBytes([]byte(open[0].(string))), w.Encode(open[1]))
		}
		element("k0", `"number"`, int8(7))
		element("k1", `"string"`, "text")
		element("k2")
		elements := []string{`{"open":7}`, `{"open":"text"}`, `{"open":null}`}
		block := Block{Attributes: []Attribute{{Name: "at", Nesting: nesting, NestedAttributes: object, Optional: true}}}
		wire, err := encodeDynamicValue(block, json.RawMessage(`{"at":`+collection("_"+name, elements...)+`}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(wire, want.Bytes()) {
			t.Errorf("%s:\n%q was written, and it is\n%q", name, wire, want.Bytes())
		}
	}
}

// TestOpenValues_ASetIsOne: the order in which a program or a provider has the
// elements of a set doesn't matter, and one that is there twice counts once.
func TestOpenValues_ASetIsOne(t *testing.T) {
	block := openBlock()
	var first []byte
	for _, elements := range [][]string{{openElements[0], openElements[1], openElements[2]}, {openElements[2], openElements[0], openElements[1], openElements[0]}} {
		wire, err := encodeDynamicValue(block, json.RawMessage(`{"attrs_set":`+collection("_set", elements...)+`}`))
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = wire
		} else if !bytes.Equal(first, wire) {
			t.Errorf("the same set is\n%q and\n%q", first, wire)
		}
	}

	// A provider that has them in another order.
	object := cty.Object(map[string]cty.Type{"name": cty.String, "open": cty.DynamicPseudoType})
	of := func(name string, v cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(name), "open": v})
	}
	one, two := of("a", cty.StringVal("text")), of("b", cty.NumberIntVal(7))
	onlySet := Block{Attributes: []Attribute{{Name: "at", Type: json.RawMessage(`["set",["object",{"name":"string","open":"dynamic"}]]`)}}}
	var texts []string
	for _, order := range [][]cty.Value{{one, two}, {two, one}, {one, two, one}} {
		types := make([]cty.Type, len(order))
		for i := range types {
			types[i] = object
		}
		wire, err := ctymsgpack.Marshal(cty.ObjectVal(map[string]cty.Value{"at": cty.TupleVal(order)}), cty.Object(map[string]cty.Type{"at": cty.Tuple(types)}))
		if err != nil {
			t.Fatal(err)
		}
		text, err := decodeDynamicValue(onlySet, wire, nil)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(text))
	}
	if texts[0] != texts[1] || texts[0] != texts[2] {
		t.Errorf("the same set is read as %q", texts)
	}
}

// TestOpenValues_NotYetKnown: an element with a value that comes from another
// resource is one more kind of element that differs.
func TestOpenValues_NotYetKnown(t *testing.T) {
	block := openBlock()
	for _, name := range []string{"attrs_list", "attrs_set", "attrs_map", "block_list", "block_set", "block_map"} {
		wire, err := encodeUnknownAwareDynamicValue(block, json.RawMessage(`{"`+name+`":`+collection(name, openElements[0], `{"name":"b","open":{"$computed":{"ref":"x"}}}`, openElements[2])+`}`), nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if n := bytes.Count(wire, []byte{0xd4, 0, 0}); n != 1 {
			t.Errorf("%s: %d values aren't known on the wire", name, n)
		}
	}
}

// TestOpenValues_NoProviderTakesThem: where the elements are open themselves,
// terraform-plugin-go, which providers read the wire with, takes one type only:
// it refuses a list or a set, and panics at a map. So ubx refuses them before,
// and names the attribute. Elements of one type are sent as ever.
func TestOpenValues_NoProviderTakesThem(t *testing.T) {
	block := openBlock()
	for _, kind := range []string{"list", "set", "map"} {
		for elements, second := range map[string]string{
			`"a",1`: "number", `{"x":1},{"x":1,"y":2}`: "object", `["a"],["a","b"]`: "tuple",
		} {
			for name, wrap := range map[string]string{"any_" + kind: "%s", "any_in_" + kind: "[%s]"} {
				value := fmt.Sprintf(wrap, collection(name, split(elements)...))
				_, err := encodeUnknownAwareDynamicValue(block, json.RawMessage(`{"`+name+`":`+value+`}`), nil)
				where := map[bool]string{true: "k1", false: "[1]"}[kind == "map"]
				if !errors.Is(err, ErrElementsDiffer) || !strings.Contains(err.Error(), `attribute "`+name+`"`) || !strings.Contains(err.Error(), where) || !strings.Contains(err.Error(), second) {
					t.Errorf("%s with %s: %v", name, value, err)
				}
			}
		}
		for _, elements := range []string{`"a","b"`, `"a",null`, `{"x":1},{"x":2}`, ``} {
			name := "any_" + kind
			sent := `{"` + name + `":` + collection(name, split(elements)...) + `}`
			wire, err := encodeDynamicValue(block, json.RawMessage(sent))
			if err != nil {
				t.Errorf("%s: %v", sent, err)
				continue
			}
			back, err := decodeDynamicValue(block, wire, nil)
			if err != nil {
				t.Errorf("%s: %v", sent, err)
			} else if got := asJSON(t, back).(map[string]any)[name]; !reflect.DeepEqual(sorted(t, got), sorted(t, asJSON(t, []byte(sent)).(map[string]any)[name])) {
				t.Errorf("%s came back as %v", sent, got)
			}
		}
	}
	// Two lists in a list, each of one type, and not of the same.
	if _, err := encodeDynamicValue(block, json.RawMessage(`{"any_in_list":[["a"],[1]]}`)); !errors.Is(err, ErrElementsDiffer) {
		t.Errorf("lists of different types in a list: %v", err)
	}
	// In maps in a list the provider sees no difference.
	if _, err := encodeDynamicValue(block, json.RawMessage(`{"any_in_map":[{"a":"a"},{"a":1}]}`)); err != nil {
		t.Errorf("maps of different types in a list: %v", err)
	}
}

// split is the elements of a JSON list without its brackets.
func split(elements string) (out []string) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte("["+elements+"]"), &raw); err != nil {
		panic(err)
	}
	for _, r := range raw {
		out = append(out, string(r))
	}
	return out
}

// TestReadWire_LikeCty: what cty can read is read as cty reads it.
func TestReadWire_LikeCty(t *testing.T) {
	big, err := cty.ParseNumberVal("123456789012345678901234567890.5")
	if err != nil {
		t.Fatal(err)
	}
	object := cty.ObjectVal(map[string]cty.Value{"s": cty.StringVal("é"), "n": big, "no": cty.NullVal(cty.List(cty.Bool))})
	for _, v := range []cty.Value{
		cty.True, cty.StringVal(""), cty.Zero, cty.NumberIntVal(-7), cty.NumberIntVal(1 << 40), cty.NumberFloatVal(0.25), big,
		cty.NullVal(cty.String), object, cty.EmptyObjectVal, cty.EmptyTupleVal,
		cty.ListVal([]cty.Value{object, object}), cty.ListValEmpty(cty.Number), cty.NullVal(cty.Map(cty.String)),
		cty.SetVal([]cty.Value{cty.StringVal("b"), cty.StringVal("a"), cty.NullVal(cty.String)}), cty.SetVal([]cty.Value{object}), cty.SetValEmpty(cty.Bool),
		cty.MapVal(map[string]cty.Value{"": cty.Zero, "é": big}), cty.MapValEmpty(cty.String),
		cty.TupleVal([]cty.Value{cty.True, cty.ListVal([]cty.Value{cty.Zero})}),
	} {
		for _, ty := range []cty.Type{v.Type(), cty.DynamicPseudoType} {
			wire, err := ctymsgpack.Marshal(v, ty)
			if err != nil {
				t.Fatal(err)
			}
			want, err := ctymsgpack.Unmarshal(wire, ty)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := readWire(wire, ty); err != nil || !got.RawEquals(want) {
				t.Errorf("%#v is read as %#v, %v", v, got, err)
			}
		}
	}
}

// TestDecode_NeverPanics: whatever a provider answers, ubx has an error for it
// that says where, if it can't read it.
func TestDecode_NeverPanics(t *testing.T) {
	block := openBlock()
	block.Attributes = append(block.Attributes, Attribute{Name: "text", Type: json.RawMessage(`"string"`)}, Attribute{Name: "count", Type: json.RawMessage(`"number"`)}, Attribute{Name: "open", Type: json.RawMessage(`"dynamic"`)})
	names := map[string]bool{}
	for _, a := range block.Attributes {
		names[a.Name] = true
	}
	for _, b := range block.NestedBlocks {
		names[b.TypeName] = true
	}
	// with is an answer in which only name has something else than null.
	with := func(name string, value []byte) []byte {
		var out bytes.Buffer
		w := msgpack.NewEncoder(&out)
		_ = w.EncodeMapLen(len(names))
		for n := range names {
			_ = w.EncodeString(n)
			if n == name {
				out.Write(value)
			} else {
				_ = w.EncodeNil()
			}
		}
		return out.Bytes()
	}
	open := func(ty string, value ...byte) []byte {
		return append(append([]byte{0x92, 0xc4, byte(len(ty))}, ty...), value...)
	}
	for what, c := range map[string]struct {
		name  string
		value []byte
	}{
		"a list that claims to be endless":        {"attrs_list", []byte{0xdd, 0xff, 0xff, 0xff, 0xff}},
		"a map that claims to be endless":         {"attrs_map", []byte{0xdf, 0xff, 0xff, 0xff, 0xff}},
		"a set that claims to be endless":         {"any_set", []byte{0xdd, 0x7f, 0xff, 0xff, 0xff}},
		"text that claims to be endless":          {"text", []byte{0xdb, 0xff, 0xff, 0xff, 0xff}},
		"text for a list":                         {"attrs_list", []byte{0xa1, 'a'}},
		"a list for text":                         {"text", []byte{0x90}},
		"text for a number":                       {"count", []byte{0xa1, 'a'}},
		"an object without its attributes":        {"attrs_list", []byte{0x91, 0x80}},
		"an object with one attribute twice":      {"attrs_list", []byte{0x91, 0x82, 0xa4, 'n', 'a', 'm', 'e', 0xc0, 0xa4, 'n', 'a', 'm', 'e', 0xc0}},
		"an object with another attribute":        {"block_list", []byte{0x91, 0x82, 0xa4, 'n', 'a', 'm', 'e', 0xc0, 0xa4, 'm', 'o', 'r', 'e', 0xc0}},
		"an open value without a type":            {"open", []byte{0x91, 0xc0}},
		"an open value of no type":                {"open", open(`"nothing"`, 0xc0)},
		"an open value with a type that is wrong": {"open", open(`["object",{"a":"string"},["b"]]`, 0xc0)},
		"a number for a key":                      {"attrs_map", []byte{0x81, 0x01, 0xc0}},
		"an end in the middle":                    {"attrs_list", []byte{0x95}},
		"a value that isn't known":                {"attrs_list", []byte{0xd4, 0, 0}},
	} {
		if _, err := decodeDynamicValue(block, with(c.name, c.value), nil); err == nil {
			t.Errorf("%s was taken", what)
		} else if what != "an end in the middle" && !strings.Contains(err.Error(), c.name) {
			t.Errorf("%s: the error doesn't name %s: %v", what, c.name, err)
		} else if strings.Contains(err.Error(), "panic") {
			t.Errorf("%s: %v", what, err)
		}
	}
	// A type of the provider's own with open elements in it.
	mixed := append(open(`["list","dynamic"]`), 0x92)
	mixed = append(append(mixed, open(`"string"`, 0xa1, 'a')...), open(`"number"`, 0x01)...)
	if got, err := decodeDynamicValue(block, with("open", mixed), nil); err != nil || !strings.Contains(string(got), `"open":["a",1]`) {
		t.Errorf("%s, %v", got, err)
	}
	for _, name := range []string{"any_list", "any_set"} {
		value := append(append([]byte{0x92}, open(`"string"`, 0xa1, 'a')...), open(`"number"`, 0x01)...)
		if got, err := decodeDynamicValue(block, with(name, value), nil); err != nil || !strings.Contains(string(got), `"a"`) {
			t.Errorf("%s: %s, %v", name, got, err)
		}
	}
}
