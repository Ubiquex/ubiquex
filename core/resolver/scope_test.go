package resolver

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// testScope is a LedgerScope allowing exactly the refs named, recording
// every stack and ref it was asked about, as "stack ref", and every ledger
// it opened.
type testScope struct {
	allowed []string
	asked   *[]string
	opened  []string
	folds   []bool
	refusal error // what OpenNeighbour returns instead of opening
}

func (s *testScope) Allow(stack, ref string) error {
	*s.asked = append(*s.asked, stack+" "+ref)
	for _, a := range s.allowed {
		if ref == a {
			return nil
		}
	}
	return errors.New("not served")
}

func (s *testScope) OpenNeighbour(ctx context.Context, stack, ref string, folds bool) (*core.Ledger, func() error, error) {
	s.opened = append(s.opened, stack+" "+ref)
	s.folds = append(s.folds, folds)
	if s.refusal != nil {
		return nil, nil, s.refusal
	}
	return core.OpenRef(ctx, ref)
}

func refuseAllBut(asked *[]string, allowed ...string) *testScope {
	return &testScope{asked: asked, allowed: allowed}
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
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":{"$cross":{"stack":"networking","to":"billing.aws_vpc.main.id"}}}`),
	)
	var asked []string
	_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(refuseAllBut(&asked)))
	if !errors.Is(err, ErrCrossOutsideScope) {
		t.Fatalf("want ErrCrossOutsideScope, got %v", err)
	}
	// The stack asked about is the one whose resource is read, billing,
	// not the one the "stack" form opens a ledger for.
	if len(asked) != 1 || asked[0] != "billing "+testBase+"/networking/" {
		t.Fatalf("the scope was asked about %v, want exactly the stack in \"to\" and the derived address", asked)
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

// A pin's stack comes from the resource it names. One that names none is
// refused rather than let through on its ledger alone.
func TestVerifyPinsWithin_ChecksTheStackThePinNames(t *testing.T) {
	served := t.TempDir()
	pin := func(resource string) *core.Proposal {
		return &core.Proposal{Resolution: core.Resolution{Inputs: []core.ResolutionInput{
			{Kind: "cross_stack_pin", Resource: resource, LedgerDir: served},
		}}}
	}
	var asked []string
	if err := VerifyPinsWithin(pin("billing.aws_vpc.main"), refuseAllBut(&asked, served)); err != nil {
		t.Fatalf("an allowed pin was refused: %v", err)
	}
	if len(asked) != 1 || asked[0] != "billing "+served {
		t.Fatalf("the scope was asked about %v, want the pin's stack and ledger", asked)
	}
	for _, resource := range []string{"", "billing"} {
		if err := VerifyPinsWithin(pin(resource), refuseAllBut(&asked, served)); !errors.Is(err, ErrCrossOutsideScope) {
			t.Errorf("a pin naming %q: want ErrCrossOutsideScope, got %v", resource, err)
		}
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

// A neighbour ledger is opened by the scope, for a $cross and for a pin,
// so what the scope refuses on opening is refused here (UBI-334). A $cross
// folds the chain it opens and says so; a pin reads only the head and must
// not claim to. Pins on one ledger open it once.
func TestLedgerScope_OpensEveryNeighbour(t *testing.T) {
	neighborDir := t.TempDir()
	seedLedger(t, core.Open(neighborDir), core.Address{Stack: "networking", Type: "aws_vpc", Name: "main"}, `{"id":"vpc-123"}`)
	intent := intentFile("payments",
		ri("aws_db_instance", "db", OpCreate, `{"vpc_id":{"$cross":{"ledger_dir":"`+neighborDir+`","to":"networking.aws_vpc.main.id"}}}`),
	)
	const neighbour = "networking "
	var asked []string

	scope := refuseAllBut(&asked, neighborDir)
	p, err := Resolve(core.Open(t.TempDir()), singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(scope))
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.opened) == 0 {
		t.Fatal("the $cross was not opened through the scope")
	}
	for i, ref := range scope.opened {
		if ref != neighbour+neighborDir || !scope.folds[i] {
			t.Errorf("the $cross opened %s, folds %v", ref, scope.folds[i])
		}
	}

	p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[0])
	scope = refuseAllBut(&asked, neighborDir)
	if err := VerifyPinsWithin(p, scope); err != nil {
		t.Fatal(err)
	}
	if len(scope.opened) != 1 || scope.opened[0] != neighbour+neighborDir || scope.folds[0] {
		t.Errorf("two pins on one ledger opened %v, folds %v", scope.opened, scope.folds)
	}

	refusal := errors.New("holds another stack")
	scope = refuseAllBut(&asked, neighborDir)
	scope.refusal = refusal
	if _, err := Resolve(core.Open(t.TempDir()), singleProvider(newFakeSchema()), intent, nil, WithLedgerScope(scope)); !errors.Is(err, refusal) {
		t.Errorf("$cross: %v", err)
	}
	if err := VerifyPinsWithin(p, scope); !errors.Is(err, refusal) {
		t.Errorf("pin: %v", err)
	}
}
