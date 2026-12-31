package provider

import (
	"encoding/json"
	"testing"

	"github.com/ubiquex/ubiquex/internal/attrplace"
)

// TestPlace: a place has the flags of the attribute it is, and not of the one that
// it is in. The key of a map, and what a value has that the schema only has a type
// for, have those of the attribute they are in.
func TestPlace(t *testing.T) {
	parts := []Attribute{
		{Name: "author", Optional: true},
		{Name: "either", Optional: true, Computed: true},
		{Name: "made", Computed: true},
		{Name: "needed", Required: true},
		{Name: "tags", Optional: true, Computed: true, Type: json.RawMessage(`["map","string"]`)},
	}
	s := &Schema{Block: Block{
		Attributes: append([]Attribute{
			{Name: "object", Optional: true, Computed: true, Nesting: NestingSingle, NestedAttributes: parts},
			{Name: "list", Optional: true, Nesting: NestingList, NestedAttributes: parts},
			{Name: "keyed", Optional: true, Nesting: NestingMap, NestedAttributes: parts},
			{Name: "all", Computed: true, Nesting: NestingSingle, NestedAttributes: parts},
			{Name: "typed", Optional: true, Type: json.RawMessage(`["set",["object",{"names":["list","string"]}]]`)},
			{Name: "open", Optional: true, Computed: true, Type: json.RawMessage(`"dynamic"`)},
		}, parts...),
		NestedBlocks: []NestedBlock{{TypeName: "login", Nesting: NestingSet, Block: Block{Attributes: parts}}},
	}}
	type place = attrplace.Place
	author, either, made := place{Named: true}, place{Named: true, Computed: true}, place{Named: true, Computed: true, Owned: true}
	for path, want := range map[string]place{
		"author": author, "either": either, "made": made, "needed": {Named: true, Required: true},
		"object": either, "object.author": author, "object.either": either, "object.made": made, "object.needed": {Named: true, Required: true},
		"object.tags": either, "object.tags.k": {Computed: true}, `object.tags["a.b"]`: {Computed: true},
		"list": {Named: true, Many: true}, "list.0": {}, "list.0.author": author, "list.12.either": either, "list.0.tags.0": {Computed: true},
		"keyed.author": {}, "keyed.author.either": either, "keyed.0.made": made,
		"all": made, "all.author": {Named: true, Owned: true}, "all.tags.k": {Computed: true, Owned: true},
		"typed": {Named: true, Many: true, Set: true}, "typed.0": {}, "typed.0.names": {Many: true}, "typed.0.names.0": {},
		"open.any.thing": {Computed: true},
		"login":          {Named: true, Many: true, Set: true}, "login.0.either": either, "login.either": either,
		"none": {}, "object.none": {}, "": {},
	} {
		if got := s.Place(path); got != want {
			t.Errorf("%s: %+v, want %+v", path, got, want)
		}
	}
	if got := (*Schema)(nil).Place("either"); got != (place{}) {
		t.Errorf("no schema: %+v", got)
	}
}
