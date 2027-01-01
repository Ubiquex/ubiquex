package resolver

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-429. What a $join does in a stack is in cli (TestJoin_...).

// noteOf is the replicate_source_db of the create that p has, and where p says that is
// from.
func noteOf(t *testing.T, p *core.Proposal) (v any, from string) {
	t.Helper()
	var node struct{ Config map[string]any }
	if err := json.Unmarshal(p.Delta.Creates[len(p.Delta.Creates)-1], &node); err != nil {
		t.Fatal(err)
	}
	for _, in := range p.Resolution.Inputs {
		if in.Kind == "recorded_reference" && in.From == "replicate_source_db" {
			from = in.Status
		}
	}
	return node.Config["replicate_source_db"], from
}

// TestJoin_OfOneThatIsDropped: the document has dlq, which stays as it is, so its id
// is known after all.
func TestJoin_OfOneThatIsDropped(t *testing.T) {
	l, intent := dlqAndQueue(t)
	intent.Resources[1].Config = json.RawMessage(`{"instance_class":"c","replicate_source_db":{"$join":["id=",{"$ref":{"to":"payments.aws_db_instance.dlq.id"}},";"]}}`)
	p, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithInferredOp())
	if err != nil {
		t.Fatal(err)
	}
	if v, from := noteOf(t, p); v != "id=dlq-1;" || from != `{"$join":["id=",{"$computed":{"from":"payments.aws_db_instance.dlq.id"}},";"]}` {
		t.Errorf("%v from %s", v, from)
	}
}

// TestJoin_NumbersAndCross: a number is written as the ledger has it, also a large
// one, and a $cross is pinned. Only what is from this stack is a reference.
func TestJoin_NumbersAndCross(t *testing.T) {
	network, dir := core.Address{Stack: "network", Type: "aws_vpc", Name: "main"}, t.TempDir()
	seedLedger(t, core.Open(filepath.Join(dir, "network")), network, `{"id":"vpc-1","tags":{"n":1}}`)
	l := core.Open(filepath.Join(dir, "payments"))
	seedLedger(t, l, core.Address{Stack: "payments", Type: "aws_vpc", Name: "here"}, `{"id":"vpc-2","port":12345678901234567890,"share":0.5,"on":true,"none":null}`)
	resolve := func(parts string) (*core.Proposal, error) {
		return Resolve(l, singleProvider(newFakeSchema()), intentFile("payments", ri("aws_db_instance", "db", OpCreate, `{"instance_class":"c","replicate_source_db":{"$join":[`+parts+`]}}`)),
			nil, WithLedgerScope(allowAll{}))
	}
	ref := func(attr string) string { return `{"$ref":{"to":"payments.aws_vpc.here.` + attr + `"}}` }
	cross := func(attr string) string {
		return `{"$cross":{"ledger_dir":"` + filepath.Join(dir, "network") + `","to":"network.aws_vpc.main.` + attr + `"}}`
	}
	p, err := resolve(`"a:",` + ref("port") + `,"/",` + ref("share") + `,"/",` + ref("on") + `,"/",` + cross("id") + `,"/",` + cross("tags.n"))
	if err != nil {
		t.Fatal(err)
	}
	v, from := noteOf(t, p)
	if v != "a:12345678901234567890/0.5/true/vpc-1/1" {
		t.Errorf("%v", v)
	}
	if !strings.HasSuffix(from, `"/vpc-1/1"]}`) || strings.Contains(from, "network") {
		t.Errorf("it is from %s", from)
	}
	pins := 0
	for _, in := range p.Resolution.Inputs {
		if in.Kind == "cross_stack_pin" && in.Resource == network.String() {
			pins++
		}
	}
	if pins != 2 {
		t.Errorf("%d pins", pins)
	}
	// With nothing of this stack in it there is no reference to record.
	if p, err = resolve(`"x",` + cross("id")); err != nil {
		t.Fatal(err)
	}
	if v, from := noteOf(t, p); v != "xvpc-1" || from != "" {
		t.Errorf("%v from %s", v, from)
	}
	for parts, says := range map[string]string{ref("none"): "payments.aws_vpc.here.none is null", cross("tags"): "network.aws_vpc.main.tags is an object"} {
		if _, err := resolve(parts); !errors.Is(err, ErrJoin) || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", parts, err)
		}
	}
	// The scope goes for a $cross in a $join too.
	_, err = Resolve(l, singleProvider(newFakeSchema()), intentFile("payments", ri("aws_db_instance", "db", OpCreate, `{"instance_class":"c","replicate_source_db":{"$join":[`+cross("id")+`]}}`)), nil)
	if !errors.Is(err, ErrNoLedgerScope) {
		t.Errorf("without a scope: %v", err)
	}
}
