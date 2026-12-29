package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/internal/ledgertest"
)

// A data source and a resource can share an address (UBI-339). These plan
// and ship as ubx does, with the real resolver: a widget this stack holds,
// and somebody else's widget that a data source of the same name read.

// widgetSchema accepts every type and knows only that id is the provider's.
type widgetSchema struct{}

func (widgetSchema) HasType(string) bool                 { return true }
func (widgetSchema) IsComputed(_, attr string) bool      { return attr == "id" }
func (widgetSchema) IsProviderOwned(_, attr string) bool { return attr == "id" }
func (widgetSchema) IsSensitive(string, string) bool     { return false }
func (widgetSchema) UnknownConfigKeys(string, map[string]interface{}) []resolver.ConfigKeyIssue {
	return nil
}
func (widgetSchema) MissingRequiredKeys(string, map[string]interface{}) []resolver.RequiredAttributeIssue {
	return nil
}

var (
	logsAddr = core.Address{Stack: "payments", Type: "fake_widget", Name: "logs"}
	attAddr  = core.Address{Stack: "payments", Type: "fake_attachment", Name: "att"}
	readLogs = resolver.IntentFile{DataSources: []resolver.DataSourceIntent{{Type: "fake_widget", Name: "logs", Lookup: json.RawMessage(`{"id":"theirs"}`)}}}
	logsV2   = resolver.ResourceIntent{Type: "fake_widget", Name: "logs", Op: "modify", Config: json.RawMessage(`{"value":"v2"}`)}
)

const theirState = `{"id":"theirs","value":"theirs"}`

type sharedAddress struct {
	*testing.T
	l    *core.Ledger
	fake *fakeApplier
}

// newSharedAddress ships logs and an attachment that depends on it, in one
// change, so a destroy of both has a dependent in the same batch. Then a
// data source called logs reads theirs.
func newSharedAddress(t *testing.T) *sharedAddress {
	t.Helper()
	w := &sharedAddress{t, core.Open(t.TempDir()), newFakeApplier()}
	w.fake.setState("theirs", json.RawMessage(theirState))
	w.applies(w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{
		{Type: "fake_widget", Name: "logs", Op: "create", Config: json.RawMessage(`{"value":"v1"}`)},
		{Type: "fake_attachment", Name: "att", Op: "create", Config: json.RawMessage(`{"value":"att"}`), DependsOn: []string{logsAddr.String()}},
	}})))
	w.accept(w.resolve(readLogs))
	return w
}

func (w *sharedAddress) resolve(in resolver.IntentFile) *core.Proposal {
	w.Helper()
	in.SchemaVersion, in.Kind, in.Stack, in.Intent.Summary = 1, resolver.IntentFileKind, "payments", "test"
	p, err := resolver.Resolve(w.l, []resolver.DeclaredProvider{{Source: "acme/fake", Version: "1.0.0",
		Schema: widgetSchema{}, Reader: w.fake, ProviderConfig: json.RawMessage(`{}`)}}, &in, nil)
	if err != nil {
		w.Fatal(err)
	}
	return p
}

func (w *sharedAddress) accept(p *core.Proposal) *core.Proposal {
	w.Helper()
	p, err := ledgertest.Accept(w.l, p)
	if err != nil {
		w.Fatal(err)
	}
	return p
}

func (w *sharedAddress) applies(p *core.Proposal) {
	w.Helper()
	rec, err := Ship(context.Background(), w.l, SingleApplierPool(w.fake, nil), p)
	if err != nil {
		w.Fatal(err)
	}
	if rec.Summary.Outcome != "applied" {
		b, _ := json.Marshal(rec.Resources)
		w.Fatalf("outcome %s: %s", rec.Summary.Outcome, b)
	}
}

// live is the value logs has at the provider, "" once it is gone.
func (w *sharedAddress) live(id string) string {
	var state struct{ Value string }
	if raw, ok := w.fake.resources[id]; ok {
		if err := json.Unmarshal(raw, &state); err != nil {
			w.Fatal(err)
		}
	}
	return state.Value
}

func (w *sharedAddress) wantLive(logs, theirs string) {
	w.Helper()
	if got := w.live("created-1"); got != logs {
		w.Errorf("our logs is %q at the provider, want %q", got, logs)
	}
	if got := w.live("theirs"); got != theirs {
		w.Errorf("the object the data source read is %q, want %q", got, theirs)
	}
}

func TestShip_ActsOnTheResourceNotTheDataSource(t *testing.T) {
	t.Run("destroy with a dependent in the same batch", func(t *testing.T) {
		w := newSharedAddress(t)
		w.applies(w.accept(w.resolve(resolver.IntentFile{Destroys: []string{logsAddr.String(), attAddr.String()}})))
		w.wantLive("", "theirs")
	})
	t.Run("destroy when what the data source read is gone", func(t *testing.T) {
		w := newSharedAddress(t)
		w.applies(w.accept(w.resolve(resolver.IntentFile{Destroys: []string{attAddr.String()}})))
		w.fake.deleteState("theirs")
		w.applies(w.accept(w.resolve(resolver.IntentFile{Destroys: []string{logsAddr.String()}})))
		w.wantLive("", "")
	})
	t.Run("modify", func(t *testing.T) {
		w := newSharedAddress(t)
		w.applies(w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{logsV2}})))
		w.wantLive("v2", "theirs")
	})
	// The resolver refuses a data source and a resource with one address in
	// one intent, so only a proposal written by hand holds both.
	t.Run("modify beside a data source read", func(t *testing.T) {
		w := newSharedAddress(t)
		p := w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{logsV2}})
		p.Resolution.Inputs = append(w.resolve(readLogs).Resolution.Inputs, p.Resolution.Inputs...)
		w.applies(w.accept(p))
		w.wantLive("v2", "theirs")
	})
}

