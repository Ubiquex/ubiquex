package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const madeUp = "Made-up-7"

// oneSecret takes madeUp out, or with err nothing can be said at all.
type oneSecret struct{ err error }

func (o oneSecret) Clean(_ context.Context, err error) error {
	if o.err != nil {
		return o.err
	}
	var s Secrets
	s.Declare("db_password", madeUp)
	return s.Clean(err)
}

func launchSaying(t *testing.T, mode, says string, secrets Cleaner) (*Client, error) {
	t.Helper()
	t.Setenv("PW", madeUp)
	c, err := Launch(t.Context(), fakeProviderBinary, secrets, WithEnv("FAKEPROVIDER_MODE="+mode, "FAKEPROVIDER_SAYS="+says, "FAKEPROVIDER_SAYS_VAR=PW"))
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return c, err
}

// everyWayToRead is err's text, that of each error it wraps, and what the
// formats that go into a value print.
func everyWayToRead(err error) string {
	text := fmt.Sprintf("%v %+v %q ", err, err, err)
	var diag *DiagnosticError
	if errors.As(err, &diag) {
		text += fmt.Sprintf("%+v ", *diag)
	}
	var notSent *NotSentError
	if errors.As(err, &notSent) {
		text += fmt.Sprintf("%v %v ", notSent, notSent.Err)
	}
	for u := errors.Unwrap(err); u != nil; u = errors.Unwrap(u) {
		text += u.Error() + " "
	}
	return text
}

// TestClean_WhatAProviderSays: whoever has a Client has no error and no log of
// its process with a secret in it, in either protocol, and still has the rest.
func TestClean_WhatAProviderSays(t *testing.T) {
	const want = "login failed for user app with password " + SecretMark + " at db.internal"
	calls := map[string]func(Provider, *Schema) error{
		"schema":    func(p Provider, _ *Schema) error { _, err := p.Schema(t.Context()); return err },
		"configure": func(p Provider, s *Schema) error { return p.Configure(t.Context(), s, json.RawMessage(`{}`)) },
		"read": func(p Provider, s *Schema) error {
			_, err := p.ReadResource(t.Context(), s, "fake_widget", json.RawMessage(`{"name":"a"}`))
			return err
		},
		"plan": func(p Provider, s *Schema) error {
			_, err := p.PlanResourceChange(t.Context(), s, "fake_widget", nil, json.RawMessage(`{"name":"a"}`))
			return err
		},
		"apply": func(p Provider, s *Schema) error {
			state := json.RawMessage(`{"name":"a"}`)
			_, err := p.ApplyResourceChange(t.Context(), s, "fake_widget", nil, state, state, nil)
			return err
		},
	}
	calls["read-diagnostic"] = calls["read"]
	for _, mode := range []string{"ok-v5", "ok-v6"} {
		for says, call := range calls {
			t.Run(mode+" "+says, func(t *testing.T) {
				var schema *Schema
				if says != "schema" {
					c, err := launchSaying(t, mode, "", oneSecret{})
					if err != nil {
						t.Fatal(err)
					}
					all, err := c.Provider.Schema(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if schema = all.Resources["fake_widget"]; says == "configure" {
						schema = all.Provider
					}
				}
				c, err := launchSaying(t, mode, says, oneSecret{})
				if err != nil {
					t.Fatal(err)
				}
				err = call(c.Provider, schema)
				if err == nil {
					t.Fatal("no error")
				}
				if text := everyWayToRead(err); strings.Contains(text, madeUp) || !strings.Contains(err.Error(), want) {
					t.Errorf("%s", text)
				}
				var diag *DiagnosticError
				if errors.As(err, &diag) != (says == "read-diagnostic") {
					t.Errorf("it is a diagnostic: %v", diag)
				}
				// What the process wrote can get here after its answer does.
				for until := time.Now().Add(10 * time.Second); says != "read-diagnostic"; time.Sleep(5 * time.Millisecond) {
					log := c.Stderr(t.Context())
					if strings.Contains(log, madeUp) || time.Now().After(until) {
						t.Errorf("Stderr: %s", log)
						break
					}
					if strings.Contains(log, want) {
						break
					}
				}

				if c, err = launchSaying(t, mode, says, oneSecret{errors.New("not known")}); err != nil {
					t.Fatal(err)
				}
				if err := call(c.Provider, schema); err == nil || strings.Contains(everyWayToRead(err), "login failed") || err.Error() != "not known" {
					t.Errorf("without the values: %v", err)
				}
			})
		}
	}

	_, err := launchSaying(t, "ok-v6", "start", oneSecret{})
	if err == nil || strings.Contains(everyWayToRead(err), madeUp) || !strings.Contains(err.Error(), want) || !errors.Is(err, ErrPluginExited) {
		t.Errorf("Launch: %v", err)
	}
	t.Setenv("FAKEPROVIDER_SAYS_VAR", "PW")
	t.Setenv("FAKEPROVIDER_SAYS", "dump")
	err = Dump(t.Context(), fakeProviderBinary, oneSecret{}, "--dump-signals", new(any))
	if err == nil || strings.Contains(everyWayToRead(err), madeUp) || !strings.Contains(err.Error(), want) {
		t.Errorf("Dump: %v", err)
	}
}

// TestClean_IsAskedFor: a caller that does not say which secrets to take out
// runs nothing.
func TestClean_IsAskedFor(t *testing.T) {
	if _, err := Launch(t.Context(), fakeProviderBinary, nil); !errors.Is(err, errNoCleaner) {
		t.Errorf("Launch: %v", err)
	}
	if err := Dump(t.Context(), fakeProviderBinary, nil, "--dump-signals", new(any)); !errors.Is(err, errNoCleaner) {
		t.Errorf("Dump: %v", err)
	}
}

// TestClean_KeepsWhatTheErrorIs: a caller can still ask if a call was
// cancelled, and if a request never left.
func TestClean_KeepsWhatTheErrorIs(t *testing.T) {
	err := cleaned(t.Context(), oneSecret{}, &NotSentError{Err: fmt.Errorf("%s: %w", madeUp, context.Canceled)})
	var notSent *NotSentError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &notSent) || strings.Contains(everyWayToRead(err), madeUp) {
		t.Errorf("%s", everyWayToRead(err))
	}
	if err := cleaned(t.Context(), oneSecret{}, nil); err != nil {
		t.Errorf("nil became %v", err)
	}
}

// TestWithMark: only the exact answer of UBI-406 says that nothing was sent, and
// cleaning the error keeps that.
func TestWithMark(t *testing.T) {
	for private, want := range map[string]bool{
		`{"ubx":{"sent":false}}`:               true,
		`{"ubx":{"sent":false},"x":1}`:         true,
		`{"ubx":{"sent":true}}`:                false,
		`{"ubx":{"sent":null}}`:                false,
		`{"ubx":{"sent":"false"}}`:             false,
		`{"ubx":{}}`:                           false,
		`{"sent":false}`:                       false,
		`{"ubx":{"sent":false}} and something`: false,
		"\x81\xa3ubx":                          false,
		"":                                     false,
	} {
		err := cleaned(t.Context(), oneSecret{}, withMark(&DiagnosticError{Messages: []string{madeUp}}, []byte(private)))
		var diag *DiagnosticError
		if !errors.As(err, &diag) || diag.NothingSent != want || strings.Contains(diag.Error(), madeUp) {
			t.Errorf("%q: %+v", private, diag)
		}
	}
	if err := withMark(nil, []byte(`{"ubx":{"sent":false}}`)); err != nil {
		t.Errorf("a change that was made: %v", err)
	}
}
