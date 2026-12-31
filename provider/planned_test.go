package provider

import (
	"encoding/json"
	"slices"
	"testing"
)

func fixedBlock() Block {
	str := []byte(`"string"`)
	return Block{
		Attributes: []Attribute{{Name: "id", Type: str, Computed: true}, {Name: "name", Type: str, Optional: true}, {Name: "count", Type: []byte(`"number"`), Optional: true, Sensitive: true},
			{Name: "password", Type: str, Optional: true, Sensitive: true}, {Name: "tags", Type: []byte(`["map","string"]`), Optional: true}, {Name: "zones", Type: []byte(`["set","string"]`), Optional: true}},
		NestedBlocks: []NestedBlock{{TypeName: "disk", Nesting: NestingList, Block: Block{Attributes: []Attribute{{Name: "size", Type: []byte(`"number"`), Optional: true}, {Name: "key", Type: str, Optional: true, Sensitive: true}}}}},
	}
}

func at(keys ...any) []step {
	var out []step
	for _, k := range keys {
		if i, ok := k.(int); ok {
			out = append(out, step{index: int64(i), inOrder: true})
		} else {
			out = append(out, step{key: k.(string)})
		}
	}
	return out
}

// TestPlanOf: only what the provider names and the change changes needs a new
// resource.
func TestPlanOf(t *testing.T) {
	prior := `{"id":"i","name":"a","tags":{"a.b":"1"},"zones":["x"],"disk":[{"size":1}]}`
	for name, tc := range map[string]struct {
		planned      string
		path         []step
		want, unsure []string
	}{
		"changed":             {`{"id":"i","name":"b"}`, at("name"), []string{"name"}, nil},
		"as it was":           {prior, at("name"), nil, nil},
		"taken out":           {`{"id":"i"}`, at("name"), []string{"name"}, nil},
		"was not there":       {`{"id":"i","name":"a"}`, at("count"), nil, nil},
		"not known":           {`{"id":"i","name":{"$computed":{}}}`, at("name"), nil, []string{"name"}},
		"not all known":       {`{"id":"i","disk":[{"size":1,"key":{"$computed":{}}}]}`, at("disk"), nil, []string{"disk"}},
		"known to differ":     {`{"id":"i","disk":[{"size":2,"key":{"$computed":{}}}]}`, at("disk"), []string{"disk"}, nil},
		"a key of a map":      {`{"id":"i","tags":{"a.b":"2"}}`, at("tags", "a.b"), []string{`tags["a.b"]`}, nil},
		"another key":         {`{"id":"i","tags":{"a.b":"1","c":"2"}}`, at("tags", "a.b"), nil, nil},
		"an element":          {`{"id":"i","disk":[{"size":2}]}`, at("disk", 0, "size"), []string{"disk.0.size"}, nil},
		"an element more":     {`{"id":"i","disk":[{"size":1},{"size":2}]}`, at("disk", 1, "size"), []string{"disk.1.size"}, nil},
		"in a set":            {`{"id":"i","zones":["y"]}`, at("zones", 0), []string{"zones.0"}, nil},
		"in a set, as it was": {prior, at("zones", 0), nil, nil},
		"no such attribute":   {prior, at("other"), nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			block := fixedBlock()
			was, err := encodeDynamicValue(block, json.RawMessage(prior))
			if err != nil {
				t.Fatal(err)
			}
			is, err := encodeUnknownAwareDynamicValue(block, json.RawMessage(tc.planned), json.RawMessage(prior))
			if err != nil {
				t.Fatal(err)
			}
			plan, err := planOf(block, was, is, is, nil, [][]step{tc.path})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(plan.Replace, tc.want) || !slices.Equal(plan.Unknown, tc.unsure) {
				t.Errorf("replace %q, unknown %q", plan.Replace, plan.Unknown)
			}
		})
	}
}

// TestPlanOf_ACreateAndADestroy need no new resource, whatever is named.
func TestPlanOf_ACreateAndADestroy(t *testing.T) {
	block := fixedBlock()
	null, _ := encodeDynamicValue(block, json.RawMessage("null"))
	some, _ := encodeDynamicValue(block, json.RawMessage(`{"name":"a"}`))
	for _, change := range [][2][]byte{{null, some}, {some, null}} {
		plan, err := planOf(block, change[0], change[1], change[1], []byte("p"), [][]step{at("name")})
		if err != nil || len(plan.Replace)+len(plan.Unknown) > 0 || string(plan.Private) != "p" {
			t.Errorf("%+v, %v", plan, err)
		}
	}
}

// TestStandIns: the same text stands for the same secret, and one that the change
// sets is unknown. What the ledger has and the schema doesn't any more is left out.
func TestStandIns(t *testing.T) {
	hash := func(s string) string { return `{"$redacted":{"sha256_salted":"` + s + `"}}` }
	prior := `{"gone":1,"name":"a","count":` + hash("n") + `,"password":` + hash("p") + `,"disk":[{"key":` + hash("k") + `}]}`
	planned := `{"gone":1,"name":{"$computed":{"from":"s.t.n.id"}},"count":` + hash("n") + `,"password":{"$secret":{"name":"new"}},"disk":[{"key":` + hash("k") + `}]}`
	was, is, made, stood, err := StandIns(fixedBlock(), json.RawMessage(prior), json.RawMessage(planned))
	if err != nil {
		t.Fatal(err)
	}
	var before, after map[string]any
	if json.Unmarshal(was, &before) != nil || json.Unmarshal(is, &after) != nil {
		t.Fatalf("%s, %s", was, is)
	}
	key := func(state map[string]any) any { return state["disk"].([]any)[0].(map[string]any)["key"] }
	if s, ok := key(before).(string); !ok || s != key(after) || s == before["password"] {
		t.Errorf("%s, %s", was, is)
	}
	if _, there := after["gone"]; there || !isComputedMarker(after["password"]) || !isComputedMarker(after["count"]) || before["count"] != nil {
		t.Errorf("%s, %s", was, is)
	}
	if !stood || !slices.Equal(made, []string{"name"}) {
		t.Errorf("stood %v, made %q", stood, made)
	}
}
