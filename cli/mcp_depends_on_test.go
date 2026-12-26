package cli

import (
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-362. A depends_on on a resource that was there already is recorded, and
// a plan whose source has changed since it was made is refused.

// needsA is b with an explicit depends_on on a.
func needsA(op string, config obj) obj {
	b := vault(op, config)
	b["depends_on"] = []any{"payments.fake_vault.a"}
	return b
}

// dependsInTwoChanges has b with a depends_on on a, which was there already.
func dependsInTwoChanges(t *testing.T) (h *changeHarness, created string) {
	t.Helper()
	h = referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	return h, vaultApplied(t, h, change("b", needsA("create", nil)))
}

func TestPlanDestroy_DependsOnOneThatWasThere(t *testing.T) {
	h, _ := dependsInTwoChanges(t)
	saysAll(t, "only the first", planError(t, h, destroyed("a")), []string{
		"payments.fake_vault.a is still referenced by payments.fake_vault.b",
		"as with a depends_on",
		"If payments.fake_vault.b does not need it any more, name it as a modify in the same change, with the config it has",
	})
	seen := 0
	did(t, &seen)
	// That a waits for b has to be in the plan: without it the order is chance.
	saysAll(t, "the page", h.plan(t, destroyed("a", "b")).Render, []string{"- destroy payments.fake_vault.a\n", `depends_on[0] = "payments.fake_vault.b"`})
	vaultApplied(t, h, destroyed("a", "b"))
	if got := did(t, &seen); !slices.Equal(got, []string{"destroy vault-b", "destroy vault-a"}) {
		t.Errorf("%v", got)
	}
}

// TestApply_SourceChangedSince: b takes a value from a, and a changes after
// that was approved and before it is applied.
func TestApply_SourceChangedSince(t *testing.T) {
	const b, a = "payments.fake_vault.b", "payments.fake_vault.a"
	for name, c := range map[string]struct {
		since obj
		says  string
	}{
		"another value": {change("a", vaultAs("a", "modify", obj{"zone": "z2"})), "has changed that"},
		"destroyed":     {destroyed("a"), "has destroyed " + a},
	} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
			hash := h.planApproved(t, change("b", vault("create", obj{"note": from("a.zone")})))
			by := vaultApplied(t, h, c.since)
			saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash}),
				[]string{b + ": note comes from " + a + ".zone, and proposal " + by + " " + c.says + " since"})
			if inAPIAs(t, "b") != nil {
				t.Error("b was created")
			}
		})
	}
}

// TestPlan_SaysWhatItDependsOn: under a create and a modify, and not as
// something that the change waits for.
func TestPlan_SaysWhatItDependsOn(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	says := "    It depends on payments.fake_vault.a, which is there already.\n"
	p := h.plan(t, change("b", needsA("create", nil)))
	saysAll(t, "a create", p.Render, []string{"+ create payments.fake_vault.b\n" + says})
	if strings.Contains(p.Render, "depends_on[") {
		t.Errorf("%s", p.Render)
	}
	vaultApplied(t, h, change("b", vault("create", nil)))
	h.plan(t, destroyed("a")) // nothing needs it yet
	saysAll(t, "a modify", h.plan(t, change("b", needsA("modify", obj{"note": "n"}))).Render, []string{"~ modify payments.fake_vault.b\n" + says})
	vaultApplied(t, h, change("b", needsA("modify", obj{"note": "n"})))
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"still referenced by payments.fake_vault.b"})
}

// TestPlanDestroy_DependsOnEnds: as one in a single change does. A later change
// to something else does not end it, and a modify in the change that destroys
// the other one does.
func TestPlanDestroy_DependsOnEnds(t *testing.T) {
	h, _ := dependsInTwoChanges(t)
	vaultApplied(t, h, change("something else", vault("modify", obj{"note": "n"})))
	planError(t, h, destroyed("a"))
	seen := 0
	did(t, &seen)
	vaultApplied(t, h, withDestroys(change("let go", vault("modify", obj{"note": "m"})), "a"))
	if got := did(t, &seen); !slices.Equal(got, []string{"modify vault-b", "destroy vault-a"}) {
		t.Errorf("%v", got)
	}
	// Another a is not the one that b needed.
	vaultApplied(t, h, change("a again", vaultAs("a", "create", nil)))
	vaultApplied(t, h, destroyed("a"))
}

