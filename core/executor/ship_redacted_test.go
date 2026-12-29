package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/ledgertest"
)

// UBI-330: a $redacted marker is a salted fingerprint of a sensitive
// attribute, never the secret, so ship declines any create or modify
// whose value carries one, wherever it sits: as the value, nested in an
// object or array, or inside a JSON-encoded string, which is where the
// resolver re-encodes a $cross it resolved inside a policy document. The
// create and the modify go through one detector (core.RedactedPaths), and
// these two tests keep them matched.

const redactedMarker = `{"$redacted":{"sha256":"ab12"}}`

// redactedPlacements is every shape a marker can arrive in, with the path
// the decline must name.
var redactedPlacements = []struct {
	name, attr, value, path string
}{
	{"as the value", "password", redactedMarker, "password"},
	{"nested in an object", "settings", `{"auth":` + redactedMarker + `}`, "settings.auth"},
	{"in an array", "keys", `["plain",` + redactedMarker + `]`, "keys.1"},
	{"inside a JSON-encoded string", "policy", jsonEncodedString(`{"password":` + redactedMarker + `}`), "policy"},
}

func jsonEncodedString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestShip_CreateWithRedactedValue_Declined_NothingSent(t *testing.T) {
	for _, c := range redactedPlacements {
		t.Run(c.name, func(t *testing.T) {
			l := core.Open(t.TempDir())
			fake := newFakeApplier()
			addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "w"}
			config := `{"value":"would-be-created",` + `"` + c.attr + `":` + c.value + `}`
			p := acceptChange(t, l, "payments", []json.RawMessage{changeCreateJSON(t, addr, config)})

			sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), p)
			if err != nil {
				t.Fatalf("ship: %v", err)
			}
			if sealed.Summary.Outcome != "failed" {
				t.Fatalf("outcome = %q, want failed", sealed.Summary.Outcome)
			}
			ra := sealed.Resources[0]
			if st, _ := ra.LastState(); st != core.ResourcePending {
				t.Fatalf("last state = %s, want pending: declined before in_flight, so nothing may exist", st)
			}
			if len(ra.Errors) != 1 || ra.Errors[0].Classification != core.ErrorTerminal {
				t.Fatalf("errors = %+v, want exactly one terminal decline", ra.Errors)
			}
			msg := ra.Errors[0].Message
			if !strings.Contains(msg, "at "+c.path+" are redacted") || !strings.Contains(msg, "a redacted value can't be applied") {
				t.Fatalf("the decline must name %s and say a redacted value can't be applied, got: %s", c.path, msg)
			}
			if n := fake.applyCalls["would-be-created"]; n != 0 {
				t.Fatalf("ApplyResourceChange was called %d time(s); the provider must never be sent a fingerprint", n)
			}
		})
	}
}

func TestShip_ModifyWithRedactedValue_Declined_NothingSent(t *testing.T) {
	for _, c := range redactedPlacements {
		t.Run(c.name, func(t *testing.T) {
			l := core.Open(t.TempDir())
			fake := newFakeApplier()
			addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "w"}
			adoptFake(t, l, fake, addr, "v1")
			state, _, err := l.FoldState(addr)
			if err != nil {
				t.Fatal(err)
			}
			hash, err := core.ObservedHash(state)
			if err != nil {
				t.Fatal(err)
			}
			head, err := l.Head()
			if err != nil {
				t.Fatal(err)
			}
			p, err := ledgertest.Accept(l, &core.Proposal{
				SchemaVersion: core.SchemaVersion,
				Stack:         "payments",
				Parent:        head,
				Kind:          core.KindChange,
				Intent:        core.Intent{Summary: "modify carrying a redacted value"},
				Delta: core.Delta{Modifies: []core.Modification{{
					Target: addr,
					After:  map[string]json.RawMessage{c.attr: json.RawMessage(c.value)},
				}}},
				Resolution: core.Resolution{
					ResolvedAt: time.Now().UTC().Format(time.RFC3339),
					Inputs:     []core.ResolutionInput{{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: lookupJSON(addr)}},
				},
				CostDelta:   core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
				BlastRadius: core.BlastRadius{Modifies: 1},
				Status:      core.StatusDraft,
			})
			if err != nil {
				t.Fatalf("accept: %v", err)
			}

			sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), p)
			if err != nil {
				t.Fatalf("ship: %v", err)
			}
			if sealed.Summary.Outcome != "failed" {
				t.Fatalf("outcome = %q, want failed", sealed.Summary.Outcome)
			}
			ra := sealed.Resources[0]
			if st, _ := ra.LastState(); st != core.ResourcePending {
				t.Fatalf("last state = %s, want pending", st)
			}
			if len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "at "+c.path+" are redacted") {
				t.Fatalf("errors = %+v, want one decline naming %s", ra.Errors, c.path)
			}
			if n := fake.applyCalls[addr.String()]; n != 0 {
				t.Fatalf("ApplyResourceChange was called %d time(s); the provider must never be sent a fingerprint", n)
			}
		})
	}
}