// noProvider fails the test if anything asks for a provider.
type noProvider struct{ t *testing.T }

func (n noProvider) Get(context.Context, string, string) (Applier, json.RawMessage, error) {
	n.t.Error("a provider was asked for")
	return nil, nil, errors.New("no provider")
}

// oldPlan is p as an ubx before UBI-339 made it: the lookup it planned for
// logs is the data source's.
func oldPlan(t *testing.T, p *core.Proposal) *core.Proposal {
	t.Helper()
	for i := range p.Resolution.Inputs {
		if in := &p.Resolution.Inputs[i]; in.Resource == logsAddr.String() && len(in.Lookup) > 0 {
			in.Lookup = json.RawMessage(`{"id": "theirs"}`)
			return p
		}
	}
	t.Fatal("p has no lookup for logs")
	return nil
}

func TestShip_RefusesADataSourcesLookup(t *testing.T) {
	destroy := resolver.IntentFile{Destroys: []string{logsAddr.String(), attAddr.String()}}
	modify := resolver.IntentFile{Resources: []resolver.ResourceIntent{logsV2}}
	revert := func(w *sharedAddress) *core.Proposal {
		w.fake.setState("created-1", json.RawMessage(`{"id":"created-1","value":"changed by hand"}`))
		lookup, _, err := w.l.LastLookup(logsAddr)
		if err != nil {
			w.Fatal(err)
		}
		res, err := core.RunScan(context.Background(), w.fake, w.l, core.ScanRequest{Address: logsAddr, CurrentState: lookup})
		if err != nil {
			w.Fatal(err)
		}
		p, err := core.GenerateRevertProposal(w.l, "payments", res)
		if err != nil {
			w.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name  string
		plan  func(w *sharedAddress) *core.Proposal
		logs  string // logs at the provider before the plan, and once it is made again and applied
		after string
		again string
	}{
		{"destroy", func(w *sharedAddress) *core.Proposal { return w.resolve(destroy) }, "v1", "", "Plan the change again"},
		{"modify", func(w *sharedAddress) *core.Proposal { return w.resolve(modify) }, "v1", "v2", "Plan the change again"},
		{"revert", revert, "changed by hand", "v1", "on the resource again, without --lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSharedAddress(t)
			p := w.accept(oldPlan(t, tc.plan(w)))
			_, err := Ship(context.Background(), w.l, noProvider{t}, p)
			if !errors.Is(err, core.ErrDisagreesWithLedger) {
				t.Fatalf("got %v, want ErrDisagreesWithLedger", err)
			}
			for _, want := range []string{"nothing was applied", logsAddr.String(), tc.again} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}
			if attempts, err := w.l.ApplyAttempts(p.ID); err != nil || len(attempts) != 0 {
				t.Errorf("%d apply records, %v; want none", len(attempts), err)
			}
			w.wantLive(tc.logs, "theirs")

			// The refused proposal stays in the ledger, and what is made
			// after it is right all the same.
			w.applies(w.accept(tc.plan(w)))
			w.wantLive(tc.after, "theirs")
		})
	}
}

// A proposal already applied with such a lookup is still reported as
// applied: there is nothing left to refuse.
func TestShip_AppliedWithADataSourcesLookup_StaysApplied(t *testing.T) {
	for name, in := range map[string]resolver.IntentFile{
		"destroy": {Destroys: []string{logsAddr.String()}},
		"modify":  {Resources: []resolver.ResourceIntent{logsV2}},
	} {
		w := newSharedAddress(t)
		w.applies(w.accept(w.resolve(resolver.IntentFile{Destroys: []string{attAddr.String()}})))
		p := w.accept(oldPlan(t, w.resolve(in)))
		rec, err := w.l.BeginApply(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		rec.Resources = []*core.ResourceApply{{Address: logsAddr, Transitions: []core.Transition{{State: core.ResourceApplied, At: nowRFC3339()}}}}
		if err := w.l.SaveApplyProgress(rec); err != nil {
			t.Fatal(err)
		}
		if _, err := Ship(context.Background(), w.l, SingleApplierPool(w.fake, nil), p); !errors.Is(err, ErrAlreadyApplied) {
			t.Errorf("%s: got %v, want ErrAlreadyApplied", name, err)
		}
	}
}

// A lookup that is the resource's own is never refused, though a data
// source has used it too.
func TestShip_AcceptsALookupTheDataSourceSharesWithTheResource(t *testing.T) {
	l, fake := core.Open(t.TempDir()), newFakeApplier()
	w := &sharedAddress{t, l, fake}
	fake.setState("theirs", json.RawMessage(theirState))
	w.accept(w.resolve(readLogs))

	// What the data source read is adopted under the same name.
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: logsAddr, CurrentState: json.RawMessage(`{"id":"theirs"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != core.ScanNew {
		t.Fatalf("scan outcome %v, want new: reading a data source does not record the resource", res.Outcome)
	}
	p, err := core.GenerateProposal(l, "payments", res)
	if err != nil {
		t.Fatal(err)
	}
	w.accept(p)
	w.accept(w.resolve(readLogs))
	w.applies(w.accept(w.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{logsV2}})))
	if got := w.live("theirs"); got != "v2" {
		t.Errorf("value %q, want v2", got)
	}
}
