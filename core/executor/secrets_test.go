package executor

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestShip_ReadsSecretsBeforeAnything: with every name the change needs, once,
// and if they can't be read nothing is applied and no attempt is recorded.
func TestShip_ReadsSecretsBeforeAnything(t *testing.T) {
	l := core.Open(t.TempDir())
	app := newFakeApplier()
	p := acceptChange(t, l, "payments", []json.RawMessage{
		json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"a","config":{"value":"a"}}`),
		json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"b","config":{"value":"b","pw":{"$secret":{"name":"two"}}}}`),
		json.RawMessage(`{"stack":"payments","type":"fake_widget","name":"c","config":{"value":"c","pw":{"$secret":{"name":"one"}},"q":{"$secret":{"name":"two"}}}}`),
	})
	var asked [][]string
	reads := func(err error) ShipOption {
		return ReadSecrets(func(names []string) error { asked = append(asked, names); return err })
	}
	for says, opts := range map[string][]ShipOption{"nothing here can read one": nil, "no such luck": {reads(errors.New("no such luck"))}} {
		if _, err := Ship(context.Background(), l, SingleApplierPool(app, nil), "", p, opts...); err == nil || !strings.Contains(err.Error(), "nothing was applied: ") || !strings.Contains(err.Error(), says) {
			t.Errorf("%v; want %q", err, says)
		}
	}
	if attempts, err := l.ApplyAttempts(p.ID); err != nil || len(attempts) != 0 || app.createCounter != 0 {
		t.Errorf("%d attempts, %d creates, %v", len(attempts), app.createCounter, err)
	}
	if _, err := Ship(context.Background(), l, SingleApplierPool(app, nil), "", p, reads(nil)); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || !slices.Equal(asked[1], []string{"one", "two"}) {
		t.Errorf("asked for %v", asked)
	}
}
