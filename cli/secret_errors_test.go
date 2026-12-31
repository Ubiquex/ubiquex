package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/provider"
)

// UBI-349: a provider's error can quote what it was sent, and errors are
// recorded and shown. A sensitive attribute's value is not in them.

// quotingProvider fails the named call with an error that quotes everything
// the call was given. diagnostic makes it a structured one.
type quotingProvider struct {
	provider.Provider
	fails      string
	diagnostic bool
}

func (p quotingProvider) quote(call string, given ...json.RawMessage) error {
	if p.fails != call {
		return nil
	}
	msg := call + " refused:"
	for _, g := range given {
		msg += " " + string(g)
	}
	if p.diagnostic {
		return &provider.DiagnosticError{Messages: []string{msg}}
	}
	return errors.New(msg)
}

func (p quotingProvider) Schema(context.Context) (*provider.Schemas, error) {
	str := []byte(`"string"`)
	return &provider.Schemas{Provider: &provider.Schema{Block: provider.Block{Attributes: []provider.Attribute{{Name: "region", Type: str, Optional: true}, {Name: "token", Type: str, Optional: true, Sensitive: true}}}},
		Resources: map[string]*provider.Schema{"fake_widget": {Block: provider.Block{Attributes: []provider.Attribute{
			{Name: "id", Type: str, Computed: true}, {Name: "name", Type: str, Required: true}, {Name: "secret", Type: str, Optional: true, Sensitive: true}}}}}}, nil
}

func (p quotingProvider) Configure(_ context.Context, _ *provider.Schema, config json.RawMessage) error {
	return p.quote("configure", config)
}

func (p quotingProvider) ReadResource(_ context.Context, _ *provider.Schema, _ string, state json.RawMessage) (json.RawMessage, error) {
	return state, p.quote("read", state)
}

func (p quotingProvider) ValidateResource(context.Context, string) error { return nil }

func (p quotingProvider) PlanResourceChange(_ context.Context, _ *provider.Schema, _ string, prior, proposed json.RawMessage) (*provider.Plan, error) {
	return &provider.Plan{}, p.quote("plan", prior, proposed)
}

func (p quotingProvider) ApplyResourceChange(_ context.Context, _ *provider.Schema, _ string, prior, planned, _ json.RawMessage, _ []byte) (json.RawMessage, error) {
	return planned, p.quote("apply", prior, planned)
}

func TestProviderErrors_HoldNoSensitiveValue(t *testing.T) {
	t.Setenv("UBX_SECRET_TOKEN", "hunter2-token")
	schemas, _ := quotingProvider{}.Schema(context.Background())
	res := schemas.Resources["fake_widget"]
	before, after := json.RawMessage(`{"id":"i","name":"orders","secret":"old-hunter2"}`), json.RawMessage(`{"id":"i","name":"orders","secret":"new-hunter2"}`)
	for _, diagnostic := range []bool{false, true} {
		calls := map[string]func(app executor.Applier) error{
			"configure": func(app executor.Applier) error {
				return app.Configure(context.Background(), schemas.Provider, json.RawMessage(`{"region":"orders","token":{"$secret":{"name":"token"}}}`))
			},
			"read": func(app executor.Applier) error {
				_, err := app.ReadResource(context.Background(), res, "fake_widget", before)
				return err
			},
			"plan": func(app executor.Applier) error {
				_, _, err := app.PlanResourceChange(context.Background(), res, "fake_widget", before, after)
				return err
			},
			"apply": func(app executor.Applier) error {
				_, _, err := app.ApplyResourceChange(context.Background(), res, "fake_widget", before, after, nil)
				return err
			},
		}
		for call, do := range calls {
			err := do(newApplier(quotingProvider{fails: call, diagnostic: diagnostic}, []byte("salt"), "", newStackSecrets(&Config{Secrets: []string{"token"}}, envSecrets{})))
			if err == nil {
				t.Fatalf("%s did not fail", call)
			}
			if msg := err.Error(); strings.Contains(msg, "hunter2") || !strings.Contains(msg, provider.SecretMark) || !strings.Contains(msg, "orders") {
				t.Errorf("%s: %s", call, msg)
			}
			var diag *provider.DiagnosticError
			var terminal *executor.TerminalError
			if errors.As(err, &diag) != diagnostic || errors.As(err, &terminal) != (diagnostic && (call == "plan" || call == "apply")) {
				t.Errorf("%s, diagnostic %v: the error is no longer what it was: %#v", call, diagnostic, err)
			}
		}
	}
	// What the provider gave back is known for the next call as well.
	app := newApplier(readsSecret{quotingProvider{fails: "apply"}}, []byte("salt"), "", noSecrets())
	if _, err := app.ReadResource(context.Background(), res, "fake_widget", json.RawMessage(`{"id":"i"}`)); err != nil {
		t.Fatal(err)
	}
	_, _, err := app.ApplyResourceChange(context.Background(), res, "fake_widget", json.RawMessage(`{"id":"i","name":"was read-hunter2"}`), json.RawMessage(`null`), nil)
	if err == nil || strings.Contains(err.Error(), "read-hunter2") {
		t.Errorf("a value it read: %v", err)
	}
}

type readsSecret struct{ quotingProvider }

func (readsSecret) ReadResource(context.Context, *provider.Schema, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"id":"i","name":"n","secret":"read-hunter2"}`), nil
}

// TestMCP_AFailedApplysErrorsHoldNoSensitiveValue: from the plan to the
// apply record, history and why.
func TestMCP_AFailedApplysErrorsHoldNoSensitiveValue(t *testing.T) {
	orig := newDynamicLaunch
	t.Cleanup(func() { newDynamicLaunch = orig })
	newDynamicLaunch = func(salt []byte, secrets *stackSecrets, _ map[string]map[string]any, _ *schemaCache) launchFunc {
		return func(_ context.Context, key, _ string) (executor.Applier, io.Closer, error) {
			return newApplier(quotingProvider{fails: "apply", diagnostic: true}, salt, key, secrets), io.NopCloser(nil), nil
		}
	}
	origFetch := fetchDynamicSchema
	t.Cleanup(func() { fetchDynamicSchema = origFetch })
	fetchDynamicSchema = func(ctx context.Context, _ string, _ map[string]any, _ *stackSecrets, _ *schemaCache, _ *startedProviders) (*provider.Schemas, error) {
		return quotingProvider{}.Schema(ctx)
	}
	root := t.TempDir()
	withSettings(t, root, "payments", with(own("one")), secrets("pw"))
	t.Setenv("UBX_SECRET_PW", "hunter2")
	h := newChangeHarnessForRoots(t, root)
	id := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "add b"}, "resources": []any{
		map[string]any{"type": "fake_widget", "name": "b", "op": "create", "config": map[string]any{"name": "orders", "secret": ref("pw")}}}})
	h.apply(t, id)

	attempts, err := core.Open(root).ApplyAttempts(id)
	if err != nil {
		t.Fatal(err)
	}
	recorded, _ := json.Marshal(attempts)
	entry := h.history(t, map[string]any{"stack": "payments"}).Entries[0]
	rec := h.why(t, map[string]any{"subject": id}).Records[0]
	for what, text := range map[string]string{
		"the apply record": string(recorded), "history": fmt.Sprintf("%+v", entry), "why's error": rec.Changes[0].Error, "why's steps": fmt.Sprintf("%+v", rec.Applied.Steps),
	} {
		if strings.Contains(text, "hunter2") || !strings.Contains(text, provider.SecretMark) || !strings.Contains(text, "orders") {
			t.Errorf("%s: %s", what, text)
		}
	}
}
