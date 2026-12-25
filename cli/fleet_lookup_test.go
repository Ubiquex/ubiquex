package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestFleetWalks_AfterARenameThereIsNoDrift: a modify changed the attribute
// that identifies the resource, and nothing has changed since. Every walk
// that reads live state by the fleet's lookup used to read it by the old
// key and report the rename back as drift (UBI-335): `ubx status --drift`,
// the fleet scan, which also saved a proposal to record it, the walk
// `ubx render --from-drift` uses, and ubx_status.
func TestFleetWalks_AfterARenameThereIsNoDrift(t *testing.T) {
	noCloudCredentials(t)
	root, _ := servedFixtureStack(t)
	seedShippedWidget(t, root, "payments", "renamed")
	resolveAcceptShip(t, t.TempDir(), root, nil, `{
  "schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
  "intent": {"summary": "rename it"},
  "resources": [{"type": "fake_widget", "name": "renamed", "op": "modify", "config": {"name": "new-name"}}],
  "destroys": []
}`, "rename")
	provider := []string{"--stack", "payments", "--ledger-dir", root, "--provider", fakeProviderBinary}

	out, err := runUbx(t, nil, append([]string{"status", "--drift"}, provider...)...)
	if err != nil || !strings.Contains(out, "2 resource(s), 0 drifted, 0 unreadable") {
		t.Errorf("ubx status --drift: %v\n%s", err, out)
	}
	out, err = runUbx(t, nil, append([]string{"scan", "--propose", "adopt"}, provider...)...)
	if err != nil || !strings.Contains(out, "no drift: all 2 resource(s)") {
		t.Errorf("ubx scan: %v\n%s", err, out)
	}

	ledger := core.Open(root)
	fleet, err := ledger.Fleet("payments")
	if err != nil {
		t.Fatal(err)
	}
	drifted, err := scanDrift(context.Background(), ledger, &Config{}, fakeProviderBinary, "", "", "{}", fleet)
	if err != nil || len(fleet) != 2 || len(drifted) != 0 {
		t.Errorf("render's drift walk over %d: %v, %+v", len(fleet), err, drifted)
	}

	var status statusJSON
	callToolJSON(t, connectMCPTestClientServing(t, root), "ubx_status", map[string]any{"stack": "payments", "drift": true}, &status)
	if status.Summary.Total != 2 || status.Summary.Drifted != 0 || status.Summary.Unreadable != 0 {
		t.Errorf("ubx_status: %+v", status)
	}
}
