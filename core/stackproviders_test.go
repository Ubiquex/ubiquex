package core

import (
	"errors"
	"strings"
	"testing"
)

// TestStackProviders_Check: what a plan names is compared with what the stack
// has now. What either of them does not know is not, and neither is a provider
// that the stack does not have.
func TestStackProviders_Check(t *testing.T) {
	stack := StackProviders{
		"aws":           {Source: "aws", Version: "1.5.0", Schema: "ubiquex/aws"},
		"hashicorp/aws": {Source: "hashicorp/aws", Version: "6.61.0"},
		"unpinned":      {Source: "unpinned"},
	}
	for _, c := range []struct {
		planned *ProviderRef
		says    string // "" if it is fine
	}{
		{nil, ""},
		{&ProviderRef{Source: "aws", Version: "1.5.0", Schema: "ubiquex/aws"}, ""},
		{&ProviderRef{Source: "aws"}, ""},
		{&ProviderRef{Source: "aws", Version: "1.5.0"}, ""},
		{&ProviderRef{Source: "unpinned", Version: "1.0.0"}, ""},
		{&ProviderRef{Source: "other", Version: "1.0.0"}, ""},
		{&ProviderRef{Source: "aws", Version: "1.4.0", Schema: "ubiquex/aws"}, `provider "aws" is pinned to ubiquex/aws 1.5.0 now, and was pinned to ubiquex/aws 1.4.0 then`},
		{&ProviderRef{Source: "aws", Version: "1.5.0", Schema: "acme/aws"}, `provider "aws" is pinned to ubiquex/aws 1.5.0 now, and was pinned to acme/aws 1.5.0 then`},
		{&ProviderRef{Source: "hashicorp/aws", Version: "6.60.0"}, `provider "hashicorp/aws" is pinned to 6.61.0 now, and was pinned to 6.60.0 then`},
	} {
		err := stack.Check(c.planned)
		if c.says == "" && err != nil || c.says != "" && (!errors.Is(err, ErrOtherProviderVersion) || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%+v: got %v, want %q", c.planned, err, c.says)
		}
		if err := StackProviders(nil).Check(c.planned); err != nil {
			t.Errorf("nothing is known of the stack, %+v: %v", c.planned, err)
		}
	}
	if err := stack.Check(&ProviderRef{}); !errors.Is(err, ErrUnnamedProvider) {
		t.Errorf("one with no name: %v", err)
	}
	if err := (StackProviders{"": {}}).Check(&ProviderRef{}); err != nil {
		t.Errorf("the only provider there is has no name either: %v", err)
	}
	if !stack.Declares("aws") || stack.Declares("other") || !StackProviders(nil).Declares("other") || (StackProviders{}).Declares("aws") {
		t.Error("Declares")
	}
}

// TestVerifyPlan_ProviderVersion: a proposal that needs no apply sends nothing,
// so it is not held to a version. What disagrees with the ledger is said first.
func TestVerifyPlan_ProviderVersion(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	adoptForTest(t, l, addr, []byte(`{"id":"1"}`))
	stack := StackProviders{"one": {Source: "one", Version: "2"}}
	read := func(p *Proposal) { p.Resolution.Inputs[0].Provider = &ProviderRef{Source: "one", Version: "1"} }
	if err := l.VerifyPlan(planOn(t, l, KindDriftAdopt, addr, false, read), stack); err != nil {
		t.Errorf("a keep: %v", err)
	}
	revert := planOn(t, l, KindDriftRevert, addr, false, read)
	if err := l.VerifyPlan(revert, stack); !errors.Is(err, ErrOtherProviderVersion) {
		t.Errorf("a revert: %v", err)
	}
	revert.Resolution.Inputs[0].Lookup = []byte(`{"id":"2"}`)
	if err := l.VerifyPlan(revert, stack); !errors.Is(err, ErrDisagreesWithLedger) {
		t.Errorf("a revert that disagrees too: %v", err)
	}
}
