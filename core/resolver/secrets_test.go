package resolver

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// typedValue is a made-up value in every config below that has one. No error
// may have it.
const typedValue = "Tr0ub4dor-made-up"

// prefixSchema marks everything in a sensitive attribute sensitive, as a
// provider's schema does.
type prefixSchema struct{ *fakeSchema }

func (s prefixSchema) IsSensitive(typeName, path string) bool {
	for {
		if s.fakeSchema.IsSensitive(typeName, path) {
			return true
		}
		i := strings.LastIndexByte(path, '.')
		if i < 0 {
			return false
		}
		path = path[:i]
	}
}

func secretSchema() prefixSchema {
	s := newFakeSchema()
	for _, p := range []string{"users.password", "login.password", "login.token"} {
		s.sensitive["aws_db_instance."+p] = true
	}
	return prefixSchema{s}
}

func resolveDB(t *testing.T, config string, opts ...ResolveOption) (*core.Proposal, error) {
	t.Helper()
	return Resolve(core.Open(t.TempDir()), singleProvider(secretSchema()), intentFile("payments", ri("aws_db_instance", "db", OpCreate, config)), nil, opts...)
}

// TestResolve_SecretReferences: the one shape, a declared name, a sensitive
// attribute, at any depth. Every refusal says which attribute and what would
// be right, and repeats nothing of what is there.
func TestResolve_SecretReferences(t *testing.T) {
	declared := WithSecrets([]string{"db_password", "token"})
	ref := `{"$secret":{"name":"db_password"}}`
	for _, c := range []struct {
		name, config string
		want         error
		says         []string
	}{
		{"an attribute", `{"master_password":` + ref + `}`, nil, nil},
		{"in a map", `{"master_password":{"a":` + ref + `}}`, nil, nil},
		{"in a list", `{"master_password":["x",` + ref + `]}`, nil, nil},
		{"in a block", `{"login":{"password":` + ref + `}}`, nil, nil},
		{"in a list of blocks", `{"users":[{"name":"a"},{"password":` + ref + `}]}`, nil, nil},
		{"not sensitive", `{"instance_class":` + ref + `}`, ErrSecretNotSensitive, []string{"instance_class"}},
		{"not sensitive, in a block", `{"users":[{"name":` + ref + `}]}`, ErrSecretNotSensitive, []string{"users.name"}},
		{"in a JSON string", `{"master_password":"{\"a\":{\"$secret\":{\"name\":\"db_password\"}}}"}`, ErrSecretEmbeddedInString, []string{"master_password"}},
		{"undeclared", `{"users":[{},{"password":{"$secret":{"name":"` + typedValue + `"}}}]}`, ErrSecretUndeclared, []string{"users.1.password", "db_password, token"}},
		{"the old shape", `{"master_password":{"$secret":{"backend":"x","path":"` + typedValue + `"}}}`, ErrSecretShape, []string{"master_password", `{"$secret": {"name": "db_password"}}`}},
		{"a value", `{"master_password":{"$secret":"` + typedValue + `"}}`, ErrSecretShape, []string{"master_password"}},
		{"a value beside the name", `{"master_password":{"$secret":{"name":"db_password","value":"` + typedValue + `"}}}`, ErrSecretShape, nil},
		{"a value beside the marker", `{"master_password":{"$secret":{"name":"db_password"},"v":"` + typedValue + `"}}`, ErrSecretShape, nil},
		{"a number", `{"master_password":{"$secret":{"name":7}}}`, ErrSecretShape, nil},
		{"no name", `{"master_password":{"$secret":{"name":""}}}`, ErrSecretShape, nil},
		{"a string like a marker", `{"master_password":"$secret:` + typedValue + `"}`, ErrMarkerStringLiteral, []string{"master_password"}},
	} {
		_, err := resolveDB(t, c.config, declared)
		if !errors.Is(err, c.want) || c.want == nil && err != nil {
			t.Errorf("%s: %v; want %v", c.name, err, c.want)
			continue
		}
		for _, s := range c.says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: does not say %q: %v", c.name, s, err)
			}
		}
		if err != nil && strings.Contains(err.Error(), typedValue) {
			t.Errorf("%s: repeats what is there: %v", c.name, err)
		}
	}
	if _, err := resolveDB(t, `{"master_password":`+ref+`}`); !errors.Is(err, ErrSecretUndeclared) || !strings.Contains(err.Error(), "It declares none") {
		t.Errorf("nothing declared: %v", err)
	}
}

