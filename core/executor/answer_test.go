package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// answers is a provider that makes a change and answers it with state and lookup.
type answers struct {
	*obedient
	state, lookup string
}

func (a answers) ApplyResourceChange(ctx context.Context, schema any, typeName string, prior, planned json.RawMessage, private []byte) (json.RawMessage, json.RawMessage, error) {
	if _, _, err := a.obedient.ApplyResourceChange(ctx, schema, typeName, prior, planned, private); err != nil {
		return nil, nil, err
	}
	return json.RawMessage(a.state), json.RawMessage(a.lookup), nil
}

// TestShip_WhateverTheAnswerIsTheChangeIsRecorded: once a provider said that a
// change was made, there is no state and no lookup that keeps the entry from being
// written, sealed and read back (UBI-414).
func TestShip_WhateverTheAnswerIsTheChangeIsRecorded(t *testing.T) {
	for state, why := range map[string]string{
		"":                      "it is not something that ubx can read",
		"null":                  "the provider gave none back",
		`{"id":`:                "it is not something that ubx can read",
		`{"id":NaN}`:            "it is not something that ubx can read",
		`{"id":1e999999999}`:    "it is not something that ubx can read",
		`{"id":"a"} {"id":"b"}`: "it is not something that ubx can read",
	} {
		for _, lookup := range []string{`{"id":"i-1"}`, "", `{"id":1e999999999}`, "{"} {
			c := newTimed(t)
			p := c.accept(c.resolve(widgets("create", "a")))
			rec, err := Ship(c.ctx, c.l, SingleApplierPool(answers{c.o, state, lookup}, nil), p)
			if err != nil {
				t.Errorf("%q, %q: %v", state, lookup, err)
				continue
			}
			ra := rec.Resources[0]
			if rec.Summary.Outcome != "applied" || ra.StateMissing != why || len(ra.ProviderResult) > 0 {
				t.Errorf("%q, %q: %s, %+v", state, lookup, rec.Summary.Outcome, ra)
			}
			if known := lookup == `{"id":"i-1"}`; known != (len(ra.Lookup) > 0) || known == strings.Contains(ra.StateMissingSays(), "nothing to find the resource by") {
				t.Errorf("%q, %q: found by %q, and it says %q", state, lookup, ra.Lookup, ra.StateMissingSays())
			}
			if _, err := c.l.ApplyAttempts(p.ID); err != nil {
				t.Errorf("%q, %q: read back: %v", state, lookup, err)
			}
			if why, err := c.l.StateMissing(core.Address{Stack: "payments", Type: "fake_widget", Name: "a"}); err != nil || why != ra.StateMissing {
				t.Errorf("%q, %q: the ledger says %q, %v", state, lookup, why, err)
			}
		}
	}
}
