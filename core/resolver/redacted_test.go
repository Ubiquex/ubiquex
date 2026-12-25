package resolver

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-330: a ledger holds a sensitive attribute only as a salted
// {"$redacted": ...} fingerprint, so a $ref or $cross to one resolves to
// the fingerprint, and a marker can also be written or copied into an
// intent directly. Resolve refuses a create or a modify that would apply
// one, at plan time, so a human is never asked to approve a change that
// cannot be applied. Ship declines it as well (core/executor), as the
// backstop.

const redactedPassword = `{"$redacted":{"sha256":"ab12"}}`

// seedRedactedDB records payments' (or another stack's) aws_db_instance
// "db" with its sensitive master_password redacted, as a scan of a real
// sensitive attribute records it.
func seedRedactedDB(t *testing.T, l *core.Ledger, stack string) core.Address {
	t.Helper()
	addr := core.Address{Stack: stack, Type: "aws_db_instance", Name: "db"}
	seedLedgerWithLookup(t, l, addr,
		`{"id":"db-1","instance_class":"db.t3.small","master_password":`+redactedPassword+`}`,
		`{"id":"db-1"}`)
	return addr
}

func TestResolve_CreateWithRedactedValue_Refused(t *testing.T) {
	neighborDir := t.TempDir()
	seedRedactedDB(t, core.Open(neighborDir), "billing")
	cross := `{"$cross":{"ledger_dir":"` + neighborDir + `","to":"billing.aws_db_instance.db.master_password"}}`
	policy, _ := json.Marshal(`{"password":` + cross + `}`)

	cases := []struct {
		name, config, path string
	}{
		{"a marker written into the intent", `{"master_password":` + redactedPassword + `}`, "master_password"},
		{"a $ref to a sensitive attribute in this stack's ledger", `{"master_password":{"$ref":{"to":"payments.aws_db_instance.db.master_password"}}}`, "master_password"},
		{"a $cross to a sensitive attribute in another stack", `{"master_password":` + cross + `}`, "master_password"},
		{"a $cross inside a JSON-encoded string", `{"policy":` + string(policy) + `}`, "policy"},
		{"a marker nested in an object", `{"settings":{"auth":` + redactedPassword + `}}`, "settings.auth"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := core.Open(t.TempDir())
			seedRedactedDB(t, l, "payments")
			intent := intentFile("payments", ri("aws_db_instance", "replica", OpCreate, c.config))

			_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(allowAll{}))
			if !errors.Is(err, ErrRedactedValue) {
				t.Fatalf("err = %v, want ErrRedactedValue", err)
			}
			if !strings.Contains(err.Error(), "payments.aws_db_instance.replica: "+c.path+":") {
				t.Fatalf("the refusal must name the resource and %s, got: %v", c.path, err)
			}
		})
	}
}

func TestResolve_ModifyToRedactedValue_Refused(t *testing.T) {
	l := core.Open(t.TempDir())
	seedRedactedDB(t, l, "payments")
	other := core.Address{Stack: "payments", Type: "aws_db_instance", Name: "other"}
	seedLedgerWithLookup(t, l, other, `{"id":"db-2","master_password":{"$redacted":{"sha256":"cd34"}}}`, `{"id":"db-2"}`)

	// The modify takes another resource's password: its fingerprint
	// differs from db's own, so it is a change, and the new value is a
	// fingerprint.
	intent := intentFile("payments", ri("aws_db_instance", "db", OpModify,
		`{"instance_class":"db.t3.small","master_password":{"$ref":{"to":"payments.aws_db_instance.other.master_password"}}}`))

	_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil)
	if !errors.Is(err, ErrRedactedValue) {
		t.Fatalf("err = %v, want ErrRedactedValue", err)
	}
	if !strings.Contains(err.Error(), "payments.aws_db_instance.db: master_password:") {
		t.Fatalf("the refusal must name the resource and master_password, got: %v", err)
	}
}

// A modify that leaves a redacted attribute as it is changes nothing
// about it, so the fingerprint never reaches the modify's after and the
// modify is planned. This is the ordinary case: every modify of a
// resource with a sensitive attribute carries the recorded fingerprint,
// whether the author copied it from state or the backfill restored it.
func TestResolve_ModifyLeavingRedactedValueUnchanged_Planned(t *testing.T) {
	cases := []struct {
		name   string
		config string
		opts   []ResolveOption
	}{
		{"hand-written, fingerprint copied from state", `{"instance_class":"db.t3.large","master_password":` + redactedPassword + `}`, nil},
		{"generated, fingerprint restored by the backfill", `{"instance_class":"db.t3.large"}`, []ResolveOption{WithInferredOp()}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := core.Open(t.TempDir())
			seedRedactedDB(t, l, "payments")
			intent := intentFile("payments", ri("aws_db_instance", "db", OpModify, c.config))

			p, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, c.opts...)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if len(p.Delta.Modifies) != 1 {
				t.Fatalf("want one modify, got %d", len(p.Delta.Modifies))
			}
			after := p.Delta.Modifies[0].After
			if _, ok := after["master_password"]; ok {
				t.Fatalf("an unchanged redacted attribute reached after: %v", after)
			}
			if string(after["instance_class"]) != `"db.t3.large"` {
				t.Fatalf("after = %v, want only instance_class changed", after)
			}
		})
	}
}
