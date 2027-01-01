package provider

import "testing"

func TestTakesKey(t *testing.T) {
	inner := Block{Attributes: []Attribute{{Name: "token", Type: []byte(`"string"`)}, {Name: "any", Type: []byte(`"dynamic"`)}}}
	s := &Schema{Block: Block{
		Attributes: []Attribute{
			{Name: "note", Type: []byte(`"string"`)},
			{Name: "ports", Type: []byte(`["list","number"]`)},
			{Name: "tags", Type: []byte(`["map","string"]`)},
			{Name: "groups", Type: []byte(`["map",["map","string"]]`)},
			{Name: "body", Type: []byte(`"dynamic"`)},
			{Name: "schema", Type: []byte(`["object",{"$ref":"string","type":"string"}]`)},
		},
		NestedBlocks: []NestedBlock{{TypeName: "login", Nesting: NestingList, Block: inner}, {TypeName: "named", Nesting: NestingMap, Block: inner}},
	}}
	for path, want := range map[string]bool{
		"": false, "note": false, "ports": false, "ports.0": false, "tags": true, "tags.a": false, `tags["a.b"]`: false,
		"groups": true, "groups.a": true, "groups.a.b": false, "body": true, "body.a.b.0": true, "schema": true, "schema.type": false,
		"login": false, "login.0": false, "login.0.token": false, "login.token": false, "login.0.any": true, "login.any.x": true,
		"named": true, "named.k": false, "named.k.token": false, "named.k.any": true,
		"none": true, "note.a": true, "a[": true,
	} {
		if got := s.TakesKey(path, "$ref"); got != want {
			t.Errorf("%q: %v", path, got)
		}
	}
	if !(*Schema)(nil).TakesKey("note", "$ref") {
		t.Error("no schema")
	}
}

// TestWhatAPlaceHas: IsText and CanLack, for a $join and for a lookup (UBI-429).
func TestWhatAPlaceHas(t *testing.T) {
	str := []byte(`"string"`)
	s := &Schema{Block: Block{
		Attributes: []Attribute{
			{Name: "role", Type: str, Required: true}, {Name: "id", Type: str, Computed: true}, {Name: "zone", Type: str, Optional: true, Computed: true},
			{Name: "ports", Type: []byte(`["list","number"]`), Optional: true}, {Name: "any", Type: []byte(`"dynamic"`), Required: true},
			{Name: "condition", Nesting: NestingSingle, Optional: true, NestedAttributes: []Attribute{{Name: "title", Type: str, Required: true}}},
			{Name: "metadata", Nesting: NestingSingle, Required: true, NestedAttributes: []Attribute{{Name: "name", Type: str, Required: true}, {Name: "note", Type: str, Optional: true}}},
		},
		NestedBlocks: []NestedBlock{{TypeName: "login", Nesting: NestingList, Block: Block{Attributes: []Attribute{{Name: "user", Type: str, Optional: true}}}}},
	}}
	for path, want := range map[string]struct{ text, lack bool }{
		"role": {true, false}, "id": {true, false}, "zone": {true, false}, "ports": {false, true}, "ports.0": {true, true}, "any": {true, false},
		"condition": {false, true}, "condition.title": {true, true}, "metadata": {false, false}, "metadata.name": {true, false}, "metadata.note": {true, true},
		"login": {false, false}, "login.0.user": {true, false}, "none": {true, false}, "a[": {true, false},
	} {
		if text, lack := s.IsText(path), s.CanLack(path); text != want.text || lack != want.lack {
			t.Errorf("%q: text %v, can lack %v", path, text, lack)
		}
	}
	if none := (*Schema)(nil); !none.IsText("a") || none.CanLack("a") {
		t.Error("no schema")
	}
}
