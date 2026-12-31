package resolver

import (
	"context"
	"encoding/json"
	"errors"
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

func (s *testScope) OpenNeighbour(ctx context.Context, stack, ref string) (*core.Ledger, func() error, error) {
	s.opened = append(s.opened, stack+" "+ref)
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
	l := core.OpenStoreAt(nil, testBase+"/payments/")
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

// TestNoLedgerScope_RefusesEveryNeighbour: a caller that forgets to choose
// a scope reads no other stack's ledger, through any entry point, and is
// told what it forgot (UBI-331).
func TestNoLedgerScope_RefusesEveryNeighbour(t *testing.T) {
	const neighbour = "mem://acme-ledger/prod/networking/"
	opened := countingOpener(t)
	l := core.OpenStoreAt(nil, "mem://acme-ledger/prod/payments/")
	// Resolve is refused before it reads its own ledger, so this one can
	// be empty. OpenStoreAt is only here for the "stack" form.
	git := core.Open(t.TempDir())
	const byDir = `{"$cross":{"ledger_dir":"` + neighbour + `","to":"networking.aws_vpc.main.id"}}`
	const byStack = `{"$cross":{"stack":"networking","to":"networking.aws_vpc.main.id"}}`
	resolve := func(l *core.Ledger, intent *IntentFile, opts ...ResolveOption) error {
		_, err := Resolve(l, singleProvider(newFakeSchema()), intent, nil, opts...)
		return err
	}
	config := func(vpc string) *IntentFile {
		return intentFile("payments", ri("aws_db_instance", "db", OpCreate, `{"vpc_id":`+vpc+`}`))
	}
	lookup := intentFile("payments")
	lookup.DataSources = []DataSourceIntent{{Type: "data_aws_vpc", Name: "v", Lookup: json.RawMessage(`{"id":` + byDir + `}`)}}
	embedded, err := json.Marshal(`{"Resource":` + byDir + `}`)
	if err != nil {
		t.Fatal(err)
	}
	p := &core.Proposal{Resolution: core.Resolution{Inputs: []core.ResolutionInput{
		{Kind: "cross_stack_pin", Resource: "networking.aws_vpc.main", LedgerDir: neighbour, PinnedHead: "abc"},
	}}}

	for name, call := range map[string]func() error{
		"Resolve, ledger_dir":          func() error { return resolve(git, config(byDir)) },
		"Resolve, stack":               func() error { return resolve(l, config(byStack)) },
		"Resolve, in a data source":    func() error { return resolve(git, lookup) },
		"Resolve, in a JSON string":    func() error { return resolve(git, config(string(embedded))) },
		"Resolve, another option":      func() error { return resolve(git, config(byDir), WithInferredOp()) },
		"Resolve, WithLedgerScope nil": func() error { return resolve(git, config(byDir), WithLedgerScope(nil)) },
		"resolveCross": func() error {
			_, _, err := resolveCross(map[string]any{"ledger_dir": neighbour, "to": "networking.aws_vpc.main.id"}, "payments.aws_db_instance.db", git, nil)
			return err
		},
		"VerifyPinsWithin": func() error { return VerifyPinsWithin(p, nil) },
		"WalkPinChain":     func() error { _, err := WalkPinChain(context.Background(), p, nil); return err },
	} {
		err := call()
		if !errors.Is(err, ErrNoLedgerScope) || !strings.Contains(err.Error(), "the caller gave no ledger scope") || !strings.Contains(err.Error(), neighbour) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if *opened != 0 {
		t.Errorf("the neighbour ledger was opened %d time(s)", *opened)
	}

	// Nothing to refuse, nothing refused.
	if err := VerifyPinsWithin(&core.Proposal{}, nil); err != nil {
		t.Errorf("a proposal without pins: %v", err)
	}
	if hops, err := WalkPinChain(context.Background(), &core.Proposal{}, nil); err != nil || len(hops) != 0 {
		t.Errorf("a proposal without pins: %v, %v", hops, err)
	}
	if err := resolve(git, intentFile("payments", ri("aws_vpc", "main", OpCreate, `{"cidr_block":"10.0.0.0/16"}`))); err != nil {
		t.Errorf("an intent without a $cross: %v", err)
	}
}

// TestWalkPinChain_AsksTheScopeAtEveryHop: a neighbour's own pin leads to
// a third ledger, which the scope refuses.
func TestWalkPinChain_AsksTheScopeAtEveryHop(t *testing.T) {
	pA, _, _ := threeStackFixture(t)
	var asked []string
	networking, security := testBase+"/networking/", testBase+"/security/"

	scope := refuseAllBut(&asked, networking)
	hops, err := WalkPinChain(context.Background(), pA, scope)
	if !errors.Is(err, ErrCrossOutsideScope) || !strings.Contains(err.Error(), security) || hops != nil {
		t.Errorf("the second hop: %v, %v", hops, err)
	}
	if len(scope.opened) != 1 || !strings.HasSuffix(scope.opened[0], " "+networking) {
		t.Errorf("opened %v", scope.opened)
	}

	scope = refuseAllBut(&asked)
	if _, err := WalkPinChain(context.Background(), pA, scope); !errors.Is(err, ErrCrossOutsideScope) || len(scope.opened) != 0 {
		t.Errorf("the first hop: %v, opened %v", err, scope.opened)
	}

	scope = refuseAllBut(&asked, networking, security)
	if hops, err := WalkPinChain(context.Background(), pA, scope); err != nil || len(hops) != 2 || len(scope.opened) != 2 {
		t.Errorf("both allowed: %v, %v, opened %v", hops, err, scope.opened)
	}
}

// A neighbour ledger is opened by the scope, for a $cross and for a pin,
// so what the scope refuses on opening is refused here (UBI-334). Pins on one ledger open
// it once.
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
	for _, ref := range scope.opened {
		if ref != neighbour+neighborDir {
			t.Errorf("the $cross opened %s", ref)
		}
	}

	p.Resolution.Inputs = append(p.Resolution.Inputs, p.Resolution.Inputs[0])
	scope = refuseAllBut(&asked, neighborDir)
	if err := VerifyPinsWithin(p, scope); err != nil {
		t.Fatal(err)
	}
	if len(scope.opened) != 1 || scope.opened[0] != neighbour+neighborDir {
		t.Errorf("two pins on one ledger opened %v", scope.opened)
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

// TestResolve_OpensANeighbourOnce, or rather twice, however many references there are:
// one view of it is as the files have it, for the hash in the pin, and in one what is
// sensitive is hidden. The pins of the second reference are those of the first.
func TestResolve_OpensANeighbourOnce(t *testing.T) {
	neighbour, vpc := t.TempDir(), core.Address{Stack: "networking", Type: "aws_vpc", Name: "main"}
	seedLedger(t, core.Open(neighbour), vpc, `{"id":"vpc-123","token":"in clear"}`)
	state, _, err := core.Open(neighbour).FoldState(vpc)
	if err != nil {
		t.Fatal(err)
	}
	want, err := core.ObservedHash(state)
	if err != nil {
		t.Fatal(err)
	}
	schema := sensitiveToken{newFakeSchema()}
	cross := `{"vpc_id":{"$cross":{"ledger_dir":"` + neighbour + `","to":"networking.aws_vpc.main.id"}}}`
	var asked []string
	scope := refuseAllBut(&asked, neighbour)
	p, err := Resolve(core.Open(t.TempDir()), []DeclaredProvider{{Source: "test/provider", Version: "1.0.0", Schema: schema}},
		intentFile("payments", ri("aws_db_instance", "a", OpCreate, cross), ri("aws_db_instance", "b", OpCreate, cross), ri("aws_db_instance", "c", OpCreate, cross)), nil, WithLedgerScope(scope))
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.opened) != 2 {
		t.Errorf("it was opened %d times", len(scope.opened))
	}
	pins := 0
	for _, in := range p.Resolution.Inputs {
		if in.Kind != "cross_stack_pin" {
			continue
		}
		if pins++; in.ObservedHash != want {
			t.Errorf("the pin from %s has the hash %s, want %s", in.From, in.ObservedHash, want)
		}
	}
	if pins != 3 {
		t.Errorf("%d pins", pins)
	}
}

// sensitiveToken says that the token of an aws_vpc is sensitive.
type sensitiveToken struct{ *fakeSchema }

func (sensitiveToken) SensitivePlaces(typeName string) ([]string, bool) {
	if typeName == "aws_vpc" {
		return []string{"token"}, true
	}
	return nil, true
}
