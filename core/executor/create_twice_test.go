package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestShip_CreateMadeLiveSinceIsRefused: Ship's own gate, for a caller that
// did not check. Two accepted changes create one address. The one shipped
// second is refused, and the provider is not asked to create anything.
func TestShip_CreateMadeLiveSinceIsRefused(t *testing.T) {
	for _, firstShips := range []bool{true, false} {
		l, fake := core.Open(t.TempDir()), newFakeApplier()
		addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "a"}
		one := acceptChange(t, l, "payments", []json.RawMessage{changeCreateJSON(t, addr, `{"value":"one"}`)})
		two := acceptChange(t, l, "payments", []json.RawMessage{changeCreateJSON(t, addr, `{"value":"two"}`)})
		ships, refused := one, two
		if !firstShips {
			ships, refused = two, one
		}
		pool := SingleApplierPool(fake, nil)
		if rec, err := Ship(context.Background(), l, pool, "", ships); err != nil || rec.Summary.Outcome != "applied" {
			t.Fatalf("fixture: %v, %+v", err, rec)
		}
		created := fake.createCounter
		_, err := Ship(context.Background(), l, pool, "", refused)
		if !errors.Is(err, core.ErrDisagreesWithLedger) || !strings.Contains(err.Error(), ships.ID) || !strings.Contains(err.Error(), addr.String()) {
			t.Errorf("got %v, want a refusal naming %s", err, ships.ID)
		}
		if fake.createCounter != created {
			t.Errorf("the provider created %d more", fake.createCounter-created)
		}
		if attempts, err := l.ApplyAttempts(refused.ID); err != nil || len(attempts) != 0 {
			t.Errorf("a refused ship left %d apply record(s), %v", len(attempts), err)
		}
	}
}
