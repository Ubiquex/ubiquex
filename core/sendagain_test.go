package core

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestUnchangedNotKnown: a read that has a list in another order gives each
// element its own secret, and what the change touches is left to the change.
func TestUnchangedNotKnown(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "db", Name: "a"}
	recorded := foldResult{Found: true, State: json.RawMessage(`{"users":[{"n":"x","p":` + fp("aa") + `},{"n":"y","p":` + fp("bb") + `}],"root":` + fp("cc") + `}`)}
	read := &Observation{State: json.RawMessage(`{"users":[{"n":"y","p":null},{"n":"x","p":null}],"root":null}`)}
	if err := read.compareWith(recorded); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"root": "root", "users.0.p": "users.1.p", "users.1.p": "users.0.p"}; !reflect.DeepEqual(read.recordedAt, want) {
		t.Errorf("%v, want %v", read.recordedAt, want)
	}
	adoptForTest(t, l, addr, recorded.State)
	got, err := l.UnchangedNotKnown(read, Modification{Target: addr, Before: jsonMap("users.1.p", fp("bb")), After: jsonMap("root", `null`)})
	if want := []Unchanged{{Path: "users.1.p"}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
}

// TestObservation_NeverReturned: a provider that leaves a password out of its
// answer to the apply too has null in the state, and only what was sent says
// that there is one.
func TestObservation_NeverReturned(t *testing.T) {
	use := map[string]SecretUse{"p": {Reference: json.RawMessage(`{"$secret":{"name":"pw"}}`), SHA256: "aa"}}
	for name, c := range map[string]struct {
		observed string
		want     []string
	}{
		"not returned":        {`{"note":"x","p":null}`, []string{"p"}},
		"returned after all":  {`{"note":"x","p":` + fp("aa") + `}`, nil},
		"it has no such part": {`{"note":"x"}`, nil},
	} {
		o := &Observation{State: json.RawMessage(c.observed)}
		if err := o.compareWith(foldResult{Found: true, State: json.RawMessage(`{"note":"x","p":null}`), Secrets: use}); err != nil || !reflect.DeepEqual(o.NotKnown, c.want) {
			t.Errorf("%s: %q, %v", name, o.NotKnown, err)
		}
		if !equalJSON(t, string(o.State), c.observed) {
			t.Errorf("%s: the state is %s", name, o.State)
		}
	}
}

func TestUnchangedSecrets(t *testing.T) {
	refs := jsonMap("p", `{"$secret":{"name":"a"}}`, "users.0.p", `{"$secret":{"name":"b"}}`,
		"settings", `{"A":{"$secret":{"name":"c"}},"B":`+fp("aa")+`}`)
	if got := UnchangedSecrets(refs, jsonMap("note", `1`), jsonMap("users", `[]`)); !reflect.DeepEqual(got, jsonMap("p", `{"$secret":{"name":"a"}}`)) {
		t.Errorf("%s", got)
	}
}

// TestSetByChange: only an applied change sets an attribute. Taking it out
// ends that, and what somebody did at the provider changes nothing about it.
func TestSetByChange(t *testing.T) {
	l := Open(t.TempDir())
	addr := Address{Stack: "payments", Type: "db", Name: "a"}
	is := func(when, path string, want bool) {
		t.Helper()
		chain, err := l.Chain()
		if err != nil {
			t.Fatal(err)
		}
		fold, err := l.foldStateOverChain(chain, addr)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := l.setByChange(chain, fold.Modifies, addr, path); err != nil || got != want {
			t.Errorf("%s: %s is set by a change: %v, %v", when, path, got, err)
		}
	}
	adoptForTest(t, l, addr, json.RawMessage(`{"p":`+fp("aa")+`,"users":[{"p":`+fp("aa")+`}]}`))
	is("adopted", "p", false)
	shipChangeModifyForTest(t, l, addr, jsonMap("p", fp("aa")), jsonMap("p", fp("bb")), true, false)
	is("a failed change", "p", false)
	acceptDriftAdoptForTest(t, l, addr, jsonMap("p", fp("aa")), jsonMap("p", fp("cc")))
	is("somebody's change", "p", false)
	shipChangeModifyForTest(t, l, addr, jsonMap("p", fp("cc")), jsonMap("p", `{"$secret":{"name":"pw"}}`), true, true)
	is("a change", "p", true)
	is("a change to something else", "users.0.p", false)
	shipChangeModifyForTest(t, l, addr, jsonMap("users", `[]`), jsonMap("users", `[{"p":"typed"}]`), true, true)
	is("a change to a list", "users.3.p", true)
	shipChangeModifyForTest(t, l, addr, jsonMap("p", fp("bb")), jsonMap(), true, true)
	is("taken out", "p", false)
	shipChangeModifyForTest(t, l, addr, jsonMap(), jsonMap("p", `null`), true, true)
	is("set to null", "p", false)
}
