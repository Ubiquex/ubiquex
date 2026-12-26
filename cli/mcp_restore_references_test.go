package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-358. A resource that a restore creates again gets a new id, so what
// referred to the old one has to be given the new one. The provider here gives
// out each id once, and refuses a value that is one of a resource that is gone.

// referenceStack is a vaultStack whose API checks references.
func referenceStack(t *testing.T) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_REFERENCES", "1")
	return h
}

// from is a reference to an attribute of another resource, "a.id".
func from(attr string) obj { return obj{"$ref": obj{"to": "payments.fake_vault." + attr}} }

func idOf(t *testing.T, name string) string {
	t.Helper()
	id, _ := inAPIAs(t, name)["id"].(string)
	if id == "" {
		t.Fatalf("%s is not there", name)
	}
	return id
}

// did is what the API did since the last call with the same seen.
func did(t *testing.T, seen *int) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "applies.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Split(strings.TrimSpace(string(raw)), "\n")
	out := all[*seen:]
	*seen = len(all)
	return out
}

// TestPlanRestore_ReferencesInOneChange: both are gone, one had the other's
// id, and the change that created them says so.
func TestPlanRestore_ReferencesInOneChange(t *testing.T) {
	h := referenceStack(t)
	created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.id")})))
	was := idOf(t, "a")
	vaultApplied(t, h, destroyed("a", "b"))
	seen := 0
	did(t, &seen)
	withConfigSearchDir(t, h.root)
	sameByCLI(t, h, created)
	p := h.restored(t, created)
	saysAll(t, "the page", p.Render, []string{`config.note = {"$computed":{"from":"payments.fake_vault.a.id"}}`, `depends_on[0] = "payments.fake_vault.a"`})
	if strings.Contains(p.Render, was) {
		t.Errorf("the page has the old id:\n%s", p.Render)
	}
	if got := inAPIAs(t, "b")["note"]; got != idOf(t, "a") || got == was {
		t.Errorf("b has %v, and a is %s and was %s", got, idOf(t, "a"), was)
	}
	if got := did(t, &seen); !slices.Equal(got, []string{"create vault-a", "create vault-b"}) {
		t.Errorf("%v", got)
	}
}

