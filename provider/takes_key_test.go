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