// TestPlanRestore_DependsOn: a restore creates b again after a, or records that
// it needs the a that is still there.
func TestPlanRestore_DependsOn(t *testing.T) {
	t.Run("both are gone", func(t *testing.T) {
		h, created := dependsInTwoChanges(t)
		vaultApplied(t, h, destroyed("a", "b"))
		seen := 0
		did(t, &seen)
		p := h.restored(t, created)
		saysAll(t, "the page", p.Render, []string{`depends_on[0] = "payments.fake_vault.a"`})
		if got := did(t, &seen); !slices.Equal(got, []string{"create vault-a", "create vault-b"}) {
			t.Errorf("%v", got)
		}
		planError(t, h, destroyed("a"))
	})
	t.Run("one is", func(t *testing.T) {
		h, created := dependsInTwoChanges(t)
		vaultApplied(t, h, destroyed("b"))
		withConfigSearchDir(t, h.root)
		sameByCLI(t, h, created)
		p := h.restored(t, created)
		saysAll(t, "the page", p.Render, []string{"It depends on payments.fake_vault.a, which is there already."})
		planError(t, h, destroyed("a"))
	})
	t.Run("the other was created again since", func(t *testing.T) {
		h, _ := dependsInTwoChanges(t)
		goneBefore(t, h, "a")
		again := vaultApplied(t, h, change("a again", vaultAs("a", "create", nil)))
		vaultApplied(t, h, destroyed("b"))
		if p := h.planRestore(t, again); strings.Contains(p.Render, "It depends on") {
			t.Errorf("b did not need this a:\n%s", p.Render)
		}
	})
}

// TestApply_SourceStaysTheSame: what else happens to a does not matter.
func TestApply_SourceStaysTheSame(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
	b := vault("create", obj{"note": from("a.zone"), "tags": obj{"k": from("a.id")}})
	hash := h.planApproved(t, change("b", b))
	vaultApplied(t, h, change("a", vaultAs("a", "modify", obj{"zone": "z1", "note": "n"})))
	if out := h.apply(t, hash); out.Outcome != outcomeApplied {
		t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

// TestPlan_SourceChangedBeforeApproval: at approval too, whichever of the two
// was approved first.
func TestPlan_SourceChangedBeforeApproval(t *testing.T) {
	for name, approved := range map[string]bool{"approved before": true, "approved after": false} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
			other := change("a", vaultAs("a", "modify", obj{"zone": "z2"}))
			var by string
			if approved {
				by = h.planApproved(t, other)
			}
			p := h.plan(t, change("b", vault("create", obj{"note": from("a.zone")})))
			if !approved {
				by = h.planApproved(t, other)
			}
			if out := h.apply(t, by); out.Outcome != outcomeApplied {
				t.Fatalf("%+v", out)
			}
			_, body := getPage(t, p.ApprovalURL)
			if strings.Contains(body, `name="token"`) {
				t.Error("the page still offers to approve it")
			}
			saysAll(t, "the page", html.UnescapeString(body), []string{"payments.fake_vault.b: note comes from payments.fake_vault.a.zone, and proposal " + by + " has changed that since"})
		})
	}
}

// TestApply_SourceChangedByHand: the ledger has recorded what somebody did.
func TestApply_SourceChangedByHand(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("b", vault("create", obj{"note": "n1"})))
	hash := h.planApproved(t, change("a", vaultAs("a", "create", obj{"note": from("b.note")})))
	setInAPI(t, "note", "by hand")
	var keep planJSON
	callToolJSON(t, h.session, "plan", obj{"stack": "payments", "summary": "keep it", "reconcile": obj{"address": "payments.fake_vault.b", "action": "keep"}}, &keep)
	h.approveAll(t, keep)
	saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash}),
		[]string{"payments.fake_vault.a: note comes from payments.fake_vault.b.note, and proposal " + keep.ProposalHash + " has changed that since"})
}

// TestApply_DependsOnDestroyedSince: b would need something that is not there.
func TestApply_DependsOnDestroyedSince(t *testing.T) {
	const a = "payments.fake_vault.a"
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	hash := h.planApproved(t, change("b", needsA("create", nil)))
	by := vaultApplied(t, h, destroyed("a"))
	apply := func() string {
		return callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash})
	}
	saysAll(t, "destroyed", apply(), []string{"payments.fake_vault.b: it depends on " + a + ", and proposal " + by + " has destroyed " + a + " since"})
	by = vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	saysAll(t, "created again", apply(), []string{"it depends on " + a + ", and " + a + " was destroyed since, and proposal " + by + " has created another one there"})
}

