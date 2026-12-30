package provider

import "testing"

func TestIsComputedAt(t *testing.T) {
	parts := []Attribute{{Name: "token"}, {Name: "made", Computed: true}}
	s := &Schema{Block: Block{
		Attributes: []Attribute{
			{Name: "password", Optional: true},
			{Name: "key", Optional: true, Computed: true},
			{Name: "keyed", Nesting: NestingMap, NestedAttributes: parts},
			{Name: "all", Computed: true, Nesting: NestingSingle, NestedAttributes: parts},
		},
		NestedBlocks: []NestedBlock{{TypeName: "login", Nesting: NestingList, Block: Block{Attributes: parts}}},
	}}
	for path, want := range map[string]bool{
		"password": false, "key": true, "key.a.b": true, "none": false,
		"login.0.token": false, "login.0.made": true,
		"keyed.token.token": false, "keyed.made.token": false, "keyed.k.made": true,
		"all.token": true,
	} {
		if got := s.IsComputedAt(path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
	if (*Schema)(nil).IsComputedAt("key") {
		t.Error("no schema")
	}
}
