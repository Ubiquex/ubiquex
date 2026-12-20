package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// blueprintSourceIntent is what an SDK program that still calls
// push_blueprint_source produces, saved as a hand-written intent file: a
// resource carrying a "blueprint" source ubx can no longer complete.
const blueprintSourceIntent = `{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": {"summary": "a resource that claims a blueprint"},
  "resources": [
    {"type": "fake_widget", "name": "a", "op": "create", "config": {"name": "widget-a"},
     "sources": [{"kind": "blueprint", "declared_source": "./blueprints/ci-platform"}]}
  ]
}`

// blueprintCallIntent is the other pre-ADR 0008 shape: a call for ubx to
// expand. IntentFile no longer has the field, so a lenient decode would
// drop the call and every resource it stood for.
const blueprintCallIntent = `{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": {"summary": "a blueprint call"},
  "resources": [],
  "blueprint_calls": [{"name": "ci", "source": "./blueprints/ci-platform", "args": {}}]
}`

// TestResolveAndPlan_RefuseBlueprintContent: both commands that read a
// hand-written intent file refuse blueprint content by name, with exit 2,
// before anything is hashed or written. Neither writes an --out file or a
// ledger entry.
func TestResolveAndPlan_RefuseBlueprintContent(t *testing.T) {
	for _, tc := range []struct {
		name, intent string
		want         []string
	}{
		{"source", blueprintSourceIntent, []string{"push_blueprint_source", "Remove the push_blueprint_source call"}},
		{"call", blueprintCallIntent, []string{"blueprint_calls", "no longer expands a blueprint call"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ledgerDir := t.TempDir()
			intentPath := filepath.Join(dir, "intent.json")
			if err := os.WriteFile(intentPath, []byte(tc.intent), 0o644); err != nil {
				t.Fatal(err)
			}
			outPath := filepath.Join(dir, "resolved.json")

			for _, args := range [][]string{
				{"resolve", intentPath, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir, "--out", outPath},
				{"plan", intentPath, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir},
			} {
				out, err := runUbx(t, nil, args...)
				if code := exitCode(err); code != 2 {
					t.Fatalf("ubx %s: exit %d, want 2\n%s", args[0], code, out)
				}
				msg := err.Error()
				for _, w := range append([]string{"blueprints were removed in ADR 0008"}, tc.want...) {
					if !strings.Contains(msg, w) {
						t.Errorf("ubx %s: the error is missing %q: %s", args[0], w, msg)
					}
				}
			}
			if _, err := os.Stat(outPath); !os.IsNotExist(err) {
				t.Errorf("ubx resolve wrote %s for a refused document (stat: %v)", outPath, err)
			}
			entries, _ := os.ReadDir(ledgerDir)
			for _, e := range entries {
				t.Errorf("a refused document left %s in the ledger directory", e.Name())
			}
		})
	}
}