// TestResolve_RefusesTypedSecrets: a value of the intent's own in a sensitive
// attribute is refused, wherever in it, and the refusal says where and does
// not repeat it.
func TestResolve_RefusesTypedSecrets(t *testing.T) {
	opts := []ResolveOption{WithSecrets([]string{"db_password"}), RefuseTypedSecrets()}
	for _, c := range []struct{ name, config, at string }{
		{"a string", `{"master_password":"` + typedValue + `"}`, "master_password"},
		{"a number", `{"master_password":7302915}`, "master_password"},
		{"a boolean", `{"master_password":true}`, "master_password"},
		{"an empty string", `{"master_password":""}`, "master_password"},
		{"in a map", `{"master_password":{"` + typedValue + `":"` + typedValue + `"}}`, "master_password"},
		{"in a list", `{"master_password":[{"$secret":{"name":"db_password"}},"` + typedValue + `"]}`, "master_password"},
		{"in a block", `{"login":{"password":"` + typedValue + `"}}`, "login.password"},
		{"in a list of blocks", `{"users":[{"name":"a"},{"password":"` + typedValue + `"}]}`, "users.1.password"},
		{"as JSON", `{"master_password":"{\"p\":\"` + typedValue + `\"}"}`, "master_password"},
		{"as JSON, in a block", `{"login":{"token":"[\"` + typedValue + `\"]"}}`, "login.token"},
		{"in a marker that is none", `{"master_password":{"$ref":{"to":"` + typedValue + `"}}}`, "master_password"},
		{"in a $cross that is none", `{"master_password":{"$cross":{"to":"` + typedValue + `","stack":"x"}}}`, "master_password"},
		{"beside a $cross", `{"master_password":{"$cross":{"to":"a.aws_vpc.v.id","stack":"x","v":"` + typedValue + `"}}}`, "master_password"},
		{"beside a $ref", `{"master_password":{"$ref":{"to":"payments.aws_vpc.v.id","v":"` + typedValue + `"}}}`, "master_password"},
		{"as a marker string", `{"master_password":"$ref:` + typedValue + `"}`, "master_password"},
	} {
		_, err := resolveDB(t, c.config, opts...)
		if !errors.Is(err, ErrTypedSecret) || !strings.Contains(err.Error(), "payments.aws_db_instance.db: "+c.at+": ") {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if s := err.Error(); strings.Contains(s, typedValue) || strings.Contains(s, "7302915") {
			t.Errorf("%s: repeats the value: %v", c.name, err)
		}
		if !strings.Contains(err.Error(), `{"$secret": {"name": "db_password"}}`) {
			t.Errorf("%s: does not say what to write: %v", c.name, err)
		}
	}
	for _, config := range []string{
		`{"master_password":{"$secret":{"name":"db_password"}}}`,
		`{"master_password":null}`, `{"master_password":{}}`, `{"master_password":[]}`, `{"login":{}}`,
		`{"instance_class":"db.t3.medium","users":[{"name":"a"}]}`,
	} {
		if _, err := resolveDB(t, config, opts...); err != nil {
			t.Errorf("%s: %v", config, err)
		}
	}
	// Two at once are both named, so neither is found only after the other.
	_, err := resolveDB(t, `{"master_password":"`+typedValue+`","login":{"token":"`+typedValue+`"}}`, opts...)
	if err == nil || !strings.Contains(err.Error(), "master_password") || !strings.Contains(err.Error(), "login.token") {
		t.Errorf("two: %v", err)
	}
	// Without the option, as the CLI resolves, it is taken.
	if _, err := resolveDB(t, `{"master_password":"`+typedValue+`"}`); err != nil {
		t.Errorf("not asked to refuse: %v", err)
	}
}

// TestResolve_RefBringsNoSecretElsewhere: a $ref to an attribute that is set
// from a secret copies the reference, and only a sensitive attribute may
// have one.
func TestResolve_RefBringsNoSecretElsewhere(t *testing.T) {
	for attr, want := range map[string]error{"instance_class": ErrSecretNotSensitive, "master_password": nil} {
		intent := intentFile("payments",
			ri("aws_db_instance", "a", OpCreate, `{"master_password":{"$secret":{"name":"db_password"}}}`),
			ri("aws_db_instance", "b", OpCreate, `{"`+attr+`":{"$ref":{"to":"payments.aws_db_instance.a.master_password"}}}`))
		_, err := Resolve(core.Open(t.TempDir()), singleProvider(newFakeSchema()), intent, nil, WithSecrets([]string{"db_password"}))
		if !errors.Is(err, want) || want == nil && err != nil {
			t.Errorf("into %s: %v; want %v", attr, err, want)
		}
	}
}

// TestSecretNeeds: which secrets a change sets something from.
func TestSecretNeeds(t *testing.T) {
	p, err := resolveDB(t, `{"master_password":{"$secret":{"name":"b"}},"login":{"token":{"$secret":{"name":"a"}},"password":{"$secret":{"name":"b"}}}}`, WithSecrets([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatal(err)
	}
	addr := core.Address{Stack: "payments", Type: "aws_db_instance", Name: "db"}
	of, err := core.SecretsOf(p, nil)
	if err != nil || !reflect.DeepEqual(of, map[core.Address][]string{addr: {"a", "b"}}) {
		t.Errorf("%v, %v", of, err)
	}
	if of, err := core.SecretsOf(p, func(core.Address) bool { return true }); err != nil || len(of) != 0 {
		t.Errorf("all skipped: %v, %v", of, err)
	}
	p.Delta.Creates = []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"aws_db_instance","name":"db","config":{"p":{"$secret":{"path":"x"}}}}`)}
	if _, err := core.SecretsOf(p, nil); !errors.Is(err, core.ErrBadSecretRef) {
		t.Errorf("the old shape: %v", err)
	}
}
