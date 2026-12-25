package cli

import (
	"strings"
	"testing"
)

// The scenario that produced the history tool, reproduced end to end.
//
// An MCP session concluded a ledger was empty when it held two
// proposals. It was not wrong about what it was told: it had asked for
// the current fold, a created-then-destroyed resource is tombstoned and
// skipped (core/fleet.go), and the fold is genuinely empty. There was no
// tool that could answer what had happened, since explaining a resource
// or a proposal needs an address or an ID the caller does not have yet.
//
// createThenDestroy builds exactly that ledger: real proposals, empty
// fold. It seeds through seedShippedWidget (cli/knowndependents_test.go)
// because a real shipped create is required, not an adoption:
// fakeprovider only destroys what it created, so an adopted resource's
// destroy fails its own post-destroy read-back and never tombstones,
// and the empty fold this file is about only exists on the
// create-then-destroy path.
func createThenDestroy(t *testing.T) (ledgerDir, addr string) {
	t.Helper()
	ledgerDir = t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	addr = seedShippedWidget(t, ledgerDir, "payments", "ephemeral")

	termOut, err := runUbx(t, env, "terminate", addr, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("terminate: %v\n%s", err, termOut)
	}
	hash := mustExtractPlanHash(t, ledgerDir, termOut)
	if _, err := runUbx(t, env, "ship", hash, "--provider", fakeProviderBinary,
		"--ledger-dir", ledgerDir, "--confirm-destroys", "--yes"); err != nil {
		t.Fatalf("ship destroy: %v", err)
	}
	return ledgerDir, addr
}

func TestMCPHistory_AnswersWhatStateCannot(t *testing.T) {
	ledgerDir, addr := createThenDestroy(t)
	h := serveLedger(t, ledgerDir, "payments")

	// The premise: state is genuinely empty here, and correct to be. It
	// says how much history exists, so the wrong conclusion is not
	// reachable from one call.
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &st)
	if len(st.Resources) != 0 {
		t.Fatalf("precondition failed: the fold should be empty after a shipped destroy, got %v", st.Resources)
	}
	if st.Summary.ProposalsTotal < 2 {
		t.Fatalf("an empty fold must report how many proposals the ledger holds, got summary %+v", st.Summary)
	}

	// The answer itself: the create and the destroy, newest first, naming
	// the resource that no longer exists.
	out := h.history(t, map[string]any{})
	if len(out.Entries) != st.Summary.ProposalsTotal || out.Entries[0].Terminates != 1 {
		t.Fatalf("expected the create and the destroy in history, got %+v", out)
	}
	if !strings.Contains(out.Entries[0].Summary, addr) {
		t.Fatalf("history did not name the resource that no longer exists: %+v", out.Entries[0])
	}

	// Every entry carries an ID why takes directly.
	w := h.why(t, map[string]any{"subject": out.Entries[0].ID})
	if len(w.Records) != 1 || w.Records[0].Proposal != out.Entries[0].ID {
		t.Fatalf("why on history's newest id (%s): %+v", addr, w)
	}
}

// The description is the model's UX for this surface
// (ubiquex-knowledge/records/retired/architecture.md), and the failure
// above was tool selection. state's description has to say that no live
// resources is not an empty ledger, and history's that this is what it is
// for and that why explains one entry.
func TestMCP_StateAndHistoryDescriptions_CoverAnEmptyFold(t *testing.T) {
	session := connectMCPTestClient(t)
	for tool, phrases := range map[string][]string{
		"state":   {"summary.proposals_total counts every proposal", "a stack with no live resources can still have a history", "if it has proposals and no resources, call history"},
		"history": {"a stack with no resources can still have a history", "pass an id to why", "what the proposal changed"},
	} {
		d := toolDescription(t, session, tool)
		for _, want := range phrases {
			if !strings.Contains(d, want) {
				t.Errorf("%s's description must say %q: %s", tool, want, d)
			}
		}
	}
}

func TestHistoryToolLimit(t *testing.T) {
	for _, tc := range []struct {
		requested, want int
	}{
		{0, 50},       // unset means the default, never unlimited
		{-1, 50},      // as does nonsense
		{10, 10},      // a real request is honoured
		{500, 500},    // exactly the ceiling
		{100000, 500}, // above it is capped rather than obeyed
	} {
		if got := historyToolLimit(tc.requested); got != tc.want {
			t.Errorf("historyToolLimit(%d) = %d, want %d", tc.requested, got, tc.want)
		}
	}
}