// TestApply_InterruptedCanFinish: a was created and b not modified, because the
// API did not know c, which it refers to too. What this change did itself is no reason not to go on. What another
// one has done to a since is, if b takes that.
func TestApply_InterruptedCanFinish(t *testing.T) {
	const a = "payments.fake_vault.a"
	for name, c := range map[string]struct {
		b     obj
		since obj
		says  string // "" if it can finish
	}{
		"nothing else":            {b: vault("modify", obj{"zone": "c", "note": from("a.id"), "tags": obj{"k": from("a.zone"), "l": from("a.note")}})},
		"another attribute":       {b: vault("modify", obj{"zone": "c", "note": from("a.id")}), since: change("a", vaultAs("a", "modify", obj{"note": "n2", "zone": "z1"}))},
		"a value that was known":  {b: vault("modify", obj{"zone": "c", "note": from("a.note")}), since: change("a", vaultAs("a", "modify", obj{"note": "n2", "zone": "z1"})), says: "note comes from " + a + ".note, and proposal BY has changed that since"},
		"one that was not":        {b: vault("modify", obj{"zone": "c", "note": from("a.zone")}), since: change("a", vaultAs("a", "modify", obj{"note": "n1", "zone": "z2"})), says: "note comes from " + a + ".zone, and proposal BY has changed that since"},
		"destroyed":               {b: vault("modify", obj{"zone": "c", "note": from("a.id")}), since: destroyed("a"), says: "note comes from " + a + ".id, and proposal BY has destroyed " + a + " since"},
		"destroyed, a depends_on": {b: needsA("modify", obj{"zone": "c"}), since: destroyed("a"), says: "it depends on " + a + ", and proposal BY has destroyed " + a + " since"},
	} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			vaultApplied(t, h, change("b and c", vault("create", nil), vaultAs("c", "create", nil)))
			c.b["config"].(obj)["zone"] = idOf(t, "c")
			hash := h.planApproved(t, change("both", vaultAs("a", "create", obj{"note": "n1", "zone": "z1"}), c.b))
			file := filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-c.json")
			if err := os.Rename(file, file+".hidden"); err != nil {
				t.Fatal(err)
			}
			if out := h.apply(t, hash); out.Outcome != "partially_applied" || inAPIAs(t, "a") == nil {
				t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			if err := os.Rename(file+".hidden", file); err != nil {
				t.Fatal(err)
			}
			by := ""
			if c.since != nil {
				by = vaultApplied(t, h, c.since)
			}
			if c.says != "" {
				saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash}), []string{"payments.fake_vault.b: " + strings.Replace(c.says, "BY", by, 1)})
				return
			}
			if out := h.apply(t, hash); out.Outcome != outcomeApplied {
				t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
		})
	}
}

// TestApply_InterruptedAfterItWasTaken: b has its value from a and needs d, and
// only the modify of e is left. What has become of a and d since is no reason
// not to finish that.
func TestApply_InterruptedAfterItWasTaken(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("all", vaultAs("a", "create", obj{"zone": "z1"}), vault("create", nil),
		vaultAs("c", "create", nil), vaultAs("d", "create", nil), vaultAs("e", "create", nil)))
	b := vault("modify", obj{"note": from("a.zone")})
	b["depends_on"] = []any{"payments.fake_vault.d"}
	hash := h.planApproved(t, change("b and e", b, vaultAs("e", "modify", obj{"zone": idOf(t, "c")})))
	file := filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-c.json")
	if err := os.Rename(file, file+".hidden"); err != nil {
		t.Fatal(err)
	}
	if out := h.apply(t, hash); out.Outcome != "partially_applied" || inAPIAs(t, "b")["note"] != "z1" {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	if err := os.Rename(file+".hidden", file); err != nil {
		t.Fatal(err)
	}
	vaultApplied(t, h, change("a", vaultAs("a", "modify", obj{"zone": "z2"})))
	vaultApplied(t, h, withDestroys(change("let go of d", vault("modify", obj{"note": "own"})), "d"))
	if out := h.apply(t, hash); out.Outcome != outcomeApplied {
		t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

// TestApply_NobodyKnowsAboutTheSource: the provider gave no answer, so a may be
// gone, or have another value.
func TestApply_NobodyKnowsAboutTheSource(t *testing.T) {
	for name, c := range map[string]struct {
		since obj
		says  string // "" if it does not matter
	}{
		"destroy":           {destroyed("a"), "may have destroyed payments.fake_vault.a since"},
		"modify":            {change("a", vaultAs("a", "modify", obj{"zone": "z2"})), "may have changed that since"},
		"another attribute": {change("a", vaultAs("a", "modify", obj{"zone": "z1", "note": "n"})), ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
			hash := h.planApproved(t, change("b", vault("create", obj{"note": from("a.zone")})))
			by := h.planApproved(t, c.since)
			l := core.Open(h.root)
			rec, err := l.BeginApply(by)
			if err != nil {
				t.Fatal(err)
			}
			rec.Resources = append(rec.Resources, &core.ResourceApply{Address: core.Address{Stack: "payments", Type: "fake_vault", Name: "a"},
				Transitions: []core.Transition{{State: core.ResourceInFlight, At: "2026-12-26T00:00:00Z"}, {State: core.ResourceStillUnknown, At: "2026-12-26T00:01:00Z"}}})
			if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "partially_applied", StartedAt: "2026-12-26T00:00:00Z", FinishedAt: "2026-12-26T00:01:00Z"}); err != nil {
				t.Fatal(err)
			}
			if c.says == "" {
				if out := h.apply(t, hash); out.Outcome != outcomeApplied {
					t.Errorf("%+v", out)
				}
				return
			}
			saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash}), []string{"proposal " + by + " " + c.says})
		})
	}
}
