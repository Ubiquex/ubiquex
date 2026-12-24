package cli

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// The served history tool (UBI-306).

func (h *changeHarness) history(t *testing.T, args map[string]any) historyJSON {
	t.Helper()
	if _, ok := args["stack"]; !ok {
		args["stack"] = "payments"
	}
	var out historyJSON
	callToolJSON(t, h.session, "history", args, &out)
	return out
}

func historyIDs(h historyJSON) []string {
	ids := []string{}
	for _, e := range h.Entries {
		ids = append(ids, e.ID)
	}
	return ids
}

// writeTwoStackLedger writes one git-local ledger whose chain alternates
// between two stacks, starting and ending on billing, so payments' pages
// have the other stack's entries before, between and after their own.
// Returns the root and each stack's ids, newest first.
func writeTwoStackLedger(t *testing.T) (root string, payments, billing []string) {
	t.Helper()
	root = t.TempDir()
	parent := ""
	for i, stack := range []string{"billing", "payments", "billing", "payments", "payments", "billing", "payments", "payments", "billing"} {
		name := fmt.Sprintf("%s-%d", stack, i)
		at := fmt.Sprintf("2026-08-%02dT09:00:00Z", i+1)
		entry := fmt.Sprintf(`{
  "schema_version": 2, "id": "ID", "stack": %q, "parent": %q, "kind": "change",
  "intent": {"summary": "add %s"},
  "delta": {"creates": [{"stack": %q, "type": "fake_widget", "name": %q, "config": {"name": %q}}]},
  "resolution": {"resolved_at": %q},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": %q},
  "status": "accepted"
}`, stack, parent, name, stack, name, name, at, at)
		parent = writeHandWrittenEntry(t, root, entry, at, name)
		if stack == "payments" {
			payments = append([]string{parent}, payments...)
		} else {
			billing = append([]string{parent}, billing...)
		}
	}
	return root, payments, billing
}

// TestMCPHistory_OnlyTheNamedStacksProposals: on a ledger holding two
// stacks, history lists and counts the named stack's proposals only, on
// one page and across pages, and total agrees with state's own count.
func TestMCPHistory_OnlyTheNamedStacksProposals(t *testing.T) {
	root, payments, billing := writeTwoStackLedger(t)
	h := serveLedger(t, root, "payments")

	all := h.history(t, map[string]any{})
	if !reflect.DeepEqual(historyIDs(all), payments) || all.Total != len(payments) || all.Truncated {
		t.Fatalf("history(payments) = %v, total %d, truncated %v; want exactly %v", historyIDs(all), all.Total, all.Truncated, payments)
	}
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &st)
	if st.Summary.ProposalsTotal != all.Total {
		t.Fatalf("state counts %d proposals, history %d", st.Summary.ProposalsTotal, all.Total)
	}

	// Paging the way the description says to: before is the last entry's
	// id, for as long as truncated is true.
	for _, limit := range []int{1, 2, 3, len(payments)} {
		var got []string
		args := map[string]any{"limit": limit}
		for page := 0; ; page++ {
			if page > len(payments) {
				t.Fatalf("limit %d: paging does not end", limit)
			}
			out := h.history(t, args)
			if out.Total != len(payments) {
				t.Fatalf("limit %d, page %d: total = %d, want the stack's whole history, %d", limit, page, out.Total, len(payments))
			}
			if len(out.Entries) == 0 || len(out.Entries) > limit {
				t.Fatalf("limit %d, page %d: %d entries", limit, page, len(out.Entries))
			}
			got = append(got, historyIDs(out)...)
			if want := len(got) < len(payments); out.Truncated != want {
				t.Fatalf("limit %d, page %d: truncated = %v with %d of %d seen", limit, page, out.Truncated, len(got), len(payments))
			}
			if !out.Truncated {
				break
			}
			args = map[string]any{"limit": limit, "before": got[len(got)-1]}
		}
		if !reflect.DeepEqual(got, payments) {
			t.Fatalf("limit %d: pages gave %v, want %v", limit, got, payments)
		}
	}

	// Nothing is older than the oldest entry. That is an empty page, not
	// an error, and entries is a list rather than null.
	res := callTool(t, h.session, "history", map[string]any{"stack": "payments", "before": payments[len(payments)-1]})
	if text := toolTextContent(t, res); res.IsError || !strings.Contains(text, `"entries":[]`) || !strings.Contains(text, `"truncated":false`) {
		t.Fatalf("before the oldest entry: %s", text)
	}

	// No answer carries anything of billing's.
	for _, args := range []map[string]any{{"stack": "payments"}, {"stack": "payments", "limit": 2}, {"stack": "payments", "before": payments[1]}} {
		text := toolTextContent(t, callTool(t, h.session, "history", args))
		if strings.Contains(text, "billing") {
			t.Errorf("history %v mentions the other stack: %s", args, text)
		}
		for _, id := range billing {
			if strings.Contains(text, id) {
				t.Errorf("history %v gives the other stack's proposal %s", args, id)
			}
		}
	}
}

