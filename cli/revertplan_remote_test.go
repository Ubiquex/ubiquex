package cli

import (
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

func TestRevertPlan_RemoteStore(t *testing.T) {
	address, bucket := remoteStoreFixture(t)
	id := acceptRevertPlanProposalIn(t, core.OpenStoreAt(ledgerstore.New(bucket), address), address)

	out, err := runUbx(t, nil, "revert-plan", id, "--ledger", address)
	if err != nil {
		t.Fatalf("ubx revert-plan: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "--- plan ---") {
		t.Fatalf("expected a plan section read back from the remote store, got: %s", out)
	}
}
