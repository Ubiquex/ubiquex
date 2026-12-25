package cli

import (
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-32: `ubx revert-plan` now reads `.ubx/config`'s own
// `[ledger]` table exactly like `ubx why`/`ubx ship` already did -- both
// take a bare proposal ID, which carries no stack of its own, so both
// gained the identical `--stack` flag those commands already have.

func TestRevertPlan_RemoteStore_RequiresStack(t *testing.T) {
	storeName, _ := remoteStoreFixture(t)
	remoteConfigDir(t, storeName)

	out, err := runUbx(t, nil, "revert-plan", "3ff1769e2c4d2cadc8e492cce9ae5b465b9263b3f39a5aae946617ae8fc028c0", "--ledger-dir", ".")
	if err == nil {
		t.Fatalf("expected an error -- a bare proposal-id argument against a remote store needs --stack, got: %s", out)
	}
	if !strings.Contains(err.Error(), "--stack") {
		t.Fatalf("expected the error to name --stack, got: %v", err)
	}
}

func TestRevertPlan_RemoteStore_WithStack_ReadsFromStore(t *testing.T) {
	storeName, bucket := remoteStoreFixture(t)
	remoteConfigDir(t, storeName)

	id := acceptRevertPlanProposalIn(t, core.OpenStoreForStack(ledgerstore.New(bucket), storeName, nil), ".")

	out, err := runUbx(t, nil, "revert-plan", id, "--stack", "s", "--ledger-dir", ".")
	if err != nil {
		t.Fatalf("ubx revert-plan: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "--- plan ---") {
		t.Fatalf("expected a plan section read back from the remote store, got: %s", out)
	}
}
