package executor

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// earlier is the proposals p says may have created c's widget already.
func (c *oneChange) earlier(p *core.Proposal) []string {
	var out []string
	for _, in := range p.Resolution.Inputs {
		if in.IsEarlierCreate() && in.Resource == c.addr.String() {
			out = append(out, in.From)
		}
	}
	return out
}

func (c *oneChange) createAgain() *core.Proposal {
	c.Helper()
	return c.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{
		{Type: "fake_widget", Name: c.addr.Name, Op: "create", Config: json.RawMessage(`{"value":"again"}`)}}})
}

// TestPlan_NamesAnEarlierCreateThatMayHaveGoneThrough: whoever approves a
// create is told that an earlier one of the address may have gone through,
// and a create that does not say so is refused (UBI-353). Once the ledger
// knows more, nothing is said.
func TestPlan_NamesAnEarlierCreateThatMayHaveGoneThrough(t *testing.T) {
	c := newOneChange(t, "create")
	if got := c.earlier(c.createAgain()); len(got) != 0 {
		t.Errorf("approved, and never tried: %v", got)
	}
	before := c.accept(c.createAgain()) // approved when nothing was unknown
	c.interrupted()
	c.fake.deleteState("created-by-the-first-call")

	again := c.createAgain()
	if got := c.earlier(again); !slices.Equal(got, []string{c.p.ID}) {
		t.Fatalf("names %v, want %s", got, c.p.ID)
	}
	for _, silent := range []*core.Proposal{before, func() *core.Proposal { p := *again; p.Resolution.Inputs = nil; return &p }()} {
		if err := c.l.VerifyPlan(silent, nil); !errors.Is(err, core.ErrDisagreesWithLedger) || !strings.Contains(err.Error(), c.p.ID) || !strings.Contains(err.Error(), "does not say") {
			t.Errorf("a create that does not say so: %v", err)
		}
	}
	if _, err := Ship(context.Background(), c.l, c.pool, "", before); !errors.Is(err, core.ErrDisagreesWithLedger) {
		t.Errorf("ship: %v", err)
	}

	again = c.accept(again)
	c.applies(again)
	if _, err := Ship(context.Background(), c.l, c.pool, "", c.p, CreateAgain(c.addr)); !errors.Is(err, core.ErrDisagreesWithLedger) || !strings.Contains(err.Error(), again.ID) {
		t.Errorf("the first one, after that: %v", err)
	}
	c.applies(c.accept(c.resolve(resolver.IntentFile{Destroys: []string{c.addr.String()}})))
	if got := c.earlier(c.createAgain()); len(got) != 0 {
		t.Errorf("it was created and destroyed since: %v", got)
	}
}

// TestPlan_FailedBeforeItWasSentIsNoEarlierCreate: a create that is known
// not to have reached the provider leaves nothing to look for, and is
// applied again without a question.
func TestPlan_FailedBeforeItWasSentIsNoEarlierCreate(t *testing.T) {
	c := newOneChange(t, "create")
	c.fake.unsendable = errors.New("string required")
	c.wants(c.ship(), core.ResourceFailed, "")
	c.fake.unsendable = nil
	if got := c.earlier(c.createAgain()); len(got) != 0 {
		t.Errorf("names %v", got)
	}
	c.wants(c.ship(), core.ResourceApplied, "")
}
