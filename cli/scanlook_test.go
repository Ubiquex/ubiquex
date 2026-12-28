package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// lookStack is payments with the vaults b and c, and scan is `ubx scan` on it,
// which has to end with want. It fails if the scan wrote anything.
func lookStack(t *testing.T) (h *changeHarness, scan func(want int, args ...string) string) {
	t.Helper()
	h = vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", map[string]any{"note": "one", "password": ref("db_password")})))
	vaultApplied(t, h, change("add c", vaultAs("c", "create", obj{"note": "c"})))
	return h, func(want int, args ...string) string {
		t.Helper()
		before := snapshot(t, h.root)
		out, err := runUbx(t, nil, append([]string{"scan", "--stack", "payments", "--provider", fakeProviderBinary, "--ledger-dir", h.root}, args...)...)
		if exitCode(err) != want {
			t.Errorf("scan %v ended with %d, want %d: %v\n%s", args, exitCode(err), want, err, out)
		}
		if wrote := changed(before, snapshot(t, h.root)); len(wrote) != 0 {
			t.Errorf("scan %v wrote %v", args, wrote)
		}
		return out + errText(err)
	}
}

func oneVault(name string, more ...string) []string {
	return append([]string{"--type", "fake_vault", "--name", name}, more...)
}

func deleteVaultC(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-c.json")); err != nil {
		t.Fatal(err)
	}
}

