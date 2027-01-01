package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/provider"
)

// schemaOf is what schema answers for one type.
func schemaOf(t *testing.T, b provider.Block, in schemaToolInput) (schemaTypeJSON, string) {
	t.Helper()
	in.Type = "fake_large"
	out, err := describeType(schemaTypeJSON{Format: jsonFormatVersion, Stack: "payments", Provider: "fake", Type: in.Type, Secrets: []string{}},
		schemaLevel{attrs: b.Attributes, blocks: b.NestedBlocks, sens: provider.SensitivityOf("fake", in.Type, b)}, in, maxAnswer)
	if err != nil {
		t.Fatalf("%+v: %v", in, err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxAnswer {
		t.Fatalf("%+v: %d bytes", in, len(raw))
	}
	return out, string(raw)
}

var stringType = json.RawMessage(`"string"`)

// scalars are n attributes, of which some are required, some only the provider
// sets, and some are sensitive.
func scalars(name string, n int) []provider.Attribute {
	var out []provider.Attribute
	for i := range n {
		a := provider.Attribute{Name: fmt.Sprintf("%s_%02d", name, i), Type: stringType, Optional: true, Computed: i%3 == 0,
			Description: fmt.Sprintf("What %s number %d is for. It has a second sentence, which says more about it.", name, i)}
		switch i % 10 {
		case 4:
			a.Required, a.Optional, a.Computed = true, false, false
		case 5, 6:
			a.Optional, a.Computed = false, true
		case 7:
			a.Sensitive = true
		}
		out = append(out, a)
	}
	return out
}

func object(name string, nesting provider.NestingMode, in []provider.Attribute) provider.Attribute {
	return provider.Attribute{Name: name, Optional: true, Computed: true, Nesting: nesting, NestedAttributes: in, Description: "What " + name + " has."}
}

// largeBlock has thousands of attributes, no two of them the same, and everything
// that a schema can have.
func largeBlock() provider.Block {
	modes := []provider.NestingMode{provider.NestingSingle, provider.NestingList, provider.NestingSet, provider.NestingMap}
	var tree func(name string, deep int) []provider.Attribute
	tree = func(name string, deep int) []provider.Attribute {
		attrs := scalars(name, 11)
		if deep > 0 {
			for i := range 5 {
				in := fmt.Sprintf("%s%d", name, i)
				o := object(in, modes[i%4], tree(in, deep-1))
				o.Optional = i != 3
				attrs = append(attrs, o)
			}
		}
		return attrs
	}
	b := provider.Block{Attributes: tree("a", 4)}
	var fields []string
	for i := range 300 {
		fields = append(fields, fmt.Sprintf(`"field_%03d":["list",["object",{"x":"string","y":"number"}]]`, i))
	}
	b.Attributes = append(b.Attributes, provider.Attribute{Name: "typed", Optional: true, Type: json.RawMessage(`["map",["object",{` + strings.Join(fields, ",") + `}]]`)},
		provider.Attribute{Name: "small", Optional: true, Type: json.RawMessage(`["object",{"x":"string"}]`)})
	inner := provider.Block{Attributes: scalars("inner", 30)}
	b.NestedBlocks = []provider.NestedBlock{{TypeName: "rule", Nesting: provider.NestingList, MaxItems: 7,
		Block: provider.Block{Attributes: tree("r", 2), NestedBlocks: []provider.NestedBlock{{TypeName: "deeper", Nesting: provider.NestingSet, Block: inner}}}}}
	return b
}

// allOf lists what is in l, at any depth, as schema has to say it.
func allOf(l schemaLevel, out map[string]string) {
	for _, p := range l.parts() {
		in, ok := l.in(p)
		if p.block != nil {
			out[in.path] = fmt.Sprint("block ", nestingName(p.block.Nesting), p.block.MaxItems)
		} else {
			a := p.attr
			typ, _ := typeAround(a.Type)
			if a.Nesting != provider.NestingInvalid {
				typ = json.RawMessage(nestingName(a.Nesting))
			}
			_, sensitive, _ := l.sens.In(a.Name)
			out[in.path] = fmt.Sprintf("%s required=%t optional=%t computed=%t sensitive=%t", typ, a.Required && !p.owned, a.Optional && !p.owned, a.Computed || p.owned, sensitive)
		}
		if ok {
			allOf(in, out)
		}
	}
}

var saysWhereMore = regexp.MustCompile(`^(?:\d+ attributes?|\d+ more after (\S+?))(?:, path (\S+))?$`)

// walkSchema calls schema until nothing is left to ask for, with nothing to go by
// but what the answers say.
func walkSchema(t *testing.T, b provider.Block) (found map[string]string, calls int) {
	found = map[string]string{}
	var todo []schemaToolInput
	more := func(says string) {
		if says == "" {
			return
		}
		m := saysWhereMore.FindStringSubmatch(says)
		if m == nil {
			t.Fatalf("not_shown is %q", says)
		}
		todo = append(todo, schemaToolInput{After: m[1], Path: m[2], SetByProvider: true})
	}
	names := map[string]string{`"object"`: "single", `["list","object"]`: "list", `["set","object"]`: "set", `["map","object"]`: "map"}
	var attr func(path string, a schemaAttrJSON)
	attrs := func(path string, all []schemaAttrJSON) {
		for _, a := range all {
			attr(attrpath.Join(path, a.Name), a)
		}
	}
	attr = func(path string, a schemaAttrJSON) {
		typ, inType := typeAround(a.Type)
		if mode, ok := names[string(a.Type)]; ok && !strings.HasPrefix(path, "typed") && !strings.HasPrefix(path, "small") {
			typ = json.RawMessage(mode)
		}
		found[path] = fmt.Sprintf("%s required=%t optional=%t computed=%t sensitive=%t", typ, a.Required, a.Optional, a.Computed, a.Sensitive)
		if a.SameAs != "" {
			t.Errorf("%s is said to be as %s", path, a.SameAs)
		}
		allOf(schemaLevel{path: path, attrs: inType}, found)
		attrs(path, a.Nested)
		if a.SetByProvider != nil {
			raw, _ := json.Marshal(a.SetByProvider)
			var set []schemaAttrJSON
			if err := json.Unmarshal(raw, &set); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			attrs(path, set)
		}
		more(a.NotShown)
	}
	var block func(path string, b schemaBlockJSON)
	block = func(path string, b schemaBlockJSON) {
		attr(path, schemaAttrJSON{Nested: b.Attributes, schemaSetByProvider: b.schemaSetByProvider, NotShown: b.NotShown})
		delete(found, path)
		for _, nb := range b.Blocks {
			at := attrpath.Join(path, nb.Name)
			block(at, nb.Block)
			found[at] = fmt.Sprint("block ", nb.Nesting, nb.MaxItems)
		}
	}
	for todo = []schemaToolInput{{SetByProvider: true}}; len(todo) > 0; calls++ {
		in := todo[0]
		todo = todo[1:]
		out, _ := schemaOf(t, b, in)
		if out.Path != in.Path {
			t.Fatalf("%q is answered with %q", in.Path, out.Path)
		}
		switch {
		case out.Block != nil:
			block("", *out.Block)
		case out.NestedBlock != nil:
			block(in.Path, out.NestedBlock.Block)
			found[in.Path] = fmt.Sprint("block ", out.NestedBlock.Nesting, out.NestedBlock.MaxItems)
		default:
			attr(in.Path, *out.Attribute)
		}
	}
	return found, calls
}

// TestSchema_EverythingCanBeFound: with as many calls as it takes, and with the
// paths that the answers give, an agent finds all that a large type has, each with
// what the schema says of it.
func TestSchema_EverythingCanBeFound(t *testing.T) {
	b := largeBlock()
	want := map[string]string{}
	allOf(schemaLevel{attrs: b.Attributes, blocks: b.NestedBlocks, sens: provider.SensitivityOf("fake", "fake_large", b)}, want)
	got, calls := walkSchema(t, b)
	if len(want) < 9000 || calls < 10 {
		t.Errorf("%d places in %d calls: the type is too small for this test", len(want), calls)
	}
	wrong := 0
	for _, path := range slices.Sorted(maps.Keys(want)) {
		if got[path] != want[path] {
			if wrong++; wrong < 10 {
				t.Errorf("%s: %q, want %q", path, got[path], want[path])
			}
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d places, want %d", len(got), len(want))
	}

	// The first answer says that there is more, beside the place and at the top.
	first, raw := schemaOf(t, b, schemaToolInput{})
	if !strings.HasPrefix(first.Note, "Not all of it is here. ") || !strings.Contains(raw, "attributes, path a") {
		t.Errorf("note %q:\n%.600s", first.Note, raw)
	}
}

// TestSchema_Description: one attribute has all of its text, and in a long answer
// each has its first sentence.
func TestSchema_Description(t *testing.T) {
	b := largeBlock()
	b.Attributes[0].Description = "Short. " + strings.Repeat("Long and longer. ", 3000)
	out, _ := schemaOf(t, provider.Block{Attributes: b.Attributes[:2]}, schemaToolInput{})
	if got := out.Block.Attributes[0].Description; got != "Short. …" {
		t.Errorf("%q", got)
	}
	b.Attributes[0].Description = "Short. " + strings.Repeat("Long and longer. ", 100)
	if out, _ = schemaOf(t, b, schemaToolInput{Path: b.Attributes[0].Name}); out.Attribute.Description != b.Attributes[0].Description {
		t.Errorf("%q", out.Attribute.Description)
	}
	for in, want := range map[string]string{
		"One. Two.":                        "One. …",
		"A size, e.g. 10. Then.":           "A size, e.g. 10. …",
		"Version 1.2 of it":                "Version 1.2 of it",
		"No end here\n\nNext part":         "No end here …",
		strings.Repeat("worded ", 60):      strings.TrimSpace(strings.Repeat("worded ", 42)) + " …",
		"":                                 "",
		strings.Repeat("é", 200) + " more": "",
	} {
		got := firstSentence(in)
		if want == "" && in != "" {
			if !strings.HasSuffix(got, "é …") {
				t.Errorf("%q", got)
			}
		} else if got != want {
			t.Errorf("%q gives %q, want %q", in, got, want)
		}
	}
}

// likeAzure is a type in the shape of Azure's largest: a few objects that have each
// other in them, as deep as it goes until one would be in itself, where the
// provider ends it. The same attributes are one slice, as in a real schema.
func likeAzure(names int) provider.Block {
	seen := map[string][]provider.Attribute{}
	ref := scalars("ref", 8)
	var tree func(at int, around string) []provider.Attribute
	tree = func(at int, around string) []provider.Attribute {
		key := fmt.Sprint(at, around)
		if a, ok := seen[key]; ok {
			return a
		}
		attrs := append(scalars(fmt.Sprintf("o%d", at), 3), object("ref", provider.NestingSingle, ref))
		for i := range names {
			o := object(fmt.Sprintf("to_%d", i), provider.NestingSingle, nil)
			if mark := fmt.Sprintf("/%d/", i); strings.Contains(around, mark) {
				o.Nesting, o.Type = provider.NestingInvalid, json.RawMessage(`"dynamic"`)
			} else {
				parts := append(strings.FieldsFunc(around, func(r rune) bool { return r == '/' }), fmt.Sprint(i))
				slices.Sort(parts)
				o.NestedAttributes = tree(i, "/"+strings.Join(parts, "//")+"/")
			}
			attrs = append(attrs, o)
		}
		seen[key] = attrs
		return attrs
	}
	return provider.Block{Attributes: tree(names, "")}
}

// TestSchema_TheLargestType: an answer about a type with over a hundred thousand
// attributes fits, says how much is left out, and takes no time.
func TestSchema_TheLargestType(t *testing.T) {
	b := likeAzure(8)
	w := schemaWriter{below: map[*provider.Attribute]int{}}
	n := w.countAttrs(b.Attributes)
	if n < 500_000 {
		t.Fatalf("only %d attributes", n)
	}
	at := time.Now()
	out, raw := schemaOf(t, b, schemaToolInput{})
	if took := time.Since(at); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
	if len(out.Block.Attributes) != 4+8 || !strings.Contains(raw, `"same_as":"ref"`) || !strings.Contains(raw, " attributes, path to_") {
		t.Errorf("%d attributes at the top:\n%.900s", len(out.Block.Attributes), raw)
	}
	// What same_as names is described, and has the same in it.
	for _, m := range regexp.MustCompile(`"same_as":"([^"]+)"`).FindAllStringSubmatch(raw, -1) {
		if same, _ := schemaOf(t, b, schemaToolInput{Path: m[1]}); same.Attribute.SameAs != "" || len(same.Attribute.Nested) == 0 {
			t.Errorf("%s: %+v", m[1], same.Attribute)
		}
	}
}

// TestSchema_AnObjectInsideItself: it is described once, and the answer ends. No
// provider can send one, but nothing here should depend on that.
func TestSchema_AnObjectInsideItself(t *testing.T) {
	node := append(scalars("n", 8), object("next", provider.NestingList, nil))
	node[8].NestedAttributes = node
	b := provider.Block{Attributes: []provider.Attribute{object("tree", provider.NestingSingle, node)}}
	out, _ := schemaOf(t, b, schemaToolInput{})
	tree := out.Block.Attributes[0]
	next := tree.Nested[slices.IndexFunc(tree.Nested, func(a schemaAttrJSON) bool { return a.Name == "next" })]
	if next.SameAs != "tree" || next.Nested != nil || next.NotShown != "" {
		t.Errorf("%+v", next)
	}
	if out, _ = schemaOf(t, b, schemaToolInput{Path: "tree.next.next.0.next"}); len(out.Attribute.Nested) != len(tree.Nested) {
		t.Errorf("%+v", out.Attribute)
	}
	found, err := searchSchemas("payments", "number", []stackSchema{{Source: "fake", Schemas: &provider.Schemas{Resources: map[string]*provider.Schema{"fake_tree": {Block: b}}}}})
	if err != nil || found.ResourceTypesFound != 1 {
		t.Errorf("%+v, %v", found, err)
	}
}

// TestSchema_SetByProvider: what has to be set is first, then what can be, and what
// only the provider sets is named at the end. In such an object nothing is
// required.
func TestSchema_SetByProvider(t *testing.T) {
	status := object("status", provider.NestingSingle, []provider.Attribute{{Name: "phase", Type: stringType, Required: true}, {Name: "token", Type: stringType, Required: true, Sensitive: true}})
	status.Optional = false
	b := provider.Block{Attributes: []provider.Attribute{
		{Name: "arn", Type: stringType, Computed: true}, {Name: "beta", Type: stringType, Optional: true, Computed: true},
		{Name: "zone", Type: stringType, Required: true}, status, {Name: "alpha", Type: stringType, Optional: true},
	}}
	out, _ := schemaOf(t, b, schemaToolInput{})
	var names []string
	for _, a := range out.Block.Attributes {
		names = append(names, a.Name)
	}
	if got := strings.Join(names, " "); got != "zone alpha beta" {
		t.Errorf("%s", got)
	}
	if got := fmt.Sprint(out.Block.SetByProvider, out.Block.SetByProviderSensitive); got != "[arn status] [status.token]" {
		t.Errorf("%s", got)
	}
	_, raw := schemaOf(t, b, schemaToolInput{SetByProvider: true})
	for _, want := range []string{`"set_by_provider":[{"name":"arn","type":"string","computed":true},{"name":"status","type":"object","computed":true`,
		`"nested":[{"name":"phase","type":"string","computed":true},{"name":"token","type":"string","computed":true,"sensitive":true}]`} {
		if !strings.Contains(raw, want) {
			t.Errorf("no %s in %s", want, raw)
		}
	}
	if out, raw = schemaOf(t, b, schemaToolInput{Path: "status"}); len(out.Attribute.Nested) != 2 || strings.Contains(raw, "required") {
		t.Errorf("%s", raw)
	}
}

// TestSchema_SaysWhatIsSensitiveWhereItEnds: an object that is not shown names what
// is sensitive in it, and what comes after the last one that fits does too.
func TestSchema_SaysWhatIsSensitiveWhereItEnds(t *testing.T) {
	b := largeBlock()
	out, _ := schemaOf(t, b, schemaToolInput{})
	closed := 0
	var look func(path string, all []schemaAttrJSON)
	look = func(path string, all []schemaAttrJSON) {
		for _, a := range all {
			at := attrpath.Join(path, a.Name)
			if a.NotShown != "" && at != "typed" {
				closed++
				if len(a.SensitiveParts) == 0 || !strings.HasSuffix(a.SensitiveParts[0], "_07") {
					t.Errorf("%s says %q, and of what is sensitive %q", at, a.NotShown, a.SensitiveParts)
				}
			}
			look(at, a.Nested)
		}
	}
	look("", out.Block.Attributes)
	if closed == 0 {
		t.Error("nothing is closed")
	}

	many := object("many", provider.NestingSingle, scalars("s", 1500))
	out, _ = schemaOf(t, provider.Block{Attributes: []provider.Attribute{many}}, schemaToolInput{Path: "many"})
	if a := out.Attribute; !strings.Contains(a.NotShown, " more after s_") || len(a.SensitiveParts) != sensitiveListed+1 || !strings.HasPrefix(a.SensitiveParts[sensitiveListed], "and ") {
		t.Errorf("%q, %q", a.NotShown, a.SensitiveParts)
	}

	// In something that is sensitive as a whole, each part is.
	secret := object("secret", provider.NestingSingle, []provider.Attribute{object("in", provider.NestingSingle, []provider.Attribute{{Name: "x", Type: stringType, Optional: true}})})
	secret.Sensitive = true
	if out, _ = schemaOf(t, provider.Block{Attributes: []provider.Attribute{secret}}, schemaToolInput{Path: "secret.in.x"}); !out.Attribute.Sensitive {
		t.Errorf("%+v", out.Attribute)
	}
}

// TestSchema_PathErrors: a path that isn't there is answered with what there is at
// the last place that is.
func TestSchema_PathErrors(t *testing.T) {
	b := largeBlock()
	for in, want := range map[schemaToolInput]string{
		{Path: "a0.a01.nope.x"}:      `there is no a0.a01.nope.x: a0.a01 has no "nope". It has a01_04, a010, a011, `,
		{Path: "nope"}:               `there is no nope: The type has no "nope". It has a_04, `,
		{Path: "a0.a0_00.x"}:         `there is no a0.a0_00.x: a0.a0_00 has no attributes in it`,
		{Path: "a0", After: "nope"}:  `there is no "nope" here to go on after`,
		{Path: "a0."}:                ``,
		{Path: "rule.0.deeper.nope"}: `rule.deeper has no "nope". It has inner_04, `,
	} {
		_, err := describeType(schemaTypeJSON{}, schemaLevel{attrs: b.Attributes, blocks: b.NestedBlocks}, in, maxAnswer)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v", in, err)
		}
	}
}

// TestSchema_Search: a type is found by its name, by its description and by what
// its attributes say, the best first. If the list of types is too long, there are
// the numbers of them.
func TestSchema_Search(t *testing.T) {
	block := func(says string, attrs ...string) *provider.Schema {
		b := provider.Block{Description: says}
		for i, a := range attrs {
			b.Attributes = append(b.Attributes, provider.Attribute{Name: fmt.Sprintf("x%d", i), Description: a, Optional: true})
		}
		return &provider.Schema{Block: b}
	}
	resources := map[string]*provider.Schema{
		"cloud_web_site":               block("", "The plan that it runs on.", "Configuration of an App Service app."),
		"cloud_app_queue":              block("", "The service that sends it."),
		"cloud_network_vnet":           block("A virtual network. It has subnets."),
		"cloud_network_loadbalancer":   block(""),
		"cloud_network_virtual_router": block(""),
		"cloud_cosmosdb_account":       block("An account of the formerly DocumentDB."),
		"cloud_cosmosdb_container":     block("A container within a Cosmos DB account."),
	}
	for i := range 3000 {
		resources[fmt.Sprintf("cloud_filler_with_a_long_name_%04d", i)] = block("")
	}
	loaded := []stackSchema{{Source: "cloud", Schemas: &provider.Schemas{Resources: resources, DataSources: map[string]*provider.Schema{"cloud_web_sites": block("", "An App Service app.")}}}}
	for search, want := range map[string]string{"app service": "cloud_web_site", "Virtual Networks": "cloud_network_vnet", "load balancer": "cloud_network_loadbalancer", "router": "cloud_network_virtual_router", "cosmos db account": "cloud_cosmosdb_account"} {
		out, err := searchSchemas("payments", search, loaded)
		if err != nil || len(out.ResourceTypes) == 0 || out.ResourceTypes[0].Type != want {
			t.Errorf("%s: %+v, %v", search, out.ResourceTypes, err)
		}
	}
	out, err := searchSchemas("payments", "app service", loaded)
	if err != nil || out.ResourceTypesFound != 2 || out.ResourceTypes[0].Says != "x1: Configuration of an App Service app." {
		t.Errorf("%+v, %v", out, err)
	}
	if out, err = searchSchemas("payments", "filler", loaded); err != nil || out.ResourceTypesFound != 3000 || len(out.ResourceTypes) != foundTypes || !strings.HasPrefix(out.Next, "Only the best are here") {
		t.Errorf("%+v, %v", out, err)
	}
	if out, err = searchSchemas("payments", "zebra", loaded); err != nil || out.ResourceTypes == nil || !strings.HasPrefix(out.Next, "Nothing has any of these words") {
		t.Errorf("%+v, %v", out, err)
	}
	if _, err = searchSchemas("payments", " - ", loaded); err == nil {
		t.Error("no words, and no error")
	}

	list := schemaListJSON{Format: 1, Stack: "payments", Providers: []schemaProviderJSON{{Source: "cloud", ResourceTypes: sortedSchemaKeys(resources)}}, Secrets: []string{"pw"}}
	raw, err := fitAnswer(list, placeInput{}, maxAnswer)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"resource_type_count":3007`, "Call schema with search", `"secrets":["pw"]`} {
		if !strings.Contains(string(raw), want) || strings.Contains(string(raw), "filler") {
			t.Errorf("no %s in %s", want, raw)
		}
	}
}

// TestSchema_Inputs: what does not go together is refused, and a search goes
// through the tool as the rest does.
func TestSchema_Inputs(t *testing.T) {
	root, _ := servedFixtureStack(t)
	session := connectMCPTestClientServing(t, root)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"path": "name"}, "give type with them"},
		{map[string]any{"type": "fake_widget", "search": "widget"}, "Give only one of them"},
		{map[string]any{"type": "fake_widget", "path": "nope"}, `has no "nope"`},
		{map[string]any{"provider": "nope"}, `no provider "nope"`},
	} {
		c.args["stack"] = "payments"
		if msg := callToolError(t, session, "schema", c.args); !strings.Contains(msg, c.want) {
			t.Errorf("%v: %s", c.args, msg)
		}
	}
	var found schemaSearchJSON
	callToolJSON(t, session, "schema", map[string]any{"stack": "payments", "search": "widgets"}, &found)
	if len(found.ResourceTypes) == 0 || found.ResourceTypes[0].Type != "fake_widget" {
		t.Errorf("%+v", found)
	}
}
