package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestWithStack(t *testing.T) {
	for _, c := range []struct{ base, want string }{
		{"s3://acme", "s3://acme/billing/"},
		{"s3://acme/prod/", "s3://acme/prod/billing/"},
		{"s3://acme/prod?region=eu-west-1", "s3://acme/prod/billing/?region=eu-west-1"},
		{"s3://u:p@acme?region=eu-west-1", "s3://u:p@acme/billing/?region=eu-west-1"},
	} {
		if got, err := WithStack(c.base, "billing"); err != nil || got != c.want {
			t.Errorf("WithStack(%q) = %q, %v; want %q", c.base, got, err, c.want)
		}
	}
	for _, store := range []string{"s3://u:%zzsecret@acme", "s3:u:secret@acme", "u:secret@acme"} {
		if got, err := WithStack(store, "billing"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s, which is not a store URI: %q, %v", store, got, err)
		}
	}
}

// TestStackAddress: a stack whose ledger is beside this one's is found by its
// name, in the same store and with the same login.
func TestStackAddress(t *testing.T) {
	for own, want := range map[string]string{
		"s3://acme/payments/":                           "s3://acme/orders/",
		"s3://acme/prod/payments":                       "s3://acme/prod/orders/",
		"s3://u:p@acme/prod/payments/?region=r&token=t": "s3://u:p@acme/prod/orders/?region=r&token=t",
		"s3://acme":                   "",
		"s3://acme/?region=eu-west-1": "",
	} {
		if got, err := OpenStoreAt(nil, own).StackAddress("orders"); err != nil || got != want {
			t.Errorf("beside %s: %q, %v; want %q", own, got, err, want)
		}
	}
	if got, err := Open(t.TempDir()).StackAddress("orders"); err != nil || got != "" {
		t.Errorf("a git-local ledger: %q, %v", got, err)
	}
	for _, own := range []string{"s3://u:%zzsecret@acme/x/", "u:secret@acme/x"} {
		if got, err := OpenStoreAt(nil, own).StackAddress("orders"); got != "" || err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s, which is not a store URI: %q, %v", own, got, err)
		}
	}
}

// TestWithLogin: the login that opened one ledger opens those beside it, and is
// given to no other.
func TestWithLogin(t *testing.T) {
	l := OpenStoreAt(nil, "s3://u:p@acme/prod/payments/?region=r&token=t")
	for ref, want := range map[string]string{
		"s3://acme/prod/orders/?region=r":     "s3://u:p@acme/prod/orders/?region=r&token=t",
		"s3://acme/prod/payments/?region=r":   "s3://u:p@acme/prod/payments/?region=r&token=t",
		"s3://v:q@acme/prod/orders/?region=r": "s3://v:q@acme/prod/orders/?region=r",
		"s3://acme/dev/orders/?region=r":      "s3://acme/dev/orders/?region=r",
		"s3://other/prod/orders/?region=r":    "s3://other/prod/orders/?region=r",
		"s3://acme/prod/orders/?region=r2":    "s3://acme/prod/orders/?region=r2",
		"/srv/orders":                         "/srv/orders",
	} {
		if got := l.WithLogin(ref); got != want {
			t.Errorf("WithLogin(%q) = %q, want %q", ref, got, want)
		}
	}
	if got := Open("x").WithLogin("s3://acme/x/"); got != "s3://acme/x/" {
		t.Errorf("a directory has no login: %q", got)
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

// TestAccept_RefusesCredentials: a proposal that a person wrote can have
// credentials in it, and accepting it would record them.
func TestAccept_RefusesCredentials(t *testing.T) {
	const address = "s3://u:secret@acme/billing/"
	resource := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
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
		"a create": func(p *Proposal) {
			p.Delta.Creates = []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"a","config":{"name":"a"},"sources":[{"kind":"document","ref":"a.md"},{"kind":"promotion","base":"` + address + `"}]}`)}
			p.BlastRadius.Creates = 1
		},
		"a modify": func(p *Proposal) {
			p.Delta.Modifies = []Modification{{Target: resource, Sources: []IntentSource{{Kind: "promotion", Base: address}}}}
			p.BlastRadius.Modifies, p.Resolution.Inputs = 1, []ResolutionInput{{Kind: "live_state", Resource: resource.String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"1"}`)}}
		},
		"a destroy": func(p *Proposal) {
			p.Delta.Destroys = []DestroyEntry{{Address: resource, State: json.RawMessage(`{}`), Sources: []IntentSource{{Kind: "promotion", Base: address}}}}
			p.BlastRadius.Destroys, p.Resolution.Inputs = 1, []ResolutionInput{{Kind: "destroy_target", Resource: resource.String(), ObservedHash: "x", Lookup: json.RawMessage(`{"id":"1"}`)}}
		},
		"an address that does not parse": func(p *Proposal) {
			p.Resolution.Inputs = []ResolutionInput{{Kind: "cross_stack_pin", Resource: "billing.t.n", LedgerDir: "s3://u:%zzsecret@acme"}}
		},
	}
	for name, with := range proposals {
		l := Open(t.TempDir())
		begins := begun(t, l, "payments")
		p := inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", Delta{})
		with(p)
		_, err := acceptIn(l, p)
		if !errors.Is(err, ErrCredentialsInProposal) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
		if head, _ := l.Head(); head != begins {
			t.Errorf("%s: it was recorded", name)
		}
	}

	l := Open(t.TempDir())
	p := inputForTest(t, l, KindChange, "2026-12-25T00:00:00Z", Delta{}, ResolutionInput{Kind: "cross_stack_pin", Resource: "billing.t.n", LedgerDir: "s3://acme/billing/?region=r&profile=p"})
	if _, err := acceptIn(l, p); err != nil {
		t.Errorf("without credentials: %v", err)
	}
}