// TestScan_ForAScript holds scan's help to what it says to a script: without
// --propose nothing is saved, whatever it finds, the exit codes are as they
// say, --json is what the scan tool answers, and `ubx ship` finds nothing.
func TestScan_ForAScript(t *testing.T) {
	h, scan := lookStack(t)
	for _, step := range []struct {
		name        string
		do          func()
		stack, b, c int // exit codes
	}{
		{"clean", func() {}, 0, 0, 0},
		{"b changed", func() { setInAPI(t, "note", "by hand") }, 1, 1, 0},
		{"c deleted too", func() { deleteVaultC(t) }, 2, 1, 2},
	} {
		step.do()
		for _, c := range []struct {
			args []string
			tool map[string]any
			want int
		}{
			{nil, nil, step.stack},
			{oneVault("b"), map[string]any{"address": vaultAddr}, step.b},
			{oneVault("c"), map[string]any{"address": "payments.fake_vault.c"}, step.c},
		} {
			scan(c.want, c.args...)
			before := snapshot(t, h.root)
			out, err := runUbx(t, nil, append([]string{"scan", "--stack", "payments", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--json"}, c.args...)...)
			if exitCode(err) != c.want {
				t.Errorf("%s: scan %v --json ended with %v, want %d", step.name, c.args, err, c.want)
			}
			if wrote := changed(before, snapshot(t, h.root)); len(wrote) != 0 {
				t.Errorf("%s: scan %v --json wrote %v", step.name, c.args, wrote)
			}
			var cli, tool any
			if err := json.Unmarshal([]byte(out), &cli); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			_, text := scanCall(t, h.session, c.tool)
			if err := json.Unmarshal([]byte(text), &tool); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cli, tool) {
				t.Errorf("%s: scan %v --json gives\n%s\nand the tool\n%s", step.name, c.args, out, text)
			}
		}
	}

	out, err := runUbx(t, nil, "ship", "--stack", "payments", "--yes", "--provider", fakeProviderBinary, "--ledger-dir", h.root)
	if exitCode(err) != 2 || !strings.Contains(errText(err), "no plans in .ubx/plans/") {
		t.Errorf("ubx ship --yes: %v\n%s", err, out)
	}
}

// TestScan_JSON_Stack holds the form of the document for a whole stack.
func TestScan_JSON_Stack(t *testing.T) {
	_, scan := lookStack(t)
	setInAPI(t, "note", "by hand")
	deleteVaultC(t)
	out := scan(2, "--json", "--no-attribution")
	out = out[:strings.LastIndex(out, "}")+1]
	const want = `{
  "format": 1,
  "stack": "payments",
  "resources": [
    {
      "address": "payments.fake_vault.b",
      "status": "drifted",
      "diff": [
        {
          "path": "note",
          "before": "one",
          "after": "by hand"
        }
      ]
    },
    {
      "address": "payments.fake_vault.c",
      "status": "not_found",
      "reason": "the provider returned no state for the lookup the ledger recorded: the resource no longer exists, or that lookup no longer finds it"
    }
  ],
  "summary": {
    "total": 2,
    "clean": 0,
    "drifted": 1,
    "not_found": 1,
    "unmanaged": 0,
    "unreadable": 0
  }
}`
	if out != want {
		t.Errorf("got\n%s", out)
	}
}

// TestScan_ShowsValues: a person sees the values before and after, a sensitive
// one hidden, and what to type. Typing that makes the plan.
func TestScan_ShowsValues(t *testing.T) {
	h, scan := lookStack(t)
	setInAPI(t, "note", "by hand")
	setInAPI(t, "password", "Changed-made-up")
	for _, args := range [][]string{nil, oneVault("b")} {
		out := scan(1, args...)
		saysAll(t, "ubx scan", out, []string{"drifted: " + vaultAddr, `~ note: "one" -> "by hand"`, "~ password: (redacted) -> (redacted)",
			"next: ubx scan --stack payments --type fake_vault --name b --propose adopt"})
		for _, not := range []string{pwValue, "Changed-made-up", "ubx ship", "plan store"} {
			if strings.Contains(out, not) {
				t.Errorf("scan %v says %q:\n%s", args, not, out)
			}
		}
	}
	for _, c := range []struct {
		propose string
		plans   int
	}{{"adopt", 1}, {"revert", 1}, {"both", 2}} {
		if err := os.RemoveAll(filepath.Join(h.root, ".ubx", "plans")); err != nil {
			t.Fatal(err)
		}
		setInAPI(t, "password", pwValue) // a secret can't be put back
		out, err := runUbx(t, nil, "scan", "--stack", "payments", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--propose", c.propose)
		saved, _ := listPlanFiles(h.root)
		if exitCode(err) != 1 || len(saved) != c.plans {
			t.Errorf("--propose %s: %v, %d plans\n%s", c.propose, err, len(saved), out)
		}
	}
}

// TestScan_WithoutTheSalt: a fresh clone has no .ubx/salt. No fingerprint can
// be compared there, so a sensitive attribute is not known, not drifted.
func TestScan_WithoutTheSalt(t *testing.T) {
	h, scan := lookStack(t)
	if err := os.Remove(filepath.Join(h.root, ".ubx", "salt")); err != nil {
		t.Fatal(err)
	}
	out := scan(0)
	saysAll(t, "ubx scan", out, []string{"not known: " + vaultAddr + ": password -- the ledger's salt is not here", "no drift: all 2"})
	saysAll(t, "ubx scan --json", strings.Join(strings.Fields(scan(0, oneVault("b", "--json")...)), ""), []string{`"status":"clean"`, `"not_known":["password"]`})
	setInAPI(t, "note", "by hand")
	saysAll(t, "ubx scan", scan(1), []string{`~ note: "one" -> "by hand"`, "not known: " + vaultAddr + ": password"})
	setInAPI(t, "password", nil)
	setInAPI(t, "note", "one")
	saysAll(t, "ubx scan", scan(0), []string{"password -- the provider returns no value there"})
}

// TestScan_OneResource: which scans of one resource only look, and which make
// a plan without --propose.
func TestScan_OneResource(t *testing.T) {
	h, scan := lookStack(t)
	saysAll(t, "a name the ledger doesn't hold", scan(2, oneVault("typo")...), []string{"the ledger holds no such resource", "--lookup", "resource unreadable"})
	saysAll(t, "--out", scan(2, oneVault("b", "--out", filepath.Join(h.root, "x.json"))...), []string{"--out is for a proposal"})
	saysAll(t, "--propose with nothing", scan(2, oneVault("b", "--propose", "")...), []string{`must be "adopt", "revert", or "both"`})

	// With a lookup, one that the ledger holds is still only looked at.
	saysAll(t, "a lookup for b", scan(1, oneVault("b", "--lookup", `{"id":"vault-vault-c","name":"vault-c"}`)...), []string{"drifted: " + vaultAddr})
	saysAll(t, "a wrong lookup for b", scan(2, oneVault("b", "--lookup", `{"id":"vault-none","name":"none"}`)...), []string{"unreadable: " + vaultAddr})

	// One that was destroyed is looked for where it was.
	before := inVault(t, "c")
	vaultApplied(t, h, map[string]any{"intent": obj{"summary": "destroy c"}, "destroys": []string{"payments.fake_vault.c"}})
	saysAll(t, "a destroyed one", scan(2, oneVault("c")...), []string{"not found: payments.fake_vault.c"})
	writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-c.json"), before)
	saysAll(t, "a destroyed one that is back", scan(1, oneVault("c")...),
		[]string{"not managed: payments.fake_vault.c", "--name c --propose adopt", "something is there that the ledger doesn't hold"})

	out, err := runUbx(t, nil, append([]string{"scan", "--stack", "payments", "--provider", fakeProviderBinary, "--ledger-dir", h.root,
		"--lookup", `{"id":"vault-vault-c","name":"vault-c"}`}, oneVault("new")...)...)
	saved, _ := listPlanFiles(h.root)
	if exitCode(err) != 1 || len(saved) != 1 || saved[0].P.Kind != core.KindAdoption {
		t.Errorf("one to adopt: %v, %d plans\n%s", err, len(saved), out)
	}
}

func inVault(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestScan_SaysWhoWhenItKnows(t *testing.T) {
	st := &styler{}
	event := scanEvent{Actor: "ana", Event: "PutThing", Time: "2026-12-28T10:00:00Z", SourceIP: "192.0.2.1", EventID: "1"}
	for want, a := range map[string]*scanAttribution{
		"": nil,
		"who: ana · PutThing · 2026-12-28T10:00:00Z from 192.0.2.1":                                                          {Result: attributionFound, Events: []scanEvent{event}},
		"who: ana · PutThing · 2026-12-28T10:00:00Z from 192.0.2.1 (the newest of 2 events about it. --json gives them all)": {Result: attributionFound, Events: []scanEvent{event, event}},
		"attribution: AWS CloudTrail was read":                                                                               {Result: attributionNothing, Detail: "AWS CloudTrail was read"},
		"attribution: not known (ubx has no audit log to read for this provider)":                                            {Result: attributionNoAuditLog, Detail: "x"},
	} {
		if got := lookedForWho(st, a); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
