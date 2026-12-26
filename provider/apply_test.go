package provider

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// TestApplyResourceChange_HappyPath_V6V5 exercises a real cty-msgpack round
// trip through ApplyResourceChange over both wire protocols (UBI-26) --
// the fakeprovider fixture's own ApplyResourceChange handler echoes
// planned_state back exactly like ReadResource's echoWidgetState does,
// proving priorState/plannedState/config all encode without error and the
// response decodes back into the same shape.
func TestApplyResourceChange_HappyPath_V6V5(t *testing.T) {
	for _, mode := range []string{"ok-v6", "ok-v5"} {
		t.Run(mode, func(t *testing.T) {
			client, err := launchFake(t, mode)
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			schemas, err := client.Provider.Schema(ctx)
			if err != nil {
				t.Fatalf("Schema: %v", err)
			}
			widget := schemas.Resources["fake_widget"]

			prior := json.RawMessage(`{"id":"computed-id-a-widget","name":"a-widget","tags":{}}`)
			planned := json.RawMessage(`{"id":"computed-id-a-widget","name":"a-widget-renamed","tags":{}}`)

			result, err := client.Provider.ApplyResourceChange(ctx, widget, "fake_widget", prior, planned, planned, nil)
			if err != nil {
				t.Fatalf("ApplyResourceChange: %v", err)
			}
			assertWidgetState(t, result, "computed-id-a-widget", "a-widget-renamed")
		})
	}
}

// TestApplyResourceChange_DiagnosticError_V6V5 confirms a provider's
// ERROR-severity diagnostic surfaces as *DiagnosticError specifically --
// the signal core/executor's terminal classification depends on
// (ubiquex-knowledge/docs/engine/executor.md's error taxonomy) -- distinguishable from a bare
// transport failure.
func TestApplyResourceChange_DiagnosticError_V6V5(t *testing.T) {
	for _, mode := range []string{"ok-v6", "ok-v5"} {
		t.Run(mode, func(t *testing.T) {
			client, err := launchFake(t, mode, WithEnv("FAKEPROVIDER_APPLY_MODE=diagnostic-error"))
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			schemas, err := client.Provider.Schema(ctx)
			if err != nil {
				t.Fatalf("Schema: %v", err)
			}
			widget := schemas.Resources["fake_widget"]

			planned := json.RawMessage(`{"id":"computed-id","name":"a-widget","tags":{}}`)
			_, err = client.Provider.ApplyResourceChange(ctx, widget, "fake_widget", planned, planned, planned, nil)
			if err == nil {
				t.Fatal("expected an error")
			}
			var diag *DiagnosticError
			if !errors.As(err, &diag) {
				t.Fatalf("err = %v (%T), want *DiagnosticError", err, err)
			}
		})
	}
}

// TestApplyResourceChange_Timeout_V6V5 confirms a provider that never
// responds surfaces as an ordinary context-deadline error -- never a
// *DiagnosticError -- so core/executor's caller correctly classifies it
// "retryable" rather than "terminal" (ubiquex-knowledge/docs/engine/executor.md).
func TestApplyResourceChange_Timeout_V6V5(t *testing.T) {
	for _, mode := range []string{"ok-v6", "ok-v5"} {
		t.Run(mode, func(t *testing.T) {
			client, err := launchFake(t, mode, WithEnv("FAKEPROVIDER_APPLY_MODE=hang"))
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			defer client.Close()

			schemaCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			schemas, err := client.Provider.Schema(schemaCtx)
			if err != nil {
				t.Fatalf("Schema: %v", err)
			}
			widget := schemas.Resources["fake_widget"]

			applyCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			planned := json.RawMessage(`{"id":"computed-id","name":"a-widget","tags":{}}`)
			_, err = client.Provider.ApplyResourceChange(applyCtx, widget, "fake_widget", planned, planned, planned, nil)
			if err == nil {
				t.Fatal("expected a timeout error")
			}
			var diag *DiagnosticError
			if errors.As(err, &diag) {
				t.Fatalf("err = %v, want a plain timeout error (a gRPC DeadlineExceeded status), not *DiagnosticError", err)
			}
		})
	}
}

// TestApplyResourceChange_NotSentError_V6V5: an error is a NotSentError if
// it came before the request was sent, and never otherwise (UBI-350).
// CheckApply finds the same ones.
func TestApplyResourceChange_NotSentError_V6V5(t *testing.T) {
	good, bad := json.RawMessage(`{"id":"i","name":"a","tags":{}}`), json.RawMessage(`{"id":"i","name":{"first":"a"},"tags":{}}`)
	live := context.Background()
	stopped, stop := context.WithCancel(live)
	stop()
	for _, mode := range []string{"ok-v6", "ok-v5"} {
		for _, tt := range []struct {
			name           string
			ctx            context.Context
			prior, planned json.RawMessage
			apply          string
			notSent        bool
		}{
			{"a planned value of the wrong type", live, good, bad, "ok", true},
			{"a prior value of the wrong type", live, bad, good, "ok", true},
			{"stopped before the call", stopped, good, good, "ok", true},
			{"refused by the provider", live, good, good, "diagnostic-error", false},
			{"stopped during the call", live, good, good, "hang", false},
		} {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				client, err := launchFake(t, mode, WithEnv("FAKEPROVIDER_APPLY_MODE="+tt.apply))
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				schemas, err := client.Provider.Schema(live)
				if err != nil {
					t.Fatal(err)
				}
				widget := schemas.Resources["fake_widget"]
				checked := CheckApply(tt.ctx, widget, tt.prior, tt.planned, tt.planned)
				ctx, cancel := context.WithTimeout(tt.ctx, 500*time.Millisecond)
				defer cancel()
				_, err = client.Provider.ApplyResourceChange(ctx, widget, "fake_widget", tt.prior, tt.planned, tt.planned, nil)
				if err == nil {
					t.Fatal("no error")
				}
				var notSent *NotSentError
				if errors.As(err, &notSent) != tt.notSent {
					t.Errorf("a NotSentError: %v; %v", !tt.notSent, err)
				}
				if tt.notSent && (checked == nil || checked.Error() != err.Error()) || !tt.notSent && checked != nil {
					t.Errorf("CheckApply: %v; the call: %v", checked, err)
				}
			})
		}
	}
}
