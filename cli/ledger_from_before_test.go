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

// entryFromBefore is the newest entry of a ledger from before v0.1.0, and its first
// one is the one before that, if there is one.
type entryFromBefore struct {
	id, json string
	first    *entryFromBefore
}

// entriesFromBefore are an entry with a version that ubx no longer writes, one with the
// version that it writes but no settings, as the oldest ledgers begin, and one after the
// settings that does not name their approval, as the last of them have it.
func entriesFromBefore(t *testing.T) map[string]entryFromBefore {
	t.Helper()
	noSettings := acceptedOf(t, stackChange("payments", "", "a"))
	settings, err := core.Open(t.TempDir()).ProposeSettings("payments", core.StackSettings{}, "what payments is")
	if err != nil {
		t.Fatal(err)
	}
	acceptedOf(t, settings)
	second := acceptedOf(t, stackChange("payments", settings.ID, "a"))
	return map[string]entryFromBefore{
		"another version":   {id: oldEntryID, json: oldEntry},
		"no settings":       {id: noSettings.ID, json: asJSON(t, noSettings)},
		"no approval named": {id: second.ID, json: asJSON(t, second), first: &entryFromBefore{id: settings.ID, json: asJSON(t, settings)}},
	}
}

func ledgerFromBefore(t *testing.T, e entryFromBefore) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		filepath.Join("ledger", "proposals", e.id+".prop.json"): e.json,
		filepath.Join(".ubx", "ledger.lock"):                    e.id + "\n",
	}
	if e.first != nil {
		files[filepath.Join("ledger", "proposals", e.first.id+".prop.json")] = e.first.json
	}
	for file, content := range files {
		file = filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, content)
	}
	return root
}

// saysFromBefore reports whether that is how a command refuses the ledger that
// begins with e. ubx verify reads one without settings, and finds it.
func saysFromBefore(command string, e entryFromBefore, out string, err error) bool {
	words := core.ErrLedgerFromBefore.Error()
	if command == "verify" && e.id != oldEntryID {
		return exitCode(err) == 1 && strings.Contains(out, words) && strings.Contains(out, core.FindingMisplacedEntry)
	}
	return exitCode(err) == 2 && strings.Contains(errText(err), words)
}

// TestLedgerFromBefore_EveryCommand: each command that takes a ledger refuses one
// from before v0.1.0 with the same words, and leaves every file of it as it was.
// The commands are those of triedCommands, which has every one with --ledger.
func TestLedgerFromBefore_EveryCommand(t *testing.T) {
	for name, e := range entriesFromBefore(t) {
		t.Run(name, func(t *testing.T) {
			proposal := filepath.Join(t.TempDir(), "change.json")
			writeFile(t, proposal, asJSON(t, stackChange("payments", e.id, "a")))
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
				"revert-plan":     {{"revert-plan", e.id}, {"revert-plan", e.id[:12]}},
				"scan":            {{"scan"}, {"scan", "--type", "fake_widget", "--name", "a", "--propose", "adopt"}},
				"ship":            {{"ship", e.id, "--yes"}, {"ship", e.id[:12], "--yes"}},
				"stats":           {{"stats"}, {"stats", "--json"}},
				"store gc":        nil, // TestLedgerFromBefore_InARemoteStore
				"verify":          {{"verify"}, {"verify", "--json"}},
			}
			for command := range triedCommands {
				if _, ok := args[command]; !ok {
					t.Errorf("ubx %s is not tried on a ledger from before", command)
				}
			}
			refuses := func(root string, args ...string) {
				t.Helper()
				before := snapshot(t, root)
				out, err := runUbx(t, nil, args...)
				if !saysFromBefore(args[0], e, out, err) {
					t.Errorf("ubx %q: exit %d, %v\n%s", args, exitCode(err), err, out)
				}
				if got := changed(before, snapshot(t, root)); len(got) > 0 {
					t.Errorf("ubx %q changed %q", args, got)
				}
			}
			for _, tries := range args {
				for _, try := range tries {
					root := ledgerFromBefore(t, e)
					refuses(root, append(try, "--ledger", root)...)
				}
			}
			root := ledgerFromBefore(t, e)
			refuses(root, "promote", e.id, "--from", root, "--to", empty)
			refuses(root, "promote", e.id[:12], "--from", root, "--to", empty)
			refuses(root, "mcp", "--serve", root)
			if _, err := runUbx(t, nil, "mcp", "--serve", root); strings.Contains(errText(err), "To start without asking") {
				t.Errorf("a name does not help: %v", err)
			}
		})
	}
}

// TestLedgerFromBefore_InARemoteStore: ubx store gc works on nothing else, and it
// is what deletes. An entry that no other follows would be an orphan to it.
func TestLedgerFromBefore_InARemoteStore(t *testing.T) {
	for name, e := range entriesFromBefore(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			address, bucket := remoteStoreFixture(t)
			store := ledgerstore.New(bucket)
			orphan := strings.Repeat("ab", 32)
			for _, id := range []string{e.id, orphan} {
				if err := store.WriteProposalIfAbsent(ctx, id, []byte(strings.ReplaceAll(e.json, e.id, id))); err != nil {
					t.Fatal(err)
				}
			}
			if e.first != nil {
				if err := store.WriteProposalIfAbsent(ctx, e.first.id, []byte(e.first.json)); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.AdvanceHead(ctx, "", e.id); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"store", "gc"}, {"store", "gc", "--yes"}, {"verify"}, {"stats"}, {"ship", e.id, "--yes"}} {
				out, err := runUbx(t, nil, append(args, "--ledger", address)...)
				if !saysFromBefore(args[0], e, out, err) {
					t.Errorf("ubx %q: exit %d, %v\n%s", args, exitCode(err), err, out)
				}
			}
			for _, id := range []string{e.id, orphan} {
				if _, err := store.ReadProposal(ctx, id); err != nil {
					t.Errorf("%s: %v", id, err)
				}
			}
			if head, err := store.Head(ctx); err != nil || head != e.id {
				t.Errorf("the head is %q now (%v)", head, err)
			}
		})
	}
}

// TestLedgerFromBefore_EveryTool: a server that was given the stack's name starts
// without reading the ledger. Then each tool says it.
func TestLedgerFromBefore_EveryTool(t *testing.T) {
	for name, e := range entriesFromBefore(t) {
		t.Run(name, func(t *testing.T) {
			root := ledgerFromBefore(t, e)
			before := snapshot(t, root)
			h := newChangeHarnessForRoots(t, "payments="+root)
			calls := map[string][]map[string]any{
				"apply":   {{"stack": "payments", "proposal_hash": e.id}},
				"history": {{"stack": "payments"}},
				"plan": {
					{"stack": "payments", "change": map[string]any{"resources": []any{}}, "summary": "x"},
					{"stack": "payments", "settings": map[string]any{}, "summary": "x"},
					{"stack": "payments", "restore": map[string]any{"to": e.id}, "summary": "x"},
					{"stack": "payments", "reconcile": map[string]any{"address": "payments.fake_widget.a", "action": "keep"}, "summary": "x"},
				},
				"scan":   {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"}},
				"schema": {{"stack": "payments"}, {"stack": "payments", "type": "fake_widget"}},
				"stacks": {{}},
				"state":  {{"stack": "payments"}, {"stack": "payments", "address": "payments.fake_widget.a"}},
				"why":    {{"stack": "payments", "subject": e.id}, {"stack": "payments", "subject": "payments.fake_widget.a"}},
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
		})
	}
}
