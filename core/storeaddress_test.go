package core

import (
	"errors"
	"strings"
	"testing"
)

func TestStackAddress(t *testing.T) {
	for _, c := range []struct{ base, want string }{
		{"s3://acme", "s3://acme/billing/"},
		{"s3://acme/prod/", "s3://acme/prod/billing/"},
		{"s3://acme/prod?region=eu-west-1", "s3://acme/prod/billing/?region=eu-west-1"},
		{"s3://u:p@acme?region=eu-west-1", "s3://u:p@acme/billing/?region=eu-west-1"},
		{"/srv/ledgers/", "/srv/ledgers/billing/"},
		{"../what?not", "../what?not/billing/"},
	} {
		if got, err := StackAddress(c.base, "billing"); err != nil || got != c.want {
			t.Errorf("StackAddress(%q) = %q, %v; want %q", c.base, got, err, c.want)
		}
	}
	for _, store := range []string{"s3://u:%zzsecret@acme", "s3:u:secret@acme", "u:secret@acme"} {
		if got, err := OpenStoreForStack(nil, store, nil).StackAddress("billing"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s, which is not a store URI: %q, %v", store, got, err)
		}
	}

	l := OpenStoreForStack(nil, "s3://acme?region=eu-west-1", map[string]string{"billing": "gs://other/x"})
	for stack, want := range map[string]string{"billing": "gs://other/x/billing/", "orders": "s3://acme/orders/?region=eu-west-1"} {
		if got, err := l.StackAddress(stack); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", stack, got, err, want)
		}
	}
	if got, err := Open(t.TempDir()).StackAddress("orders"); err != nil || got != "" {
		t.Errorf("a git-local ledger: %q, %v", got, err)
	}
}

func TestSplitCredentials(t *testing.T) {
	safe, removed, err := SplitCredentials("s3://us%2fer:p%40ss@acme/x?token=t%2Fk&region=r&endpoint=http%3A%2F%2Feu%3Aep%40host%3Fsig%3Ds1")
	if err != nil {
		t.Fatal(err)
	}
	if want := "s3://acme/x?endpoint=http%3A%2F%2Fhost&region=r"; safe != want {
		t.Errorf("safe = %q, want %q", safe, want)
	}
	has := map[string]bool{}
	for _, r := range removed {
		has[r] = true
	}
	for _, want := range []string{"us/er", "us%2fer", "p@ss", "p%40ss", "t/k", "eu", "ep", "s1"} {
		if !has[want] {
			t.Errorf("%q is not in %q", want, removed)
		}
	}
	if _, removed, err := SplitCredentials("s3://acme/x?region=r&endpoint=host%3A9000"); err != nil || removed != nil {
		t.Errorf("an address with none: %q, %v", removed, err)
	}
}

func TestLedgerName(t *testing.T) {
	for in, want := range map[string]string{
		"../billing":               "../billing",
		"/srv/a@b?c":               "/srv/a@b?c",
		"s3://u:secret@acme/x?t=s": "s3://acme/x",
		"s3://u:%zzsecret@acme/x":  "(a store address that is not valid)",
	} {
		if got := LedgerName(in); got != want {
			t.Errorf("LedgerName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAccept_RefusesCredentials: a plan made before UBI-340 can have
// credentials in it, and accepting it would record them. One already
// recorded is read back as it is.
func TestAccept_RefusesCredentials(t *testing.T) {
	const address = "s3://u:secret@acme/billing/"
	proposals := map[string]func(*Proposal){
		"a pin": func(p *Proposal) {
			p.Resolution.Inputs = []ResolutionInput{{Kind: "cross_stack_pin", Resource: "billing.t.n", LedgerDir: address}}
		},
		"known dependents": func(p *Proposal) {
			p.Resolution.Inputs = []ResolutionInput{{Kind: "cross_stack_orphan_check", Resource: "payments.t.n", CheckedLedgerDirs: []string{"../x", address}}}
		},
		"a promotion": func(p *Proposal) {
			p.Intent.Sources = append(p.Intent.Sources, IntentSource{Kind: "promotion", Ref: "x", Base: address})
		},
		"an address that does not parse": func(p *Proposal) {
			p.Resolution.Inputs = []ResolutionInput{{Kind: "cross_stack_pin", Resource: "billing.t.n", LedgerDir: "s3://u:%zzsecret@acme"}}
		},
	}
	for name, with := range proposals {
		l := Open(t.TempDir())
		p := inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", Delta{})
		with(p)
		_, err := Accept(l, p)
		if !errors.Is(err, ErrCredentialsInProposal) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
		if head, _ := l.Head(); head != "" {
			t.Errorf("%s: it was recorded", name)
		}
	}

	l := Open(t.TempDir())
	p := inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", Delta{})
	proposals["a pin"](p)
	hash, err := Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finalizeAndAppend(l, p, hash, &Acceptance{Method: MethodLocal, Approvers: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := l.Read(hash); err != nil || got.Resolution.Inputs[0].LedgerDir != address {
		t.Errorf("recorded before: %+v, %v", got, err)
	}

	l = Open(t.TempDir())
	p = inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", Delta{}, ResolutionInput{Kind: "cross_stack_pin", Resource: "billing.t.n", LedgerDir: "s3://acme/billing/?region=r&profile=p"})
	if _, err := Accept(l, p); err != nil {
		t.Errorf("without credentials: %v", err)
	}
}
