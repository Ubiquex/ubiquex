package resolver

import (
	"encoding/json"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestResolve_GeneratedModifyCarriesProvenance: a program that runs a second time
// makes a modify of what it made a create of. If that modify carried no sources,
// the fold would read it as a re-declaration by hand and CLEAR the record of where
// the resource came from (UBI-281).
func TestResolve_GeneratedModifyCarriesProvenance(t *testing.T) {
	l := core.Open(t.TempDir())
	schema := newFakeSchema()
	addr := core.Address{Stack: "payments", Type: "aws_vpc", Name: "main"}
	seedLedgerWithSources(t, l, addr,
		`{"id":"vpc-1","cidr_block":"10.0.0.0/16"}`, `{"id":"vpc-1"}`,
		[]core.IntentSource{{Kind: "issue", Ref: "network:sha256:v1"}})

	// The same resource on a second run, changed. Op is inferred, as it is for any
	// generated document.
	intent := intentFile("payments")
	intent.Resources = []ResourceIntent{{
		Type: addr.Type,
		Name: addr.Name,
		// Every resource is a create, and inference flips it once the ledger
		// already has the address.
		Op:     OpCreate,
		Config: json.RawMessage(`{"cidr_block":"10.1.0.0/16"}`),
		Sources: []core.IntentSource{{
			Kind: "issue", Ref: "network:sha256:v2",
		}},
	}}

	p, err := Resolve(l, singleProvider(schema), intent, nil, WithInferredOp())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(p.Delta.Modifies) != 1 {
		t.Fatalf("expected exactly 1 modify, got %d creates and %d modifies",
			len(p.Delta.Creates), len(p.Delta.Modifies))
	}
	got := p.Delta.Modifies[0].Sources
	if len(got) != 1 {
		t.Fatalf("the modify carries no provenance, so the fold would read it as a hand-written "+
			"re-declaration and clear the record: %+v", p.Delta.Modifies[0])
	}
	if got[0].Ref != "network:sha256:v2" {
		t.Errorf("ref = %q", got[0].Ref)
	}
}
