package resolver

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/ledgertest"
)

var errNoDownload = errors.New("404 Not Found")

func has(types ...string) *fakeSchema {
	s := &fakeSchema{types: map[string]bool{}}
	for _, t := range types {
		s.types[t] = true
	}
	return s
}

func loaded(source string, types ...string) DeclaredProvider {
	return DeclaredProvider{Source: source, Version: "1.0.0", Schema: has(types...)}
}

func broken(source string) DeclaredProvider {
	return DeclaredProvider{Source: source, Version: "1.0.0", NotLoaded: errNoDownload}
}

// TestInferProvider_NotLoaded: with a provider that was not loaded, a type goes where
// it would have gone with all of them loaded, or nowhere.
func TestInferProvider_NotLoaded(t *testing.T) {
	own := broken("aws")
	own.SchemaSource = "ubiquex/aws"
	otherName := broken("mine")
	otherName.SchemaSource = "ubiquex/ubx-schema-aws"
	for _, tc := range []struct {
		name      string
		providers []DeclaredProvider
		typ, hint string
		want      string // "" for a refusal
		says      []string
	}{
		{name: "one that it has nothing to do with", providers: []DeclaredProvider{loaded("aws", "aws_s3_bucket"), broken("kubernetes")}, typ: "aws_s3_bucket", want: "aws"},
		{name: "one that only it could have", providers: []DeclaredProvider{loaded("aws", "aws_s3_bucket"), broken("kubernetes")}, typ: "kubernetes_pod", says: []string{"kubernetes: 404 Not Found", "kubernetes_pod"}},
		{name: "one that nobody has", providers: []DeclaredProvider{loaded("aws", "aws_s3_bucket"), broken("kubernetes")}, typ: "aws_s4_bucket", says: []string{"kubernetes: 404 Not Found"}},
		{name: "one of ubx's own may have it too", providers: []DeclaredProvider{own, loaded("acme/fork", "aws_s3_bucket")}, typ: "aws_s3_bucket", says: []string{"aws: 404 Not Found", "acme/fork has the type", `"provider": {"source": "acme/fork"}`}},
		{name: "under another name", providers: []DeclaredProvider{otherName, loaded("acme/fork", "aws_s3_bucket")}, typ: "aws_s3_bucket", says: []string{"mine: 404 Not Found"}},
		{name: "one of Terraform's may have it too", providers: []DeclaredProvider{loaded("hashicorp/google", "google_project"), broken("hashicorp/google-beta")}, typ: "google_project", says: []string{"hashicorp/google-beta: 404 Not Found"}},
		{name: "a name that only begins alike", providers: []DeclaredProvider{loaded("aws", "aws_s3_bucket"), broken("hashicorp/awscc")}, typ: "aws_s3_bucket", want: "aws"},
		{name: "the change names the loaded one", providers: []DeclaredProvider{own, loaded("acme/fork", "aws_s3_bucket")}, typ: "aws_s3_bucket", hint: "acme/fork", want: "acme/fork"},
		{name: "the change names the other one", providers: []DeclaredProvider{loaded("aws", "aws_s3_bucket"), broken("acme/other"), broken("kubernetes")}, typ: "aws_s3_bucket", hint: "acme/other", says: []string{"acme/other: 404 Not Found"}},
		{name: "the change names one that is not there", providers: []DeclaredProvider{own, loaded("acme/fork", "aws_s3_bucket")}, typ: "aws_s3_bucket", hint: "nobody", says: []string{"aws: 404 Not Found"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hint *ProviderHint
			if tc.hint != "" {
				hint = &ProviderHint{Source: tc.hint}
			}
			got, err := InferProvider(tc.providers, tc.typ, hint)
			if tc.want != "" {
				if err != nil || got.Source != tc.want {
					t.Fatalf("%q, %v, want %s", got.Source, err, tc.want)
				}
				return
			}
			if !errors.Is(err, ErrProviderNotLoaded) || errors.Is(err, ErrUnknownType) || got.Source != "" {
				t.Fatalf("%q, %v", got.Source, err)
			}
			for _, s := range append(tc.says, "could not be loaded") {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("%q is not in: %v", s, err)
				}
			}
			if strings.Contains(err.Error(), "no such type") {
				t.Errorf("it says that there is no such type: %v", err)
			}
		})
	}

	two := []DeclaredProvider{loaded("acme/a", "example_widget"), loaded("acme/b", "example_widget"), broken("kubernetes")}
	if _, err := InferProvider(two, "example_widget", nil); !errors.Is(err, ErrAmbiguousType) {
		t.Errorf("two that have it: %v", err)
	}
	if got, err := InferProvider(two, "example_widget", &ProviderHint{Source: "acme/b"}); err != nil || got.Source != "acme/b" {
		t.Errorf("two that have it, and the change names one: %q, %v", got.Source, err)
	}
}

