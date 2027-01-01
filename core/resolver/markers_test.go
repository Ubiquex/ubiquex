package resolver

import (
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-374. The rule for what is ubx's and what is a document's is at the top of
// markers.go.

// stringNote is a schema that takes a string at note, and no object.
type stringNote struct{ prefixSchema }

func (stringNote) TakesKey(_, path, _ string) bool { return path != "note" }

func resolveMarkers(t *testing.T, config string) (*core.Proposal, error) {
	t.Helper()
	return Resolve(core.Open(t.TempDir()), singleProvider(stringNote{secretSchema()}), intentFile("payments",
		ri("aws_vpc", "main", OpCreate, `{"cidr":"10.0.0.0/16"}`),
		ri("aws_db_instance", "db", OpCreate, config)), nil, WithSecrets([]string{"db_password"}))
}

func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestResolve_MalformedMarkers: every wrong form, wherever it is, is refused
// with the attribute it is in and the right form.
func TestResolve_MalformedMarkers(t *testing.T) {
	const (
		right     = `Write {"$ref": {"to": "payments.aws_vpc.main.cidr"}}`
		attribute = `Write {"$ref": {"to": "payments.aws_vpc.main.<attribute>"}}`
		noAddress = `Write {"$ref": {"to": "<stack>.<type>.<name>.<attribute>"}}`
		cross     = `Write {"$cross": {"ledger_dir": "<ledger>", "to": "network.aws_vpc.main.id"}}`
		noCross   = `Write {"$cross": {"ledger_dir": "<ledger>", "to": "<stack>.<type>.<name>.<attribute>"}}`
	)
	forms := []struct{ marker, says string }{
		// Something else in place of the object.
		{`{"$ref":"payments.aws_vpc.main.cdir"}`, `Write {"$ref": {"to": "payments.aws_vpc.main.cdir"}}`}, // TestResolve_ShortForm has the one that is there
		{`{"$ref":"payments.aws_vpc.other.cidr"}`, `Write {"$ref": {"to": "payments.aws_vpc.other.cidr"}}`},
		{`{"$ref":" payments.aws_vpc.main.cidr "}`, right},
		{`{"$ref":"aws_vpc.main.cidr"}`, right},
		{`{"$ref":"aws_vpc.main"}`, attribute},
		{`{"$ref":"payments.aws_vpc.main"}`, attribute},
		{`{"$ref":"payments.aws_vcp.main.cidr"}`, `Write {"$ref": {"to": "payments.aws_vcp.main.cidr"}}`},
		{`{"$ref":"aws_vpc.main.json"}`, `Write {"$ref": {"to": "payments.aws_vpc.main.json"}}`},
		{`{"$ref":"network.aws_vpc.main.id"}`, cross},
		{`{"$ref":["payments.aws_vpc.main.cidr"]}`, noAddress},
		{`{"$ref":7}`, noAddress}, {`{"$ref":true}`, noAddress}, {`{"$ref":null}`, noAddress},
		{`{"$cross":"network.aws_vpc.main.id"}`, cross},
		{`{"$cross":["network.aws_vpc.main.id"]}`, noCross},
		// Something beside the marker.
		{`{"$ref":{"to":"payments.aws_vpc.main.cidr"},"x":"y"}`, right},
		{`{"$ref":"payments.aws_vpc.main.cidr","x":"y"}`, right},
		{`{"$cross":{"to":"network.aws_vpc.main.id","stack":"network"},"x":"y"}`, cross},
		// A missing, misspelled or extra field.
		{`{"$ref":{}}`, noAddress},
		{`{"$ref":{"target":"payments.aws_vpc.main.cidr"}}`, right},
		{`{"$ref":{"target":"payments.aws_vpc.main.cidr"},"x":"y"}`, right},
		{`{"$ref":{"To":"payments.aws_vpc.main.cidr"}}`, right},
		{`{"$ref":{"to":"payments.aws_vpc.main.cidr","as":"string"}}`, right},
		{`{"$ref":{"to":["payments.aws_vpc.main.cidr"]}}`, noAddress},
		{`{"$cross":{"to":"network.aws_vpc.main.id"}}`, cross},
		{`{"$cross":{"to":"network.aws_vpc.main.id","stack":"network","ledger_dir":"../network"}}`, cross},
		{`{"$cross":{"to":"network.aws_vpc.main.id","ledger":"../network"}}`, cross},
		{`{"$cross":{"stack":"network"}}`, noCross},
		// An empty target, or one that is no attribute.
		{`{"$ref":""}`, noAddress}, {`{"$ref":{"to":""}}`, noAddress},
		{`{"$ref":{"to":"payments.aws_vpc.main"}}`, attribute},
		{`{"$ref":{"to":"aws_vpc.main.cidr"}}`, right},
		{`{"$ref":{"to":"aws_vpc.main.tags.env"}}`, `Write {"$ref": {"to": "payments.aws_vpc.main.tags.env"}}`},
		{`{"$cross":{"to":"","stack":"network"}}`, noCross},
		{`{"$ref":{"to":"payments.aws_vpc.main.tags..x"}}`, attribute},
		{`{"$ref":"payments.aws_vpc.main.tags[\"a.b/c\"]"}`, `Write {"$ref": {"to": "payments.aws_vpc.main.tags[\"a.b/c\"]"}}`},
		{`{"$ref":"payments.aws_vpc.main.a <b> c"}`, attribute},
		// What only ubx writes.
		{`{"$computed":{"from":"payments.aws_vpc.main.cidr"}}`, "write " + right[len("Write "):]},
		{`{"$computed":"payments.aws_vpc.main.cidr"}`, "write " + right[len("Write "):]},
		{`{"$computed":true}`, "write " + noAddress[len("Write "):]},
		{`{"$ephemeral":true}`, "Write the value, or leave the attribute out"},
		{`{"$ephemeral":{"a":1}}`, "Write the value, or leave the attribute out"},
		// A string with a marker's name in front.
		{quoted("$ref:payments.aws_vpc.main.cidr"), right},
		{quoted("$cross:network.aws_vpc.main.id"), cross},
	}
	places := []struct{ name, config, at string }{
		{"at the top", `{"vpc":%}`, "vpc: "},
		{"in a map", `{"tags":{"a.b":{"c":%}}}`, `tags["a.b"].c: `},
		{"in a list", `{"list":[1,{"c":[%]}]}`, "list.1.c.0: "},
		{"in properties", `{"properties":{"c":%}}`, "properties.c: "},
	}
	for _, f := range forms {
		for _, p := range places {
			refusedMarker(t, p.name, strings.Replace(p.config, "%", f.marker, 1), p.at, f.says)
		}
		inJSON := `{"policy":` + quoted(`{"n":1,"Statement":[{"Resource":`+f.marker+`}]}`) + `}`
		refusedMarker(t, "in a JSON string", inJSON, "policy, in its JSON at Statement.0.Resource: ", f.says)
		again := `{"policy":` + quoted(`{"a":`+quoted(`{"b":`+f.marker+`}`)+`}`) + `}`
		refusedMarker(t, "in a JSON string in one", again, "policy, in its JSON at a.b: ", f.says)
	}
	refusedMarker(t, "the short form in JSON in JSON", `{"policy":`+quoted(`{"a":`+quoted(`{"b":{"$ref":"payments.aws_vpc.main.cidr"}}`)+`}`)+`}`, "policy, in its JSON at a.b: ", right)
	// The config itself, and where the provider takes nothing but a string.
	refusedMarker(t, "the config", `{"$ref":"payments.aws_vpc.main.cidr"}`, "its config: ", right)
	refusedMarker(t, "a plain value", `{"note":{"$ref":"main-vpc"}}`, "note: ", noAddress)
	refusedMarker(t, "a plain value", `{"note":{"$ref":"#/a","b":1}}`, "note: ", noAddress)
	refusedMarker(t, "a secret in a JSON string", `{"policy":"{\"p\":{\"$secret\":\"db_password\"}}"}`, "policy, in its JSON at p: ", "a secret can't be in a JSON string")
}

func refusedMarker(t *testing.T, name, config, at, says string) {
	t.Helper()
	p, err := resolveMarkers(t, config)
	if err == nil {
		t.Errorf("%s: %s is planned as %s", name, config, p.Delta.Creates[1])
		return
	}
	if !errors.Is(err, ErrMarkerShape) && !errors.Is(err, ErrMarkerStringLiteral) && !errors.Is(err, ErrSecretShape) {
		t.Errorf("%s: %s: %v", name, config, err)
	}
	for _, want := range []string{"payments.aws_db_instance.db: " + at, says} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %s: does not say %s: %v", name, config, want, err)
		}
	}
}

