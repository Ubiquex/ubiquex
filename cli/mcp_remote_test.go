package cli

import (
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// servedRemote is a client connected to a server that serves the ledger at
// address, with settings that have the fake provider.
func servedRemote(t *testing.T, address string) *mcp.ClientSession {
	t.Helper()
	mirrorFakeProvider(t)
	recordSettings(t, openAt(t, address), "payments")
	return connectMCPTestClientServing(t, address)
}

func TestMCPWhy_RemoteStore_ReadsFromStore(t *testing.T) {
	address, _ := remoteStoreFixture(t)

	// Accept a real proposal directly against the shared bucket first --
	// why's own job is reading it back, not creating it. A local
	// accept: this used to seed through `accept --from-merge`, removed in
	// UBI-300, and the proposal's ID does not depend on how it was
	// accepted.
	proposalPath := filepath.Join(t.TempDir(), "proposal.json")
	writeFile(t, proposalPath, draftProposalJSON)
	if _, err := runUbx(t, nil, "accept", proposalPath, "--ledger", address); err != nil {
		t.Fatalf("seed accept: %v", err)
	}
	session := servedRemote(t, address)

	const id = "3ac4ad60be63780420495d6f6dc16e06c206ad5960fa0a664facce27e73ec6ae"
	var w whyServedJSON
	callToolJSON(t, session, "why", map[string]any{"stack": "payments", "subject": id}, &w)
	if len(w.Records) != 1 || w.Records[0].Proposal != id || w.Verdict != verdictNotReverifiable {
		t.Fatalf("expected the proposal read back from the remote store, got: %+v", w)
	}
}

// scan never adds to the ledger, but it does read the salt, and creates it
// if there is none: that the shared bucket now holds it shows which store
// scan used.
func TestMCPScan_RemoteStore_UsesTheConfiguredStore(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	address, bucket := remoteStoreFixture(t)
	session := servedRemote(t, address)

	out, text := scanCall(t, session, map[string]any{
		"type": "fake_widget", "name": "mcp-remote-fixture", "lookup": `{"name":"mcp-remote-fixture","tags":{"env":"prod"}}`,
	})
	if out.Summary.Unmanaged != 1 {
		t.Fatalf("expected the resource read live and unmanaged, got: %s", text)
	}
	if bucketIsEmpty(t, bucket) {
		t.Fatal("expected scan to have touched the configured remote store (its own salt object), not git-local")
	}
}