// TestMCPHistory_BeforeOutsideTheStackIsRefused: an id that belongs to
// another stack in the same ledger and an id that is in no ledger get the
// same refusal, word for word, so the refusal does not say which it was.
func TestMCPHistory_BeforeOutsideTheStackIsRefused(t *testing.T) {
	root, _, billing := writeTwoStackLedger(t)
	h := serveLedger(t, root, "payments")

	nobodys := strings.Repeat("e", 64)
	refusal := func(id string) string {
		msg := callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": id})
		if !strings.Contains(msg, "is not in stack payments's history") {
			t.Errorf("before %s: %s", id, msg)
		}
		return strings.ReplaceAll(msg, id, "<id>")
	}
	want := refusal(nobodys)
	if strings.Contains(want, "billing") {
		t.Fatalf("the refusal names the other stack: %s", want)
	}
	for _, id := range billing {
		if got := refusal(id); got != want {
			t.Errorf("another stack's id is refused differently from an unknown one:\n%s\n%s", got, want)
		}
	}

	// Not an id at all: a prefix is refused before the ledger is opened,
	// so it cannot be used to probe for one either.
	for _, bad := range []string{billing[0][:12], "prod-rollback"} {
		if msg := callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": bad}); !strings.Contains(msg, "full 64-character proposal id") {
			t.Errorf("before %q: %s", bad, msg)
		}
	}
}

// TestMCPHistory_EntriesAreUbxHistorys: on a ledger with one stack the
// answer is ubx_history's, field for field.
func TestMCPHistory_EntriesAreUbxHistorys(t *testing.T) {
	ledgerDir, addr := createThenDestroy(t)
	h := serveLedger(t, ledgerDir, "payments")
	for _, args := range []map[string]any{{"stack": "payments"}, {"stack": "payments", "limit": 1}} {
		served := callTool(t, h.session, "history", args)
		older := callTool(t, h.session, "ubx_history", args)
		if served.IsError || older.IsError || !reflect.DeepEqual(served.StructuredContent, older.StructuredContent) {
			t.Fatalf("%v:\nhistory     %s\nubx_history %s", args, toolTextContent(t, served), toolTextContent(t, older))
		}
	}

	// The resource is gone from state, and its proposals are still here,
	// each with an id why takes.
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &st)
	out := h.history(t, map[string]any{})
	if len(st.Resources) != 0 || len(out.Entries) < 2 || out.Entries[0].Terminates != 1 {
		t.Fatalf("after a destroy: state %+v, history %+v", st.Resources, out.Entries)
	}
	w := h.why(t, map[string]any{"subject": out.Entries[0].ID})
	if len(w.Records) != 1 || w.Records[0].Proposal != out.Entries[0].ID {
		t.Fatalf("why on history's newest id (%s): %+v", addr, w)
	}
}