// TestResolve_MalformedMarkers_AllAtOnce: one refusal has all of them, with
// what is wrong with the secrets, also in what a data source looks up.
func TestResolve_MalformedMarkers_AllAtOnce(t *testing.T) {
	schema := secretSchema()
	schema.types["data_fake_widget"] = true
	schema.sensitive["data_fake_widget.token"] = true
	intent := intentFile("payments",
		ri("aws_vpc", "main", OpCreate, `{"a":{"$ref":"aws_db_instance.db.id"},"b":{"$ephemeral":true}}`),
		ri("aws_db_instance", "db", OpCreate, `{"c":[{"$ref":{"to":""}}],"master_password":"`+typedValue+`"}`))
	intent.DataSources = []DataSourceIntent{ds("data_fake_widget", "w", `{"id":{"$ref":"aws_vpc.main.id"},"key":{"$secret":"x"},"token":{"$ref":{"to":"payments.aws_vpc.main.id","`+typedValue+`":1}}}`)}
	_, err := Resolve(core.Open(t.TempDir()), dataSourceProvider(schema, &fakeDataSourceReader{knownTypes: map[string]bool{"data_fake_widget": true}, readErr: errors.New("it was read")}), intent, nil)
	if err == nil {
		t.Fatal("it is planned")
	}
	for _, want := range []string{
		"payments.aws_vpc.main: a: ", "payments.aws_vpc.main: b: ", "payments.aws_db_instance.db: c.0: ", "payments.aws_db_instance.db: master_password: ",
		"payments.data_fake_widget.w: id: ", "payments.data_fake_widget.w: key: ", "payments.data_fake_widget.w: token: ",
	} {
		if strings.Count(err.Error(), want) != 1 {
			t.Errorf("%q is not there once: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), typedValue) {
		t.Errorf("it repeats what is there: %v", err)
	}
}

// TestResolve_MalformedMarkers_Sensitive: nothing that is in a sensitive
// attribute is repeated, and one refusal is enough for it.
func TestResolve_MalformedMarkers_Sensitive(t *testing.T) {
	for config, want := range map[string]error{
		`{"$ref":"` + typedValue + `"}`:                                     ErrTypedSecret,
		`{"$ref":"payments.aws_vpc.main.` + typedValue + `"}`:               ErrTypedSecret,
		`{"$computed":{"from":"payments.aws_vpc.main.` + typedValue + `"}}`: ErrMarkerShape,
		`{"$cross":{"to":"network.aws_vpc.main.` + typedValue + `"}}`:       ErrMarkerShape,
		`{"` + typedValue + `":{"$ephemeral":true}}`:                        ErrMarkerShape,
		`{"$ref":null}`: ErrMarkerShape,
		`[{"$cross":{"stack":"a","ledger_dir":"b","to":"n.a.b.` + typedValue + `"}}]`: ErrMarkerShape,
	} {
		_, err := resolveMarkers(t, `{"master_password":`+config+`}`)
		if !errors.Is(err, want) || strings.Count(err.Error(), "payments.aws_db_instance.db: master_password: ") != 1 {
			t.Errorf("%s: %v, want %v", config, err, want)
		} else if strings.Contains(err.Error(), typedValue) {
			t.Errorf("%s: repeats what is there: %v", config, err)
		}
	}
}

// documents have $ref in them, and none is ubx's.
var documents = []string{
	// OpenAPI 3.0 and 3.1, where $ref can have a description beside it.
	`{"openapi":"3.1.0","paths":{"/pets":{"$ref":"paths.yaml#/pets"},"/pet":{"get":{"parameters":[{"$ref":"#/components/parameters/Id"}],
	  "responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Pet","description":"a <pet> & more"}}}}}}}},
	  "components":{"schemas":{"Pet":{"type":"object","properties":{"owner":{"$ref":"./owner.json"},"id":{"type":"integer","maximum":12345678901234567890}}}}}}`,
	// JSON Schema: other files, URLs, a name alone, the root, and what a
	// generator that leaves nothing out writes.
	`{"$schema":"https://json-schema.org/draft/2020-12/schema","$defs":{"a":{"$ref":"https://example.com/payments.aws_vpc.main.json"},
	  "b":{"$ref":"payments.v1.Pet.schema.json"},"c":{"$ref":"io.k8s.api.core.v1.Pod"},"d":{"$ref":"Pet"},"e":{"$ref":"#"},"f":{"$ref":"aws_vpc.json"},
	  "g":{"$ref":"","type":"string"},"h":{"$ref":null,"type":"string"},"i":{"$ref":"urn:example:payments.aws_vpc.main.id"},"j":{"$ref":"payments.v1/Pet.Name.id"},
	  "k":{"$ref":"./payments.aws_vpc.main.id"}}}`,
	// The schema of something that has a property called $ref.
	`{"properties":{"$ref":{"type":"string"}}}`,
	`{"properties":{"$ref":{"type":"string","pattern":"^#"},"x":{"type":"string"}}}`,
	`{"properties":{"$ref":true},"patternProperties":{"$ref":{"type":"string"},"b":true}}`,
	`{"description":"$ref: where the schema is"}`,
	`{"contact":"@payments.team.main.id","at":"@payments.aws_vpc.main.id"}`,
}

// TestResolve_DocumentsAreLeftAlone: byte for byte in a string, and as they
// are in a map.
func TestResolve_DocumentsAreLeftAlone(t *testing.T) {
	for _, doc := range documents {
		if strings.Contains(doc, `"description":"$ref:`) {
			continue // as a map it is a string that starts with $ref:, which is refused
		}
		config := createdConfig(t, `{"body":`+doc+`}`)
		var want interface{}
		if err := json.Unmarshal([]byte(doc), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(config["body"], want) {
			t.Errorf("%s\nis planned as\n%v", doc, config["body"])
		}
	}
	for _, doc := range documents {
		if got := createdConfig(t, `{"body":`+quoted(doc)+`}`)["body"]; got != doc {
			t.Errorf("%s\nis planned as\n%s", doc, got)
		}
	}
}

// TestResolve_ReferenceInADocument: the body of an API can have a reference of
// ubx's too. That one is resolved, and the rest says what it said.
func TestResolve_ReferenceInADocument(t *testing.T) {
	doc := strings.Replace(documents[0], `{"openapi"`, `{"x-vpc":{"$ref":{"to":"payments.aws_vpc.main.cidr"}},"openapi"`, 1)
	got, _ := createdConfig(t, `{"body":`+quoted(doc)+`}`)["body"].(string)
	want := strings.Replace(documents[0], `{"openapi"`, `{"x-vpc":"10.0.0.0/16","openapi"`, 1)
	decode := func(s string) interface{} {
		v, err := core.DecodeEmbedded(s)
		if err != nil {
			t.Fatalf("%v: %s", err, s)
		}
		return v
	}
	if !reflect.DeepEqual(decode(got), decode(want)) {
		t.Errorf("planned as\n%s, want\n%s", got, want)
	}
}

func createdConfig(t *testing.T, config string) map[string]interface{} {
	t.Helper()
	p, err := resolveMarkers(t, config)
	if err != nil {
		t.Fatalf("%s: %v", config, err)
	}
	for _, raw := range p.Delta.Creates {
		var node struct {
			Name   string
			Config map[string]interface{}
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		if node.Name == "db" {
			return node.Config
		}
	}
	t.Fatal("db is not planned")
	return nil
}

// TestResolve_WhatTheSDKsWrite: Computed, cross and crossStack of the Go,
// Python and TypeScript SDKs. The second is refused only for what it names.
func TestResolve_WhatTheSDKsWrite(t *testing.T) {
	if got := createdConfig(t, `{"vpc":{"$ref":{"to":"payments.aws_vpc.main.cidr"}}}`)["vpc"]; got != "10.0.0.0/16" {
		t.Errorf("$ref: %v", got)
	}
	for _, marker := range []string{
		`{"$cross":{"ledger_dir":"../network","to":"network.aws_vpc.main.id"}}`,
		`{"$cross":{"stack":"network","to":"network.aws_vpc.main.id"}}`,
		`{"$cross":{"ledger_dir":"","stack":"network","to":"network.aws_vpc.main.id"}}`,
	} {
		if _, err := resolveMarkers(t, `{"vpc":`+marker+`}`); err == nil || errors.Is(err, ErrMarkerShape) {
			t.Errorf("%s: %v", marker, err)
		}
	}
}

// TestResolve_ShortForm: {"$ref": "<attribute>"} is the same change as {"$ref": {"to":
// "<attribute>"}}, at every depth, to what this change sets, to what is only known after
// it and to what is there already.
func TestResolve_ShortForm(t *testing.T) {
	l := core.Open(t.TempDir())
	seedLedger(t, l, core.Address{Stack: "payments", Type: "aws_vpc", Name: "old"}, `{"cidr":"10.9.0.0/16","tags":{"a.b":"x"}}`)
	plan := func(t *testing.T, config string, marker func(to string) string) *core.Proposal {
		t.Helper()
		config = regexp.MustCompile(`<([^<>]+)>`).ReplaceAllStringFunc(config, func(s string) string { return marker(strings.Trim(s, "<>")) })
		p, err := Resolve(l, singleProvider(stringNote{secretSchema()}), intentFile("payments",
			ri("aws_vpc", "main", OpCreate, `{"cidr":"10.0.0.0/16"}`),
			ri("aws_db_instance", "db", OpCreate, config)), nil, WithSecrets([]string{"db_password"}))
		if err != nil {
			t.Fatalf("%s: %v", config, err)
		}
		p.Resolution.ResolvedAt = ""
		return p
	}
	short := func(to string) string { return `{"$ref":` + quoted(to) + `}` }
	long := func(to string) string { return `{"$ref":{"to":` + quoted(to) + `}}` }
	for _, to := range []string{"payments.aws_vpc.main.cidr", "payments.aws_vpc.main.id", "payments.aws_vpc.old.cidr", `payments.aws_vpc.old.tags["a.b"]`} {
		for name, config := range map[string]string{
			"at the top":     `{"vpc":<to>}`,
			"in a map":       `{"tags":{"a.b":{"c":<to>}}}`,
			"in a list":      `{"list":[1,{"c":[<to>,"x"]}]}`,
			"in properties":  `{"properties":{"c":<to>}}`,
			"in a join":      `{"policy":{"$join":["a/",<to>,"/b"]}}`,
			"several":        `{"a":<to>,"b":[<payments.aws_vpc.main.cidr>,{"$join":[<to>]}]}`,
			"next to others": `{"a":<to>,"b":{"$ref":"#/components/schemas/Pet"},"n":12345678901234567890}`,
		} {
			config = strings.ReplaceAll(config, "<to>", "<"+to+">")
			if got, want := plan(t, config, short), plan(t, config, long); !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: the short form is\n%+v\nand the long one\n%+v", name, to, got, want)
			}
		}
		inText := func(marker func(string) string) func(string) string {
			return func(string) string {
				return quoted(`{"n":12345678901234567890,"Statement":[{"Resource":[` + marker(to) + `,"a<b"],"s":{"$ref":"#/Pet"}}]}`)
			}
		}
		if got, want := plan(t, `{"policy":<x>}`, inText(short)), plan(t, `{"policy":<x>}`, inText(long)); !reflect.DeepEqual(got, want) {
			t.Errorf("in a JSON string, %s: the short form is\n%+v\nand the long one\n%+v", to, got, want)
		}
	}
}

// TestResolve_ShortFormLeavesTheIntent: the caller's own intent is not written to.
func TestResolve_ShortFormLeavesTheIntent(t *testing.T) {
	const config = `{"vpc":{"$ref":"payments.aws_vpc.main.cidr"}}`
	intent := intentFile("payments", ri("aws_vpc", "main", OpCreate, `{"cidr":"10.0.0.0/16"}`), ri("aws_db_instance", "db", OpCreate, config))
	if _, err := Resolve(core.Open(t.TempDir()), singleProvider(stringNote{secretSchema()}), intent, nil); err != nil {
		t.Fatal(err)
	}
	if got := string(intent.Resources[1].Config); got != config {
		t.Errorf("the config is %s", got)
	}
}

// TestResolve_PrintedReference: what Go's fmt makes of a *Computed of the SDK is refused
// if it names something of the stack. Every other text is sent as it is.
func TestResolve_PrintedReference(t *testing.T) {
	schema := secretSchema()
	schema.types["data_fake_widget"] = true
	plan := func(text string) (*core.Proposal, error) {
		intent := intentFile("payments", ri("aws_vpc", "main", OpCreate, `{"cidr":"10.0.0.0/16"}`), ri("aws_db_instance", "db", OpCreate, `{"text":`+quoted(text)+`}`))
		intent.DataSources = []DataSourceIntent{ds("data_fake_widget", "w", `{"id":"x"}`)}
		return Resolve(core.Open(t.TempDir()), dataSourceProvider(schema, &fakeDataSourceReader{knownTypes: map[string]bool{"data_fake_widget": true}, state: json.RawMessage(`{"id":"x"}`)}), intent, nil)
	}
	for text, form := range map[string]string{
		"arn:&{payments.aws_vpc.main.id}/*":                         "payments.aws_vpc.main.id",
		"&{address:payments.aws_vpc.main.id}":                       "payments.aws_vpc.main.id",
		`&sdk.Computed{address:"payments.aws_vpc.main.id"}`:         "payments.aws_vpc.main.id",
		`sdk.Computed{address:"payments.aws_vpc.main.id"}`:          "payments.aws_vpc.main.id",
		`&{"payments.aws_vpc.main.id"}`:                             "payments.aws_vpc.main.id",
		"[%!s(*sdk.Computed=&{payments.aws_vpc.main.id})]":          "payments.aws_vpc.main.id",
		"&{other.aws_vpc.main.id} &{payments.aws_vpc.main.id}":      "payments.aws_vpc.main.id",
		"&{payments.aws_vpc.main}":                                  "payments.aws_vpc.main.<attribute>",
		"&{payments.data_fake_widget.w.id}":                         "payments.data_fake_widget.w.id",
		`{"Resource":["\u0026{payments.aws_vpc.main.id}/*"],"n":1}`: "payments.aws_vpc.main.id",
	} {
		if _, err := plan(text); !errors.Is(err, ErrMarkerShape) || !strings.Contains(err.Error(), `Write {"$join": ["<text>", {"$ref": {"to": "`+form+`"}}, "<text>"]}`) {
			t.Errorf("%s: %v", text, err)
		}
	}
	for _, text := range []string{
		"&{payments.aws_vpc.other.id}", "&{network.aws_vpc.main.id}", "&{}", "&{main}", "a=1&{id}", "&{{payments.aws_vpc.main.id}}", "{payments.aws_vpc.main.id}",
		"& payments.aws_vpc.main.id", "&{payments.aws_vpc}", "struct{address:payments.aws_vpc.main.id}",
	} {
		p, err := plan(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		var db struct{ Config map[string]string }
		if err := json.Unmarshal(p.Delta.Creates[1], &db); err != nil || db.Config["text"] != text {
			t.Errorf("%s is sent as %s (%v)", text, db.Config["text"], err)
		}
	}
	// In a sensitive attribute, nothing is repeated.
	if _, err := resolveMarkers(t, `{"master_password":"&{payments.aws_vpc.main.`+typedValue+`}"}`); err == nil || strings.Contains(err.Error(), typedValue) {
		t.Errorf("sensitive: %v", err)
	}
	schema.sensitive["data_fake_widget.token"] = true
	intent := intentFile("payments", ri("aws_vpc", "main", OpCreate, `{"cidr":"10.0.0.0/16"}`))
	intent.DataSources = []DataSourceIntent{ds("data_fake_widget", "w", `{"token":"&{payments.aws_vpc.main.`+typedValue+`}"}`)}
	if _, err := Resolve(core.Open(t.TempDir()), dataSourceProvider(schema, &fakeDataSourceReader{knownTypes: schema.types}), intent, nil); !errors.Is(err, ErrMarkerShape) || strings.Contains(err.Error(), typedValue) {
		t.Errorf("sensitive, in a lookup: %v", err)
	}
}
