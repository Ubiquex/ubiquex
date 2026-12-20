package resolver

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// refuseAllBut is a LedgerScope allowing exactly the refs named, and
// recording every ref it was asked about.
func refuseAllBut(asked *[]string, allowed ...string) LedgerScope {
	return func(ref string) error {
		*asked = append(*asked, ref)
		for _, a := range allowed {
			if ref == a {
				return nil
			}
		}
		return errors.New("not served")
	}
}

// countingOpener installs a remote opener that counts opens, so a test
// can show a refused ref was never opened.
func countingOpener(t *testing.T) *int {
	t.Helper()
	n := 0
	core.RegisterRemoteLedgerOpener(func(ctx context.Context, ref string) (core.LedgerStore, func() error, error) {
		n++
		return nil, nil, errors.New("this test opens no remote ledger")
	})
	t.Cleanup(func() { core.RegisterRemoteLedgerOpener(nil) })
	return &n
}

func TestResolve_WithLedgerScope_RefusesAnOutOfScopeCrossBeforeResolvingAnything(t *testing.T) {
	l := core.Open(t.TempDir())
	opens := countingOpener(t)
	schema := newFakeSchema()
	// The first resource's $ref is broken: if anything were resolved
	// before the scope check, this would fail with ErrRefNotFound
	// instead. The second reads a remote ledger, which would be opened.
	intent := intentFile("payments",
		ri("aws_db_instance", "broken", OpCreate, `{"vpc_id":{"$ref":{"to":"payments.aws_vpc.nope.id"}}}`),
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":{"$cross":{"ledger_dir":"mem://other/billing/","to":"billing.aws_vpc.main.id"}}}`),
	)
	var asked []string
	_, err := Resolve(l, singleProvider(schema), intent, nil, WithLedgerScope(refuseAllBut(&asked)))
	if !errors.Is(err, ErrCrossOutsideScope) {
		t.Fatalf("want ErrCrossOutsideScope, got %v", err)
	}
	if !strings.Contains(err.Error(), "not served") || !strings.Contains(err.Error(), "billing.aws_vpc.main.id") {
		t.Fatalf("the refusal must carry the scope's own reason and the target: %v", err)
	}
	if *opens != 0 {
		t.Fatalf("a refused $cross target was opened %d time(s)", *opens)
	}
}

func TestResolve_WithLedgerScope_ChecksTheStackFormsDerivedAddress(t *testing.T) {
	l := core.OpenStoreForStack(nil, testBase, nil)
	opens := countingOpener(t)
	intent := intentFile("payments",
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":{"$cross":{"stack":"networking","to":"networking.aws_vpc.main.id"}}}`),
	)
	var asked []string
	_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(refuseAllBut(&asked)))
	if !errors.Is(err, ErrCrossOutsideScope) {
		t.Fatalf("want ErrCrossOutsideScope, got %v", err)
	}
	if len(asked) != 1 || asked[0] != testBase+"/networking/" {
		t.Fatalf("the scope was asked about %v, want exactly the derived address", asked)
	}
	if !strings.Contains(err.Error(), `stack "networking"`) {
		t.Fatalf("the refusal must name the stack the $cross asked for: %v", err)
	}
	if *opens != 0 {
		t.Fatalf("a refused $cross target was opened %d time(s)", *opens)
	}
}

// A $cross inside a string holding a JSON document is resolved like any
// other (resolveStringValue), so the scope has to see it too.
func TestResolve_WithLedgerScope_SeesACrossInsideAJSONString(t *testing.T) {
	l := core.Open(t.TempDir())
	opens := countingOpener(t)
	intent := intentFile("payments",
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":"{\"$cross\":{\"ledger_dir\":\"mem://other/billing/\",\"to\":\"billing.aws_vpc.main.id\"}}"}`),
	)
	var asked []string
	_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(refuseAllBut(&asked)))
	if !errors.Is(err, ErrCrossOutsideScope) {
		t.Fatalf("want ErrCrossOutsideScope for a JSON-embedded $cross, got %v", err)
	}
	if *opens != 0 {
		t.Fatalf("a refused $cross target was opened %d time(s)", *opens)
	}
}

func TestResolve_WithLedgerScope_AllowsAnInScopeCross(t *testing.T) {
	l := core.Open(t.TempDir())
	neighborDir := t.TempDir()
	seedLedger(t, core.Open(neighborDir), core.Address{Stack: "networking", Type: "aws_vpc", Name: "main"}, `{"id":"vpc-123"}`)
	intent := intentFile("payments",
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":{"$cross":{"ledger_dir":"`+neighborDir+`","to":"networking.aws_vpc.main.id"}}}`),
	)
	var asked []string
	p, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(refuseAllBut(&asked, neighborDir)))
	if err != nil {
		t.Fatalf("an in-scope $cross was refused: %v", err)
	}
	if len(p.Resolution.Inputs) == 0 || p.Resolution.Inputs[0].LedgerDir != neighborDir {
		t.Fatalf("expected the pin to be recorded as before: %+v", p.Resolution.Inputs)
	}
	// Asked in the pre-pass and again just before the open, in each of
	// DoubleRun's two runs.
	if len(asked) < 2 {
		t.Fatalf("the scope was asked %d time(s); the pre-pass and resolveCross should both ask", len(asked))
	}
}

func TestVerifyPinsWithin_RefusesAForeignPinWithoutOpeningIt(t *testing.T) {
	opens := countingOpener(t)
	served := t.TempDir()
	p := &core.Proposal{Resolution: core.Resolution{Inputs: []core.ResolutionInput{
		{Kind: "cross_stack_pin", Resource: "billing.aws_vpc.main", LedgerDir: "mem://other/billing/"},
	}}}
	var asked []string
	err := VerifyPinsWithin(p, refuseAllBut(&asked, served))
	if !errors.Is(err, ErrCrossOutsideScope) {
		t.Fatalf("want ErrCrossOutsideScope, got %v", err)
	}
	if !strings.Contains(err.Error(), "billing.aws_vpc.main") || !strings.Contains(err.Error(), "mem://other/billing/") {
		t.Fatalf("the refusal must name the pin and the ledger it names: %v", err)
	}
	if *opens != 0 {
		t.Fatalf("a refused pin's ledger was opened %d time(s)", *opens)
	}
}

// With no scope VerifyPinsWithin is VerifyPins: the CLI's own accept and
// ship keep opening whatever a pin names, as before.
func TestVerifyPinsWithin_NilScopeIsVerifyPins(t *testing.T) {
	neighborDir := filepath.Join(t.TempDir(), "never-initialized")
	p := &core.Proposal{Resolution: core.Resolution{Inputs: []core.ResolutionInput{
		{Kind: "cross_stack_pin", Resource: "networking.aws_vpc.main", LedgerDir: neighborDir, PinnedHead: "abc"},
	}}}
	a, b := VerifyPinsWithin(p, nil), VerifyPins(p)
	if a == nil || b == nil || a.Error() != b.Error() {
		t.Fatalf("VerifyPinsWithin(nil) = %v, VerifyPins = %v; want the same refusal", a, b)
	}
}
