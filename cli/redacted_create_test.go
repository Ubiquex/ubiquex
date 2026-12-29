package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// UBI-330, the case that reproduced: a create whose string attribute
// holds a JSON document with a $cross to another stack's sensitive
// attribute. The neighbour ledger holds only the salted fingerprint, so
// the resolved string carried {"$redacted": ...}, the plan was accepted,
// and ship had fakeprovider create a resource with the fingerprint where
// the secret should be. `ubx plan` now refuses it, naming the attribute,
// and no plan is written for anyone to ship.
func TestPlan_CreateWithCrossToARedactedAttribute_Refused(t *testing.T) {
	billing, done := t.TempDir(), named(t, "billing")
	adoptEnv := append(append([]string{}, sensitiveEnv...), "FAKEPROVIDER_MUTATE_ATTR=api_key", "FAKEPROVIDER_MUTATE_VALUE=the-real-secret")
	adopt := filepath.Join(billing, "adopt.json")
	out, err := runUbx(t, adoptEnv, "scan", "--provider", fakeProviderBinary,
		"--type", "fake_secret_resource", "--name", "key1", "--lookup", `{"id":"key1"}`,
		"--ledger", billing, "--out", adopt)
	requireExitCode(t, err, 1, out)
	if out, err := runUbx(t, adoptEnv, "accept", adopt, "--ledger", billing); err != nil {
		t.Fatalf("accept: %v\n%s", err, out)
	}
	done()

	payments := t.TempDir()
	name, _ := json.Marshal(map[string]interface{}{"password": map[string]interface{}{
		"$cross": map[string]interface{}{"ledger_dir": billing, "to": "billing.fake_secret_resource.key1.api_key"},
	}})
	intentPath := filepath.Join(payments, "intent.json")
	writeIntentFile(t, intentPath, map[string]interface{}{
		"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
		"intent":    map[string]interface{}{"summary": "a widget whose name embeds billing's key"},
		"resources": []map[string]interface{}{{"type": "fake_widget", "name": "w", "op": "create", "config": map[string]interface{}{"name": string(name)}}},
	})

	planOut, err := runUbx(t, []string{"FAKEPROVIDER_MODE=ok-v6"}, "plan", intentPath, "--provider", fakeProviderBinary, "--ledger", payments)
	all := planOut + errText(err)
	if err == nil {
		t.Fatalf("ubx plan accepted a create that would apply a redacted value:\n%s", planOut)
	}
	for _, want := range []string{"payments.fake_widget.w: name:", "a redacted value can't be applied"} {
		if !strings.Contains(all, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "the-real-secret") {
		t.Fatalf("the refusal carries the real secret:\n%s", all)
	}
	if plans, _ := os.ReadDir(filepath.Join(payments, ".ubx", "plans")); len(plans) != 0 {
		t.Fatalf("a refused plan wrote %d plan file(s)", len(plans))
	}
}