// seedWith is a live resource that the ledger recorded source for, "" for none.
func seedWith(t *testing.T, l *core.Ledger, addr core.Address, source string) {
	t.Helper()
	provider := loaded(source, addr.Type)
	if source == "" {
		seedLedger(t, l, addr, `{"id":"x","name":"x"}`)
		return
	}
	p, err := Resolve(l, []DeclaredProvider{provider}, intentFile(addr.Stack, ri(addr.Type, addr.Name, OpCreate, `{"id":"x","name":"x"}`)), nil)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := ledgertest.Accept(l, p)
	if err != nil {
		t.Fatal(err)
	}
	applied(t, l, accepted, map[core.Address]json.RawMessage{addr: json.RawMessage(`{"id":"x","name":"x"}`)})
}

// TestResolve_NotLoaded: what the ledger recorded for a live resource settles which
// provider it stays with. Nothing is taken from a resource if only a provider that was
// not loaded knows what is secret in it.
func TestResolve_NotLoaded(t *testing.T) {
	fork, other := loaded("acme/fork", "aws_queue", "fork_thing"), broken("aws")
	both := []DeclaredProvider{other, fork}
	at := func(typ string) core.Address { return core.Address{Stack: "payments", Type: typ, Name: "a"} }
	refer := func(typ string) *IntentFile {
		return intentFile("payments", ri("fork_thing", "b", OpCreate, `{"name":{"$ref":{"to":"payments.`+typ+`.a.name"}}}`))
	}
	destroy := intentFile("payments")
	destroy.Destroys = []string{at("aws_queue").String()}

	for recorded, goes := range map[string]bool{"acme/fork": true, "aws": false, "": false} {
		l := core.Open(t.TempDir())
		seedWith(t, l, at("aws_queue"), recorded)
		for what, intent := range map[string]*IntentFile{
			"modify":    intentFile("payments", ri("aws_queue", "a", OpModify, `{"id":"x","name":"y"}`)),
			"destroy":   destroy,
			"reference": refer("aws_queue"),
		} {
			want := goes || what == "reference" && recorded == "" // the schema that is there says it
			p, err := Resolve(l, both, intent, nil)
			if want != (err == nil) || err != nil && !errors.Is(err, ErrProviderNotLoaded) {
				t.Errorf("%s of one recorded with %q: %v", what, recorded, err)
			}
			if err == nil && what == "modify" && p.Delta.Modifies[0].Provider.Source != "acme/fork" {
				t.Errorf("it goes to %+v", p.Delta.Modifies[0].Provider)
			}
		}
	}

	// Also if the type is not named after the provider that the ledger has for it.
	l := core.Open(t.TempDir())
	seedWith(t, l, at("aws_queue"), "acme/odd")
	for what, intent := range map[string]*IntentFile{"modify": intentFile("payments", ri("aws_queue", "a", OpModify, `{"id":"x","name":"y"}`)), "destroy": destroy, "reference": refer("aws_queue")} {
		if _, err := Resolve(l, []DeclaredProvider{broken("acme/odd"), fork}, intent, nil); !errors.Is(err, ErrProviderNotLoaded) {
			t.Errorf("%s of one with another name: %v", what, err)
		}
	}

	l = core.Open(t.TempDir())
	seedWith(t, l, at("aws_other"), "aws")
	if _, err := Resolve(l, both, refer("aws_other"), nil); !errors.Is(err, ErrProviderNotLoaded) || !strings.Contains(err.Error(), "what is sensitive in payments.aws_other.a is not known") {
		t.Errorf("a reference to one that only it has: %v", err)
	}
	for _, all := range [][]DeclaredProvider{{fork}, {loaded("aws"), fork}} {
		if _, err := Resolve(l, all, refer("aws_other"), nil); err != nil {
			t.Errorf("with all of them loaded: %v", err)
		}
	}

	// A typed secret is still found, on the way that the ledger settled.
	secret := loaded("acme/fork", "aws_queue")
	secret.Schema.(*fakeSchema).sensitive = map[string]bool{"aws_queue.password": true}
	l = core.Open(t.TempDir())
	seedWith(t, l, at("aws_queue"), "acme/fork")
	if _, err := Resolve(l, []DeclaredProvider{other, secret}, intentFile("payments", ri("aws_queue", "a", OpModify, `{"password":"typed"}`)), nil); !errors.Is(err, ErrTypedSecret) {
		t.Errorf("a typed secret: %v", err)
	}
	// What looks like an address of a type that only it has is no ordinary text.
	if _, err := Resolve(l, both, intentFile("payments", ri("fork_thing", "b", OpCreate, `{"name":{"$ref":"aws_thing.a.name"}}`)), nil); !errors.Is(err, ErrMarkerShape) {
		t.Errorf("a malformed reference: %v", err)
	}
}
