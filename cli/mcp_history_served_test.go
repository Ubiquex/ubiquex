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

// writePaymentsLedger writes a ledger with the settings of payments and then n
// creates, and returns the ids, newest first.
func writePaymentsLedger(t *testing.T, n int) (root string, ids []string) {
	t.Helper()
	root = t.TempDir()
	ids = []string{begun(t, core.Open(root), "payments")}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("payments-%d", i)
		at := fmt.Sprintf("2026-08-%02dT09:00:00Z", i+1)
		entry := fmt.Sprintf(`{
  "schema_version": 1, "id": "ID", "stack": "payments", "parent": %q, "kind": "change",
  "intent": {"summary": "add %s"},
  "delta": {"creates": [{"stack": "payments", "type": "fake_widget", "name": %q, "config": {"name": %q}}]},
  "resolution": {"resolved_at": %q},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": %q},
  "status": "accepted"
}`, ids[0], name, name, name, at, at)
		ids = append([]string{writeHandWrittenEntry(t, root, entry, at, name)}, ids...)
	}
	return root, ids
}

// historyOf is servedHistory over root's whole chain, as the history tool
// calls it.
func historyOf(t *testing.T, root, stack string) func(args map[string]any) (*historyJSON, error) {
	t.Helper()
	ledger := core.Open(root)
	chain, err := ledger.Chain()
	if err != nil {
		t.Fatal(err)
	}
	return func(args map[string]any) (*historyJSON, error) {
		before, _ := args["before"].(string)
		limit, _ := args["limit"].(int)
		return servedHistory(ledger, chain, stack, before, historyToolLimit(limit))
	}
}

// checkPages asks history for want, newest first, whole and paged the way
// the description says to: before is the last entry's id, for as long as
// truncated is true.
func checkPages(t *testing.T, history func(args map[string]any) (*historyJSON, error), want []string) {
	t.Helper()
	ask := func(args map[string]any) *historyJSON {
		t.Helper()
		out, err := history(args)
		if err != nil {
			t.Fatalf("history %v: %v", args, err)
		}
		return out
	}
	all := ask(map[string]any{})
	if !reflect.DeepEqual(historyIDs(*all), want) || all.Total != len(want) || all.Truncated {
		t.Fatalf("history = %v, total %d, truncated %v; want exactly %v", historyIDs(*all), all.Total, all.Truncated, want)
	}
	for _, limit := range []int{1, 2, 3, len(want)} {
		var got []string
		args := map[string]any{"limit": limit}
		for page := 0; ; page++ {
			if page > len(want) {
				t.Fatalf("limit %d: paging does not end", limit)
			}
			out := ask(args)
			if out.Total != len(want) {
				t.Fatalf("limit %d, page %d: total = %d, want the stack's whole history, %d", limit, page, out.Total, len(want))
			}
			if len(out.Entries) == 0 || len(out.Entries) > limit {
				t.Fatalf("limit %d, page %d: %d entries", limit, page, len(out.Entries))
			}
			got = append(got, historyIDs(*out)...)
			if more := len(got) < len(want); out.Truncated != more {
				t.Fatalf("limit %d, page %d: truncated = %v with %d of %d seen", limit, page, out.Truncated, len(got), len(want))
			}
			if !out.Truncated {
				break
			}
			args = map[string]any{"limit": limit, "before": got[len(got)-1]}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: pages gave %v, want %v", limit, got, want)
		}
	}
}

// TestMCPHistory_Pages: the same through the tool, and total agrees with
// state's own count.
func TestMCPHistory_Pages(t *testing.T) {
	root, payments := writePaymentsLedger(t, 5)
	h := serveLedger(t, root, "payments")
	checkPages(t, func(args map[string]any) (*historyJSON, error) {
		out := h.history(t, args)
		return &out, nil
	}, payments)
	var st stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments"}, &st)
	if st.Summary.ProposalsTotal != len(payments) {
		t.Fatalf("state counts %d proposals, history %d", st.Summary.ProposalsTotal, len(payments))
	}

	// Nothing is older than the oldest entry. That is an empty page, not
	// an error, and entries is a list rather than null.
	res := callTool(t, h.session, "history", map[string]any{"stack": "payments", "before": payments[len(payments)-1]})
	if text := toolTextContent(t, res); res.IsError || !strings.Contains(text, `"entries":[]`) || !strings.Contains(text, `"truncated":false`) {
		t.Fatalf("before the oldest entry: %s", text)
	}
}

// TestMCPHistory_BeforeHasToBeAnID: a prefix or an alias is refused before
// the ledger is opened, so it cannot be used to probe for an id. An id that is not
// in the ledger is refused too.
func TestMCPHistory_BeforeHasToBeAnID(t *testing.T) {
	root, payments := writePaymentsLedger(t, 1)
	h := serveLedger(t, root, "payments")
	for _, bad := range []string{payments[0][:12], "prod-rollback"} {
		if msg := callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": bad}); !strings.Contains(msg, "full 64-character proposal id") {
			t.Errorf("before %q: %s", bad, msg)
		}
	}
	saysAll(t, "nobody's id", callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": nobodysID}), []string{nobodysID + " is not in stack payments's history"})
}

func TestMCPHistory_NeverContactsAProvider(t *testing.T) {
	root, _ := servedFixtureStack(t)
	h := brokenProviderStack(t, root, "payments")
	if out := h.history(t, map[string]any{}); len(out.Entries) != 2 {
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
	root, payments := writePaymentsLedger(t, 3)
	h := serveLedger(t, root, "payments")
	before := snapshot(t, root)
	if _, ok := before[filepath.Join(".ubx", "salt")]; ok {
		t.Fatal("precondition: the fixture already has a salt")
	}
	h.history(t, map[string]any{})
	h.history(t, map[string]any{"limit": 2, "before": payments[1]})
	callToolError(t, h.session, "history", map[string]any{"stack": "payments", "before": nobodysID})
	if got := changed(before, snapshot(t, root)); len(got) != 0 {
		t.Fatalf("history changed files in the stack root: %v", got)
	}
}
