package core

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestWhere_IsWhatTheSettingsWere: a plan can't say another place than the stack's
// settings had, or leave it out. An entry that has none is from before.
func TestWhere_IsWhatTheSettingsWere(t *testing.T) {
	l := Open(t.TempDir())
	acceptSettings(t, l, StackSettings{Providers: []SettingsProvider{terraformAWS("5.60.0", "eu-west-1"), ubxKubernetes("1.4.0")}})
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	plan := func(name string) *Proposal {
		p := &Proposal{SchemaVersion: 1, Stack: settingsStack, Kind: KindChange, Intent: Intent{Summary: "x"}, Status: StatusDraft, Resolution: Resolution{ResolvedAt: "2026-12-28T12:00:00Z"},
			CostDelta: CostDelta{MonthlyUSD: json.RawMessage(`0`)}, BlastRadius: BlastRadius{Creates: 1},
			Delta: Delta{Creates: []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"aws_x","name":"` + name + `","config":{},"provider":{"source":"hashicorp/aws","version":"5.60.0"}}`)}}}
		if err := l.SetParent(p, head); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := plan("a")
	if got := p.Resolution.Providers; len(got) != 1 || got[0].Source != "hashicorp/aws" || got[0].Config["region"] != "eu-west-1" {
		t.Fatalf("%+v", got)
	}
	if err := l.VerifyPlan(p, nil); err != nil {
		t.Error(err)
	}
	for name, edit := range map[string]func(*Proposal){
		"another region": func(p *Proposal) { p.Resolution.Providers[0].Config = ProviderSettings{"region": "eu-central-1"} },
		"no region":      func(p *Proposal) { p.Resolution.Providers[0].Config = nil },
		"nothing":        func(p *Proposal) { p.Resolution.Providers = nil },
		"one more": func(p *Proposal) {
			p.Resolution.Providers = append(p.Resolution.Providers, StackProvider{Source: "kubernetes", Version: "1.4.0", Schema: "ubiquex/kubernetes"})
		},
	} {
		p := plan("a")
		edit(p)
		if err := l.VerifyPlan(p, nil); !errors.Is(err, ErrDisagreesWithLedger) {
			t.Errorf("%s: %v", name, err)
		}
	}
	now := func(config ProviderSettings) StackProviders {
		return StackProviders{"hashicorp/aws": {Source: "hashicorp/aws", Version: "5.60.0", Config: config}}
	}
	if err := l.VerifyPlan(p, now(ProviderSettings{"region": "eu-west-1"})); err != nil {
		t.Error(err)
	}
	for _, config := range []ProviderSettings{nil, {"region": "eu-central-1"}, {"region": "eu-west-1", "profile": "x"}} {
		if err := l.VerifyPlan(p, now(config)); !errors.Is(err, ErrOtherProviderSettings) || !refusesPlan(err) {
			t.Errorf("%v: %v", config, err)
		}
	}

	// As an older ubx recorded it.
	old := plan("b")
	old.Resolution.Providers = nil
	old.Status = StatusAccepted
	old.Acceptance = &Acceptance{Approvers: []string{"somebody"}, AcceptedAt: "2026-12-28T12:00:01Z", Method: "local"}
	if old.ID, err = Hash(old); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(old); err != nil {
		t.Fatal(err)
	}
	if err := l.VerifyPlan(old, now(ProviderSettings{"region": "eu-central-1"})); err != nil {
		t.Errorf("an entry from before: %v", err)
	}
}
