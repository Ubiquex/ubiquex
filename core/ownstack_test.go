package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCheckOwnStack(t *testing.T) {
	own, other := Address{Stack: "payments", Type: "t", Name: "own"}, Address{Stack: "billing", Type: "t", Name: "x"}
	create := func(node string) []json.RawMessage {
		return []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"t","name":"own","config":{}}`), json.RawMessage(node)}
	}
	for name, c := range map[string]struct {
		delta Delta
		says  string
	}{
		"nothing": {Delta{}, ""},
		"its own": {Delta{Creates: create(`{"stack":"payments","type":"t","name":"b"}`),
			Modifies: []Modification{{Target: own}}, Destroys: []DestroyEntry{{Address: own}}}, ""},
		"a create": {Delta{Creates: create(`{"stack":"billing","type":"t","name":"x"}`)}, "creates billing.t.x"},
		// The executor reads the last of these, whatever its case.
		"a create that names two stacks": {Delta{Creates: create(`{"stack":"payments","type":"t","name":"x","Stack":"billing"}`)}, "creates billing.t.x"},
		"a create that names none":       {Delta{Creates: create(`{"type":"t","name":"x"}`)}, "creates .t.x"},
		"a modify":                       {Delta{Modifies: []Modification{{Target: own}, {Target: other}}}, "modifies billing.t.x"},
		"a destroy":                      {Delta{Destroys: []DestroyEntry{{Address: own}, {Address: other}}}, "destroys billing.t.x"},
	} {
		err := (&Proposal{Stack: "payments", Delta: c.delta}).CheckOwnStack()
		if c.says == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		} else if !errors.Is(err, ErrOutsideStack) || !strings.Contains(err.Error(), c.says+`, which is not in stack "payments"`) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (&Proposal{Stack: "payments", Delta: Delta{Creates: []json.RawMessage{json.RawMessage(`[]`)}}}).CheckOwnStack(); err == nil {
		t.Error("a create that does not decode is let through")
	}
}
