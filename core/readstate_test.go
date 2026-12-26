package core

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func fp(s string) string { return `{"$redacted":{"sha256":"` + strings.Repeat(s, 32) + `"}}` }

func equalJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("%v: %s", err, a)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return reflect.DeepEqual(x, y)
}

// TestKeepFingerprints: a fingerprint stays where the read has nothing, and
// only there. The elements of a list are paired by what else is in them.
func TestKeepFingerprints(t *testing.T) {
	a, b := fp("aa"), fp("bb")
	for name, c := range map[string]struct {
		recorded, observed, want string
		paths                    []string
	}{
		"null":               {`{"p":` + a + `}`, `{"p":null}`, `{"p":` + a + `}`, []string{"p"}},
		"missing":            {`{"p":` + a + `}`, `{"q":1}`, `{"p":` + a + `,"q":1}`, []string{"p"}},
		"another value":      {`{"p":` + a + `}`, `{"p":` + b + `}`, `{"p":` + b + `}`, nil},
		"an ordinary value":  {`{"n":"x","p":` + a + `}`, `{"n":null,"p":` + a + `}`, `{"n":null,"p":` + a + `}`, nil},
		"nothing recorded":   {`{"p":null}`, `{"p":null}`, `{"p":null}`, nil},
		"the object is gone": {`{"o":{"l":"x","p":` + a + `}}`, `{"o":null}`, `{"o":null}`, nil},
		"a list in another order": {`{"s":[{"l":"x","p":` + a + `},{"l":"y","p":` + b + `}]}`, `{"s":[{"l":"y","p":null},{"l":"x","p":null}]}`,
			`{"s":[{"l":"y","p":` + b + `},{"l":"x","p":` + a + `}]}`, []string{"s.0.p", "s.1.p"}},
		"an element more": {`{"s":[{"l":"x","p":` + a + `}]}`, `{"s":[{"l":"new","p":null},{"l":"x","p":null}]}`,
			`{"s":[{"l":"new","p":null},{"l":"x","p":` + a + `}]}`, []string{"s.1.p"}},
		"an element changed": {`{"s":[{"l":"x","p":` + a + `}]}`, `{"s":[{"l":"z","p":null}]}`, `{"s":[{"l":"z","p":` + a + `}]}`, []string{"s.0.p"}},
	} {
		got, paths, err := keepFingerprints(json.RawMessage(c.recorded), json.RawMessage(c.observed))
		if err != nil || !equalJSON(t, string(got), c.want) || !slices.Equal(slices.Sorted(maps.Keys(paths)), c.paths) {
			t.Errorf("%s: %s at %q, %v; want %s at %q", name, got, paths, err, c.want, c.paths)
		}
		if name == "a list in another order" && !reflect.DeepEqual(paths, map[string]string{"s.0.p": "s.1.p", "s.1.p": "s.0.p"}) {
			t.Errorf("%s: recorded at %q", name, paths)
		}
	}
}

// TestSendable: a read is sent the recorded state with no fingerprint and no
// marker in it, and the lookup's values where both have one.
func TestSendable(t *testing.T) {
	recorded := `{"id":"old","note":"x","p":` + fp("aa") + `,"o":{"l":"x","p":` + fp("aa") + `},"list":["x",` + fp("aa") + `],"big":9007199254740993,` +
		`"peer":{"$computed":{"from":"a.b.c.id"}},"s":[{"l":"x","p":` + fp("bb") + `}]}`
	got, err := sendable(nil, nil, json.RawMessage(recorded), json.RawMessage(`{"id":"new","region":"r"}`))
	if want := `{"id":"new","region":"r","note":"x","o":{"l":"x"},"big":9007199254740993,"s":[{"l":"x"}]}`; err != nil || !equalJSON(t, string(got), want) || !strings.Contains(string(got), "9007199254740993") {
		t.Errorf("%s, %v; want %s", got, err, want)
	}
}

// TestObservation_Sendable: what is sent as a prior state has nothing where it
// is not known.
func TestObservation_Sendable(t *testing.T) {
	o := &Observation{State: json.RawMessage(`{"note":"x","p":` + fp("aa") + `}`), NotKnown: []string{"p"}}
	if s, err := o.Sendable(); err != nil || !equalJSON(t, string(s), `{"note":"x","p":null}`) {
		t.Errorf("sent %s, %v", s, err)
	}
}
