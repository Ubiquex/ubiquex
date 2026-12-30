package provider

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// deepAttribute has three more in it at each of depth levels, each of them in
// another nesting mode, next to leaves of several types.
func deepAttribute(depth, seed int) *tfplugin6.Schema_Attribute {
	a := &tfplugin6.Schema_Attribute{
		Name: []string{"b", "a", "<é>", "e\u0301", "c_2"}[seed%5], Description: fmt.Sprintf("at depth %d, <%d>", depth, seed),
		Required: seed%4 == 0, Optional: seed%4 == 1, Computed: seed%3 == 0, Sensitive: seed%7 == 0,
	}
	leaves := []string{`"string"`, `"number"`, `"dynamic"`, `["list","string"]`, `["map",["object",{"z":"bool","b":"string"}]]`, `[ "set", "number" ]`}
	if depth == 0 {
		a.Type = []byte(leaves[seed%len(leaves)])
		return a
	}
	a.NestedType = &tfplugin6.Schema_Object{Nesting: []tfplugin6.Schema_Object_NestingMode{
		tfplugin6.Schema_Object_SINGLE, tfplugin6.Schema_Object_LIST, tfplugin6.Schema_Object_SET, tfplugin6.Schema_Object_MAP, 77}[seed%5]}
	for i, typ := range leaves {
		a.NestedType.Attributes = append(a.NestedType.Attributes, &tfplugin6.Schema_Attribute{Name: fmt.Sprintf("leaf%d", len(leaves)-i), Type: []byte(typ), Optional: i%2 == 0, Computed: i%2 == 1})
	}
	for i := range 3 {
		a.NestedType.Attributes = append(a.NestedType.Attributes, deepAttribute(depth-1, seed*3+i))
	}
	return a
}

// typeOnTheWire is a's type, made from the provider's answer for a alone. This
// is what ubx did for every attribute, and what every one still has to have.
func typeOnTheWire(t *testing.T, a *tfplugin6.Schema_Attribute) cty.Type {
	t.Helper()
	if a.NestedType == nil {
		ty, err := ctyjson.UnmarshalType(a.Type)
		if err != nil {
			t.Fatal(err)
		}
		return ty
	}
	atys := map[string]cty.Type{}
	for _, in := range a.NestedType.Attributes {
		atys[in.Name] = typeOnTheWire(t, in)
	}
	obj := cty.Object(atys)
	switch a.NestedType.Nesting {
	case tfplugin6.Schema_Object_LIST:
		return cty.List(obj)
	case tfplugin6.Schema_Object_SET:
		return cty.Set(obj)
	case tfplugin6.Schema_Object_MAP:
		return cty.Map(obj)
	}
	return obj
}

// TestSchema_DeepOneIsTheSame: every attribute of a deep schema has the type
// that the provider's answer gives it, to the byte, and all that the provider
// says of it.
func TestSchema_DeepOneIsTheSame(t *testing.T) {
	wire := &tfplugin6.Schema_Block{Attributes: []*tfplugin6.Schema_Attribute{deepAttribute(5, 1), deepAttribute(5, 2), deepAttribute(0, 5)}}
	wire.BlockTypes = []*tfplugin6.Schema_NestedBlock{{TypeName: "in", Nesting: tfplugin6.Schema_NestedBlock_LIST, Block: &tfplugin6.Schema_Block{Attributes: []*tfplugin6.Schema_Attribute{deepAttribute(3, 3)}}}}
	got, err := newReader().block(wire)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	var same func(at string, wire []*tfplugin6.Schema_Attribute, got []Attribute)
	same = func(at string, wire []*tfplugin6.Schema_Attribute, got []Attribute) {
		if len(got) != len(wire) {
			t.Fatalf("%s: %d attributes, want %d", at, len(got), len(wire))
		}
		for i, w := range wire {
			seen++
			g, at := got[i], at+"."+w.Name
			raw, err := g.TypeJSON()
			if err != nil {
				t.Fatalf("%s: %v", at, err)
			}
			ty, err := g.CtyType()
			if err != nil {
				t.Fatalf("%s: %v", at, err)
			}
			want := typeOnTheWire(t, w)
			wantRaw := []byte(w.Type)
			if w.NestedType != nil {
				if wantRaw, err = ctyjson.MarshalType(want); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(raw, wantRaw) || !ty.Equals(want) {
				t.Fatalf("%s: type %s, want %s", at, raw, wantRaw)
			}
			if g.Name != w.Name || g.Description != w.Description || g.Required != w.Required || g.Optional != w.Optional || g.Computed != w.Computed || g.Sensitive != w.Sensitive {
				t.Fatalf("%s: %+v", at, g)
			}
			same(at, w.GetNestedType().GetAttributes(), g.NestedAttributes)
		}
	}
	same("", wire.Attributes, got.Attributes)
	same("in", wire.BlockTypes[0].Block.Attributes, got.NestedBlocks[0].Block.Attributes)
	if seen < 2000 {
		t.Errorf("only %d attributes", seen)
	}
}

// TestSchema_DepthCostsNothing: an attribute costs as much to read at a depth of
// 200 as at the top. When its type was made again for everything around it, a
// schema of Azure took minutes.
func TestSchema_DepthCostsNothing(t *testing.T) {
	const n = 200
	flat, deep := &tfplugin6.Schema_Block{}, &tfplugin6.Schema_Attribute{Name: "a", Type: []byte(`"string"`)}
	for range n {
		one := &tfplugin6.Schema_Attribute{Name: "a", Type: []byte(`"string"`)}
		flat.Attributes = append(flat.Attributes, &tfplugin6.Schema_Attribute{Name: "a", NestedType: &tfplugin6.Schema_Object{Attributes: []*tfplugin6.Schema_Attribute{one}}})
		deep = &tfplugin6.Schema_Attribute{Name: "a", NestedType: &tfplugin6.Schema_Object{Attributes: []*tfplugin6.Schema_Attribute{deep}}}
	}
	atTop, atDepth := allocated(t, flat), allocated(t, &tfplugin6.Schema_Block{Attributes: []*tfplugin6.Schema_Attribute{deep}})
	if atDepth > 2*atTop {
		t.Errorf("%d attributes take %d bytes next to each other and %d inside each other", 2*n, atTop, atDepth)
	}
}

// allocated is how many bytes reading b takes.
func allocated(t *testing.T, b *tfplugin6.Schema_Block) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := newReader().block(b)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(got)
	return after.TotalAlloc - before.TotalAlloc
}