// TestMCPHistory_RemovedMethodsFixture is UBI-300's fixture as a history
// test: pr_merge and pr_review records are listed as recorded, approvers
// kept, and marked as from a removed method. A method that still exists
// is not marked.
func TestMCPHistory_RemovedMethodsFixture(t *testing.T) {
	dir, mergeID, reviewID := writeRemovedMethodLedger(t)
	h := serveLedger(t, dir, "demo")
	out := h.history(t, map[string]any{"stack": "demo"})
	if !reflect.DeepEqual(historyIDs(out), []string{reviewID, mergeID}) || out.Total != 2 {
		t.Fatalf("history: %+v", out)
	}
	for i, want := range []struct{ via, by, at, summary string }{
		{"pr_review", "bob", "2026-08-21T09:10:00Z", "dead-letter queue beside it"},
		{"pr_merge", "roozbeh,alice", "2026-08-20T09:30:00Z", "queue for the payments pipeline"},
	} {
		e := out.Entries[i]
		if !e.Accepted || e.AcceptedVia != want.via || !e.RemovedMethod || strings.Join(e.AcceptedBy, ",") != want.by ||
			e.AcceptedAt != want.at || e.Summary != want.summary {
			t.Errorf("entry %d = %+v, want %+v marked removed_method", i, e, want)
		}
	}
	// The older tool's and the CLI's payloads are not changed.
	if text := toolTextContent(t, callTool(t, h.session, "ubx_history", map[string]any{"stack": "demo"})); strings.Contains(text, "removed_method") {
		t.Errorf("ubx_history's payload changed: %s", text)
	}
	if cliOut, err := runUbx(t, nil, "history", "--ledger-dir", dir, "--json"); err != nil || strings.Contains(cliOut, "removed_method") {
		t.Errorf("ubx history --json's payload changed: %v\n%s", err, cliOut)
	}
}

// TestMCPHistory_HCLBlueprintFixture is UBI-301's fixture as a history
// test: a .ubx.hcl blueprint call is listed like any other change.
func TestMCPHistory_HCLBlueprintFixture(t *testing.T) {
	dir, id := writeHCLCallLedger(t)
	h := serveLedger(t, dir, "demo")
	out := h.history(t, map[string]any{"stack": "demo"})
	if len(out.Entries) != 1 || out.Total != 1 {
		t.Fatalf("history: %+v", out)
	}
	e := out.Entries[0]
	if e.ID != id || e.Kind != string(core.KindChange) || e.Summary != "platform from demo.ubx.hcl" || e.Creates != 2 ||
		e.AcceptedVia != "local" || e.RemovedMethod {
		t.Fatalf("entry: %+v", e)
	}
}

func TestMCPHistory_NeverContactsAProvider(t *testing.T) {
	root, _ := servedFixtureStack(t)
	h := brokenProviderStack(t, root, "payments")
	if out := h.history(t, map[string]any{}); len(out.Entries) != 1 {
		t.Fatalf("history without a reachable provider: %+v", out)
	}
	// The same server's schema does need the provider, which is what
	// makes the history call above evidence rather than luck.
	if msg := callToolError(t, h.session, "schema", map[string]any{"stack": "payments"}); msg == "" {
		t.Fatal("schema succeeded with no provider")
	}
}

// TestMCPHistory_WritesNothing: every shape of call, refusals included,
// leaves the stack root as it found it. The ledger here has no salt, so a
// call that created one would show.
func TestMCPHistory_WritesNothing(t *testing.T) {
	root, payments, billing := writeTwoStackLedger(t)
	h := serveLedger(t, root, "payments")
	before := snapshot(t, root)
	if _, ok := before[filepath.Join(".ubx", "salt")]; ok {
		t.Fatal("precondition: the fixture already has a salt")
	}
	h.history(t, map[string]any{})
	h.history(t, map[string]any{"limit": 2, "before": payments[1]})
	callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": billing[0]})
	if got := changed(before, snapshot(t, root)); len(got) != 0 {
		t.Fatalf("history changed files in the stack root: %v", got)
	}
}