// goneBefore records that name is gone, although something still refers to it,
// as an ubx before UBI-361 did if the last change of that did not name it.
func goneBefore(t *testing.T, h *changeHarness, name string) {
	t.Helper()
	removeInAPI(t, name)
	l := core.Open(h.root)
	addr := core.Address{Stack: "payments", Type: "fake_vault", Name: name}
	state, _, err := l.FoldState(addr)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := core.ObservedHash(state)
	if err != nil {
		t.Fatal(err)
	}
	lookup, _, err := l.LastLookup(addr)
	if err != nil {
		t.Fatal(err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p, err := core.Accept(l, &core.Proposal{
		SchemaVersion: core.SchemaVersion, Stack: "payments", Parent: head, Kind: core.KindChange, Status: core.StatusDraft, Intent: core.Intent{Summary: "it is gone"},
		Delta: core.Delta{Destroys: []core.DestroyEntry{{Address: addr, State: state, Provider: &core.ProviderRef{}}}},
		Resolution: core.Resolution{ResolvedAt: "2026-12-26T00:00:00Z", Inputs: []core.ResolutionInput{{Kind: "destroy_target", Resource: addr.String(), ObservedHash: hash, Lookup: lookup},
			{Kind: "cross_stack_orphan_check", Resource: addr.String(), Status: "not_performed"}}},
		CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage(`0`)}, BlastRadius: core.BlastRadius{Destroys: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := h.apply(t, p.ID); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

// goneOutside records that name is gone, which somebody deleted by hand.
func goneOutside(t *testing.T, h *changeHarness, name string) {
	t.Helper()
	removeInAPI(t, name)
	var p planJSON
	callToolJSON(t, h.session, "plan", obj{"stack": "payments", "summary": "it is gone", "reconcile": obj{"address": "payments.fake_vault." + name, "action": "keep"}}, &p)
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

// TestPlanRestore_ReferencesEverywhere: in an object, in a list and in a
// string of JSON, and through an earlier restore. What else is in the string
// stays.
func TestPlanRestore_ReferencesEverywhere(t *testing.T) {
	h := referenceStack(t)
	policy := `{"Allow":{"$ref":{"to":"payments.fake_vault.a.id"}},"Version":"2012"}`
	created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil),
		vault("create", obj{"note": policy, "tags": obj{"a.b": from("a.id")}, "many": []any{obj{"label": "x"}, obj{"label": from("a.id")}}})))
	check := func(when string) {
		t.Helper()
		b, id := inAPIAs(t, "b"), idOf(t, "a")
		many := b["many"].([]any)
		if b["note"] != `{"Allow":"`+id+`","Version":"2012"}` || b["tags"].(map[string]any)["a.b"] != id || many[1].(map[string]any)["label"] != id || many[0].(map[string]any)["label"] != "x" {
			t.Errorf("%s: a is %s and b is %v", when, id, b)
		}
	}
	check("created")
	vaultApplied(t, h, destroyed("a", "b"))
	again := h.restored(t, created).ProposalHash
	check("restored")
	if p := callTool(t, h.session, "plan", restoreArgs(created)); !strings.Contains(toolTextContent(t, p), "nothing_to_plan") {
		t.Errorf("it is as it was, but for the ids: %s", toolTextContent(t, p))
	}
	vaultApplied(t, h, destroyed("a", "b"))
	h.restored(t, again)
	check("the restore restored")
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
}

// TestPlanRestore_StillThere: b had a's id, and has another value now. a is
// created again, and b, which was there all along, is given its new id.
func TestPlanRestore_StillThere(t *testing.T) {
	for name, repoint := range map[string]bool{"given another value": true, "it still has the old id": false} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.id"), "zone": "z"})))
			if repoint {
				vaultApplied(t, h, change("off a", vault("modify", obj{"note": "none", "zone": "z"})))
				vaultApplied(t, h, destroyed("a"))
			} else {
				goneBefore(t, h, "a")
			}
			seen := 0
			did(t, &seen)
			p := h.restored(t, created)
			if radius(p) != [3]int64{1, 1, 0} || !strings.Contains(p.Render, `after   {"$computed":{"from":"payments.fake_vault.a.id"}}`) {
				t.Errorf("%s", p.Render)
			}
			if got := inAPIAs(t, "b")["note"]; got != idOf(t, "a") {
				t.Errorf("b has %v, and a is %s", got, idOf(t, "a"))
			}
			if got := did(t, &seen); !slices.Equal(got, []string{"create vault-a", "modify vault-b"}) {
				t.Errorf("%v", got)
			}
			// The ledger has the id too, so b can be changed again.
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("after the restore, scan says %+v", got)
			}
			vaultApplied(t, h, change("again", vault("modify", obj{"note": "none", "zone": "z"})))
		})
	}
}

// TestApply_ReferenceInAModify: a change creates a and gives its id to b, which
// is there already. The ledger has the id for b, and not the marker that the
// change had in its place, so b does not look changed by hand.
func TestApply_ReferenceInAModify(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("b", vault("create", nil)))
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil), vault("modify", obj{"note": from("a.id"), "tags": obj{"k": from("a.id")}})))
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%s: %+v", got.Status, got.Diff)
	}
	p := h.plan(t, change("b", vault("modify", obj{"note": "none", "tags": obj{"k": from("a.id")}})))
	if !strings.Contains(p.Render, `before  "`+idOf(t, "a")+`"`) || strings.Contains(p.Render, "$computed") {
		t.Errorf("%s", p.Render)
	}
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord.Resources[0].Errors)
	}
}

// TestPlanRestore_CreatedAgainSince: a is there, but is not the one that b
// referred to then.
func TestPlanRestore_CreatedAgainSince(t *testing.T) {
	h := referenceStack(t)
	created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.id")})))
	vaultApplied(t, h, destroyed("a", "b"))
	vaultApplied(t, h, change("a again", vaultAs("a", "create", obj{"note": "changed"})))
	p := h.restored(t, created)
	// a is modified, which can't change its id, so there is nothing to wait for.
	if got := inAPIAs(t, "b")["note"]; got != idOf(t, "a") || !strings.Contains(p.Render, `config.note = "`+idOf(t, "a")+`"`) || radius(p) != [3]int64{1, 1, 0} {
		t.Errorf("b has %v:\n%s", got, p.Render)
	}
}