// TestSchema_EqualPartsAreOne: what two attributes have in them takes memory
// once if it is equal, and is told apart by whatever the provider says of any
// part of it.
func TestSchema_EqualPartsAreOne(t *testing.T) {
	part := func(change func(in, out *tfplugin6.Schema_Attribute)) *tfplugin6.Schema_Attribute {
		in := &tfplugin6.Schema_Attribute{Name: "in", Type: []byte(`"string"`), Description: "d", Optional: true}
		out := &tfplugin6.Schema_Attribute{Name: "out", Description: "e", NestedType: &tfplugin6.Schema_Object{Attributes: []*tfplugin6.Schema_Attribute{in}}}
		change(in, out)
		return &tfplugin6.Schema_Attribute{Name: "top", NestedType: &tfplugin6.Schema_Object{Attributes: []*tfplugin6.Schema_Attribute{out}}}
	}
	first := part(func(_, _ *tfplugin6.Schema_Attribute) {})
	for name, c := range map[string]struct {
		change func(in, out *tfplugin6.Schema_Attribute)
		one    bool
	}{
		"nothing":     {func(_, _ *tfplugin6.Schema_Attribute) {}, true},
		"name":        {func(in, _ *tfplugin6.Schema_Attribute) { in.Name = "on" }, false},
		"type":        {func(in, _ *tfplugin6.Schema_Attribute) { in.Type = []byte(`"number"`) }, false},
		"description": {func(in, _ *tfplugin6.Schema_Attribute) { in.Description = "other" }, false},
		"required":    {func(in, _ *tfplugin6.Schema_Attribute) { in.Required, in.Optional = true, false }, false},
		"optional":    {func(in, _ *tfplugin6.Schema_Attribute) { in.Optional = false }, false},
		"computed":    {func(in, _ *tfplugin6.Schema_Attribute) { in.Computed = true }, false},
		"sensitive":   {func(in, _ *tfplugin6.Schema_Attribute) { in.Sensitive = true }, false},
		"nesting":     {func(_, out *tfplugin6.Schema_Attribute) { out.NestedType.Nesting = tfplugin6.Schema_Object_LIST }, false},
		"one more": {func(in, out *tfplugin6.Schema_Attribute) {
			out.NestedType.Attributes = append(out.NestedType.Attributes, &tfplugin6.Schema_Attribute{Name: "more", Type: in.Type})
		}, false},
	} {
		got, err := newReader().block(&tfplugin6.Schema_Block{Attributes: []*tfplugin6.Schema_Attribute{first, part(c.change)}})
		if err != nil {
			t.Fatal(err)
		}
		if one := &got.Attributes[0].NestedAttributes[0] == &got.Attributes[1].NestedAttributes[0]; one != c.one {
			t.Errorf("%s: one is %v", name, one)
		}
	}
}
