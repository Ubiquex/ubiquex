package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// oldEntry is the first settings of a stack as ubx wrote them before v0.1.0.
const oldEntry = `{
  "schema_version": 3,
  "id": "d3b07384d113edec49eaa6238ad5ff00d3b07384d113edec49eaa6238ad5ff00",
  "stack": "payments",
  "parent": "",
  "kind": "settings",
  "intent": {"summary": "The first settings of payments."},
  "delta": {},
  "settings": {"after": {"providers": [{"kind": "terraform", "source": "acme/fake", "version": "1.0.0"}]}},
  "resolution": {"resolved_at": "2026-12-01T10:00:00Z"},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 0, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-12-01T10:05:00Z"},
  "status": "accepted"
}`

const oldEntryID = "d3b07384d113edec49eaa6238ad5ff00d3b07384d113edec49eaa6238ad5ff00"

func ledgerFromBefore(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for file, content := range map[string]string{
		filepath.Join("ledger", "proposals", oldEntryID+".prop.json"): oldEntry,
		filepath.Join(".ubx", "ledger.lock"):                          oldEntryID + "\n",
	} {
		file = filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, content)
	}
	return root
}

// TestLedgerFromBefore_EveryCommand: each command that takes a ledger refuses one
// from before v0.1.0 with the same words, and leaves every file of it as it was.
// The commands are those of triedCommands, which has every one with --ledger.
func TestLedgerFromBefore_EveryCommand(t *testing.T) {
	proposal := filepath.Join(t.TempDir(), "change.json")
	writeFile(t, proposal, asJSON(t, stackChange("payments", oldEntryID, "a")))
	intent := intentOf(t, "payments", vaultAs("c", "create", obj{"note": "one"}))
	empty := t.TempDir()
	withSettings(t, empty, "payments")

	args := map[string][][]string{
		"accept":          {{"accept", proposal}, {"accept", proposal, "--reverify"}},
		"init":            {{"init", "--name", "payments", "--provider", "ubiquex/aws@1.4.0"}, {"init", "--reset-ledger", "--force"}},
		"plan":            {{"plan", intent}},
		"providers check": {{"providers", "check"}},
		"render":          {{"render", "--sync-overrides"}, {"render", "--from-drift", "payments.fake_widget.a"}},
		"resolve":         {{"resolve", intent}},
		"revert-plan":     {{"revert-plan", oldEntryID}, {"revert-plan", oldEntryID[:12]}},
		"scan":            {{"scan"}, {"scan", "--type", "fake_widget", "--name", "a", "--propose", "adopt"}},
		"ship":            {{"ship", oldEntryID, "--yes"}, {"ship", oldEntryID[:12], "--yes"}},
		"stats":           {{"stats"}, {"stats", "--json"}},
		"store gc":        nil, // TestLedgerFromBefore_InARemoteStore
		"verify":          {{"verify"}, {"verify", "--json"}},
	}
	for name := range triedCommands {
		if _, ok := args[name]; !ok {
			t.Errorf("ubx %s is not tried on a ledger from before", name)
		}
	}
	refuses := func(root string, args ...string) {
		t.Helper()
		before := snapshot(t, root)
		out, err := runUbx(t, nil, args...)
		if exitCode(err) != 2 || !strings.Contains(errText(err), core.ErrLedgerFromBefore.Error()) {
			t.Errorf("ubx %q: exit %d, %v\n%s", args, exitCode(err), err, out)
		}
		if got := changed(before, snapshot(t, root)); len(got) > 0 {
			t.Errorf("ubx %q changed %q", args, got)
		}
	}
	for _, tries := range args {
		for _, try := range tries {
			root := ledgerFromBefore(t)
			refuses(root, append(try, "--ledger", root)...)
		}
	}
	root := ledgerFromBefore(t)
	refuses(root, "promote", oldEntryID, "--from", root, "--to", empty)
	refuses(root, "promote", oldEntryID[:12], "--from", root, "--to", empty)
	refuses(root, "mcp", "--serve", root)
	if _, err := runUbx(t, nil, "mcp", "--serve", root); strings.Contains(errText(err), "To start without asking") {
		t.Errorf("a name does not help: %v", err)
	}
}

// TestLedgerFromBefore_InARemoteStore: ubx store gc works on nothing else, and it
// is what deletes. An entry that no other follows would be an orphan to it.
func TestLedgerFromBefore_InARemoteStore(t *testing.T) {
	ctx := context.Background()
	address, bucket := remoteStoreFixture(t)
	store := ledgerstore.New(bucket)
	orphan := strings.Repeat("ab", 32)
	for _, id := range []string{oldEntryID, orphan} {
		if err := store.WriteProposalIfAbsent(ctx, id, []byte(strings.ReplaceAll(oldEntry, oldEntryID, id))); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AdvanceHead(ctx, "", oldEntryID); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"store", "gc"}, {"store", "gc", "--yes"}, {"verify"}, {"stats"}, {"ship", oldEntryID, "--yes"}} {
		out, err := runUbx(t, nil, append(args, "--ledger", address)...)
		if exitCode(err) != 2 || !strings.Contains(errText(err), core.ErrLedgerFromBefore.Error()) {
			t.Errorf("ubx %q: exit %d, %v\n%s", args, exitCode(err), err, out)
		}
	}
	for _, id := range []string{oldEntryID, orphan} {
		if _, err := store.ReadProposal(ctx, id); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	if head, err := store.Head(ctx); err != nil || head != oldEntryID {
		t.Errorf("the head is %q now (%v)", head, err)
	}
}

// TestLedgerFromBefore_EveryTool: a server that was given the stack's name starts
// without reading the ledger. Then each tool says it.
func TestLedgerFromBefore_EveryTool(t *testing.T) {
	root := ledgerFromBefore(t)
	before := snapshot(t, root)
	h := newChangeHarnessForRoots(t, "payments="+root)
	calls := map[string][]map[string]any{
		"apply":   {{"stack": "payments", "proposal_hash": oldEntryID}},
		"history": {{"stack": "payments"}},
		"plan": {
			{"stack": "payments", "change": map[string]any{"resources": []any{}}, "summary": "x"},
			{"stack": "payments", "settings": map[string]any{}, "summary": "x"},
			{"stack": "payments", "restore": map[string]any{"to": oldEntryID}, "summary": "x"},
			{"stack": "payments", "reconcile": map[string]any{"address": "payments.fake_widget.a", "action": "keep"}, "summary": "x"},
		},
		"scan":   {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"}},
		"schema": {{"stack": "payments"}, {"stack": "payments", "type": "fake_widget"}},
		"stacks": {{}},
		"state":  {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"}},
		"why":    {{"stack": "payments", "subject": oldEntryID}, {"stack": "payments", "subject": "payments.fake_widget.a"}},
	}
	for name, tries := range calls {
		for _, args := range tries {
			res := callTool(t, h.session, name, args)
			if text := toolTextContent(t, res); !strings.Contains(text, core.ErrLedgerFromBefore.Error()) || !res.IsError && name != "stacks" {
				t.Errorf("%s %v: %s", name, args, text)
			}
		}
	}
	if got := changed(before, snapshot(t, root)); len(got) > 0 {
		t.Errorf("the tools changed %q", got)
	}
}