// TestPlanRestore_OldValues: nothing in the ledger says that b's note came
// from a, because somebody typed a's id. An ubx before UBI-361 made the same
// plan for a $ref to a, which was there already. The old id is sent, or stays,
// and the page and next name both.
func TestPlanRestore_OldValues(t *testing.T) {
	const why = "The ledger does not say where these values came from"
	both := func(t *testing.T) (h *changeHarness, to string) {
		h = referenceStack(t)
		vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
		return h, vaultApplied(t, h, change("b", vault("create", obj{"note": idOf(t, "a"), "tags": obj{"k": "unrelated"}})))
	}
	t.Run("sent", func(t *testing.T) {
		h, to := both(t)
		was := idOf(t, "a")
		vaultApplied(t, h, destroyed("b"))
		vaultApplied(t, h, destroyed("a"))
		p := h.planRestore(t, to)
		says := vaultAddr + ": note: the old value is sent, which payments.fake_vault.a had as its id"
		saysAll(t, "the page", p.Render, []string{why, says, `config.note = "` + was + `"`})
		saysAll(t, "next", p.Next, []string{why, says, "Tell the human before they approve"})
		if strings.Count(p.Render, "the old value") != 1 {
			t.Errorf("%s", p.Render)
		}
		withConfigSearchDir(t, h.root)
		saysAll(t, "ubx restore", ubx(t, "restore", to, "--ledger-dir", h.root), []string{"warning: " + why, says})
	})
	t.Run("kept", func(t *testing.T) {
		h, to := both(t)
		goneOutside(t, h, "a")
		p := h.planRestore(t, to)
		says := vaultAddr + ": note: it still has the old value, which payments.fake_vault.a had as its id"
		saysAll(t, "the page", p.Render, []string{why, says})
		saysAll(t, "next", p.Next, []string{why, says})
		if radius(p) != [3]int64{1, 0, 0} {
			t.Errorf("%s", p.Render)
		}
		h.approveAll(t, p)
		h.apply(t, p.ProposalHash)
		// a is another one now, and nothing else is left to restore.
		saysAll(t, "with nothing to do", toolTextContent(t, callTool(t, h.session, "plan", restoreArgs(to))), []string{`"nothing_to_plan":true`, says})
	})
	t.Run("nothing to say", func(t *testing.T) {
		h, to := both(t)
		vaultApplied(t, h, change("b", vault("modify", obj{"note": "none"})))
		p := h.planRestore(t, to)
		if strings.Contains(p.Render+p.Next, why) || !strings.Contains(p.Render, `after   "`+idOf(t, "a")+`"`) {
			t.Errorf("a is the one it was:\n%s", p.Render)
		}
	})
}

