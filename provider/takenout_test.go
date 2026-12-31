package provider

import (
	"encoding/json"
	"testing"

	"github.com/zclconf/go-cty/cty"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"
)

// TestEncodeUnknownAware_TakenOut: what the prior state has and the planned one
// doesn't is null, and what neither has is for the provider to decide. Inside of a
// block it is the same, by the element that it surely is (UBI-406).
func TestEncodeUnknownAware_TakenOut(t *testing.T) {
	str := json.RawMessage(`"string"`)
	inner := Block{Attributes: []Attribute{{Name: "name", Type: str, Optional: true}, {Name: "size", Type: str, Optional: true, Computed: true}}}
	block := Block{
		Attributes: []Attribute{{Name: "zone", Type: str, Optional: true, Computed: true}, {Name: "arn", Type: str, Computed: true}},
		NestedBlocks: []NestedBlock{
			{TypeName: "one", Nesting: NestingSingle, Block: inner}, {TypeName: "list", Nesting: NestingList, Block: inner},
			{TypeName: "set", Nesting: NestingSet, Block: inner}, {TypeName: "map", Nesting: NestingMap, Block: inner}},
	}
	ty, err := blockObjectType(block)
	if err != nil {
		t.Fatal(err)
	}
	const u = "(unknown)"
	var show func(v cty.Value) any
	show = func(v cty.Value) any {
		switch {
		case !v.IsKnown():
			return u
		case v.IsNull():
			return nil
		case v.Type() == cty.String:
			return v.AsString()
		case v.Type().IsListType(), v.Type().IsSetType():
			out := []any{}
			for _, el := range v.AsValueSlice() {
				out = append(out, show(el))
			}
			return out
		}
		out := map[string]any{}
		for k, el := range v.AsValueMap() {
			out[k] = show(el)
		}
		return out
	}
	for name, c := range map[string]struct{ was, planned, at, want string }{
		"a create":                          {`null`, `{}`, "zone", `"(unknown)"`},
		"no prior state":                    {``, `{}`, "zone", `"(unknown)"`},
		"taken out":                         {`{"zone":"z"}`, `{}`, "zone", `null`},
		"null before":                       {`{"zone":null}`, `{}`, "zone", `null`},
		"not in the state":                  {`{"zone":"z"}`, `{}`, "arn", `"(unknown)"`},
		"another value":                     {`{"zone":"z"}`, `{"zone":"y"}`, "zone", `"y"`},
		"in a block":                        {`{"one":{"name":"a","size":"1"}}`, `{"one":{"name":"a"}}`, "one", `{"name":"a","size":null}`},
		"a new block":                       {`{"one":null}`, `{"one":{"name":"a"}}`, "one", `{"name":"a","size":"(unknown)"}`},
		"a block that goes":                 {`{"one":{"name":"a","size":"1"}}`, `{}`, "one", `null`},
		"in a list, by name":                {`{"list":[{"name":"a","size":"1"},{"name":"b","size":"2"}]}`, `{"list":[{"name":"new"},{"name":"b"},{"name":"a","size":"1"}]}`, "list", `[{"name":"new","size":"(unknown)"},{"name":"b","size":null},{"name":"a","size":"1"}]`},
		"in one block without a list":       {`{"list":[{"name":"a","size":"1"}]}`, `{"list":{"name":"a"}}`, "list", `[{"name":"a","size":null}]`},
		"a list that goes":                  {`{"list":[{"name":"a","size":"1"}]}`, `{}`, "list", `[]`},
		"a list that has null in its place": {`{"list":[{"name":"a","size":"1"}]}`, `{"list":null}`, "list", `[]`},
		"in a set":                          {`{"set":[{"name":"a","size":"1"},{"name":"b","size":"2"}]}`, `{"set":[{"name":"b"},{"name":"a","size":"1"}]}`, "set", `[{"name":"a","size":"1"},{"name":"b","size":null}]`},
		"a set that goes":                   {`{"set":[{"name":"a","size":"1"}]}`, `{}`, "set", `[]`},
		"in a map":                          {`{"map":{"k":{"name":"a","size":"1"}}}`, `{"map":{"k":{"name":"a"},"l":{"name":"a"}}}`, "map", `{"k":{"name":"a","size":null},"l":{"name":"a","size":"(unknown)"}}`},
		"a map that goes":                   {`{"map":{"k":{"name":"a","size":"1"}}}`, `{}`, "map", `{}`},
	} {
		raw, err := encodeUnknownAwareDynamicValue(block, json.RawMessage(c.planned), json.RawMessage(c.was))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		v, err := ctymsgpack.Unmarshal(raw, ty)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got, _ := json.Marshal(show(v.GetAttr(c.at))); string(got) != c.want {
			t.Errorf("%s: %s was sent as %s, want %s", name, c.at, got, c.want)
		}
	}
}