// TestPlanRestore_Order: what is destroyed goes before what is created, which
// can have its name, and after what refers to it.
func TestPlanRestore_Order(t *testing.T) {
	t.Run("the same name", func(t *testing.T) {
		h := referenceStack(t)
		named := func(address string) obj {
			return obj{"type": "fake_vault", "name": address, "op": "create", "config": obj{"name": "shared"}}
		}
		created := vaultApplied(t, h, change("a", named("a")))
		vaultApplied(t, h, destroyed("a"))
		later := vaultApplied(t, h, change("z", named("z")))
		seen := 0
		did(t, &seen)
		p := h.restored(t, created)
		saysAll(t, "the page", p.Render, []string{`depends_on[0] = "payments.fake_vault.z"`, "waits until that is gone, because the two can have the same name"})
		if got := did(t, &seen); !slices.Equal(got, []string{"destroy shared", "create shared"}) {
			t.Errorf("%v", got)
		}
		// a waited for z, and does not refer to it.
		h.restored(t, later)
		vaultApplied(t, h, change("a too", vaultAs("a", "create", nil)))
		vaultApplied(t, h, destroyed("z"))
	})
	t.Run("a name that is not free yet", func(t *testing.T) {
		h := referenceStack(t)
		created := vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
		vaultApplied(t, h, change("z", vaultAs("z", "create", nil)))
		vaultApplied(t, h, change("y", vaultAs("y", "create", obj{"note": from("z.name")})))
		vaultApplied(t, h, destroyed("a"))
		h.restored(t, created)
		if inAPIAs(t, "z") != nil || inAPIAs(t, "y") != nil || inAPIAs(t, "a") == nil {
			t.Error("it is not as it was")
		}
	})
	t.Run("two that refer to each other", func(t *testing.T) {
		h := referenceStack(t)
		empty := vaultApplied(t, h, change("c", vaultAs("c", "create", nil)))
		vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.id")})))
		// This takes the depends_on of b away, and not the reference.
		vaultApplied(t, h, change("b", vault("modify", obj{"note": idOf(t, "a"), "tags": obj{"k": "v"}})))
		seen := 0
		did(t, &seen)
		h.restored(t, empty)
		if got := did(t, &seen); !slices.Equal(got, []string{"destroy vault-b", "destroy vault-a"}) {
			t.Errorf("%v", got)
		}
	})
	t.Run("an order that no attribute shows", func(t *testing.T) {
		h := referenceStack(t)
		waits := vaultAs("a", "create", nil)
		waits["depends_on"] = []any{"payments.fake_vault.z"}
		created := vaultApplied(t, h, change("both", waits, vaultAs("z", "create", nil)))
		vaultApplied(t, h, destroyed("a", "z"))
		seen := 0
		did(t, &seen)
		h.restored(t, created)
		if got := did(t, &seen); !slices.Equal(got, []string{"create vault-z", "create vault-a"}) {
			t.Errorf("%v", got)
		}
	})
}

// TestPlanRestore_CycleIsRefused: a and b had each other's id, which took two
// changes to make. One restore can't create both.
func TestPlanRestore_CycleIsRefused(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	vaultApplied(t, h, change("b", vaultAs("a", "modify", obj{"note": "x"}), vault("create", obj{"note": from("a.id")})))
	cycle := vaultApplied(t, h, change("each other", vaultAs("a", "modify", obj{"note": from("b.id")}), vault("modify", obj{"note": idOf(t, "a"), "tags": obj{"k": "v"}})))
	vaultApplied(t, h, change("apart", vaultAs("a", "modify", obj{"note": "x"})))
	vaultApplied(t, h, destroyed("b"))
	vaultApplied(t, h, destroyed("a"))
	saysAll(t, "the refusal", h.restoreError(t, cycle), []string{"payments.fake_vault.a", "payments.fake_vault.b", " -> ", "no order works", "in a change of its own"})
	// What it says to do works.
	vaultApplied(t, h, change("a first", vaultAs("a", "create", nil)))
	h.restored(t, cycle)
	if inAPIAs(t, "a")["note"] != idOf(t, "b") || inAPIAs(t, "b")["note"] != idOf(t, "a") {
		t.Errorf("a is %v and b is %v", inAPIAs(t, "a"), inAPIAs(t, "b"))
	}
}

// TestPlanRestore_LiveOneSetSince: a is there all along, and its zone, which
// the API made and b has too, is another one since. b gets what a gets.
func TestPlanRestore_LiveOneSetSince(t *testing.T) {
	for name, gone := range map[string]bool{"b is gone": true, "b is there": false} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			t.Setenv("FAKEPROVIDER_ZONE", "one")
			created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.zone"), "tags": obj{"a": from("a.id")}})))
			vaultApplied(t, h, change("zone", vaultAs("a", "modify", obj{"zone": "two"}), vault("modify", obj{"note": "none", "tags": obj{"a": "none"}})))
			if gone {
				vaultApplied(t, h, destroyed("b"))
			}
			p := h.restored(t, created)
			a, b := inAPIAs(t, "a"), inAPIAs(t, "b")
			if a["zone"] != "one" || b["note"] != "one" || b["tags"].(map[string]any)["a"] != a["id"] || strings.Contains(p.Render, "$computed") {
				t.Errorf("a has zone %v and b has %v, %v:\n%s", a["zone"], b["note"], b["tags"], p.Render)
			}
		})
	}
}
