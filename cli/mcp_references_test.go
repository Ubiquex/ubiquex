package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-361. A change records where a value came from if it is of a resource
// that an earlier change created, so that destroys go in the right order, none
// leaves something referring to nothing, and a restore knows it.

// inTwoChanges has b with a's id, which was there already when b was planned.
func inTwoChanges(t *testing.T) (h *changeHarness, created string) {
	t.Helper()
	h = referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	return h, vaultApplied(t, h, change("b", vault("create", obj{"note": from("a.id")})))
}

func TestPlanDestroy_BothInOrder(t *testing.T) {
	h, _ := inTwoChanges(t)
	seen := 0
	did(t, &seen)
	vaultApplied(t, h, destroyed("a", "b"))
	if got := did(t, &seen); !slices.Equal(got, []string{"destroy vault-b", "destroy vault-a"}) {
		t.Errorf("%v", got)
	}
}

func TestPlanDestroy_OnlyTheFirstIsRefused(t *testing.T) {
	h, _ := inTwoChanges(t)
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.a is still referenced by payments.fake_vault.b (note)"})
}

func TestPlanRestore_ReferenceToAnEarlierChange(t *testing.T) {
	h, created := inTwoChanges(t)
	was := idOf(t, "a")
	vaultApplied(t, h, destroyed("b"))
	vaultApplied(t, h, destroyed("a"))
	h.restored(t, created)
	if got := inAPIAs(t, "b")["note"]; got != idOf(t, "a") || got == was {
		t.Errorf("b has %v, and a is %s and was %s", got, idOf(t, "a"), was)
	}
}

// planError is what plan refuses change with, and it leaves nothing on disk.
func planError(t *testing.T, h *changeHarness, change obj) string {
	t.Helper()
	before := snapshot(t, h.root)
	msg := callToolError(t, h.session, "plan", planArgs("payments", change))
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused plan left something on disk: %v", got)
	}
	return msg
}

// withDestroys is change with names destroyed too.
func withDestroys(c obj, names ...string) obj {
	c["destroys"] = destroyed(names...)["destroys"]
	return c
}

// TestPlan_SaysWhereAValueCameFrom: next to the value, wherever it is, and
// also if the change leaves it as it is. One that somebody typed has nothing.
func TestPlan_SaysWhereAValueCameFrom(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
	id := idOf(t, "a")
	created := change("b", vault("create", obj{
		"note": from("a.id"), "zone": id,
		"tags":  obj{"k": from("a.id"), "x.y": from("a.zone"), "policy": `{"to":{"$ref":{"to":"payments.fake_vault.a.id"}},"n":1}`},
		"hosts": []any{obj{"label": "one"}, obj{"label": from("a.id")}},
	}))
	p := h.plan(t, created)
	source := "  (from payments.fake_vault.a.id)"
	saysAll(t, "the page", p.Render, []string{
		`config.note = "` + id + `"` + source + "\n",
		`config.zone = "` + id + `"` + "\n",
		`config.tags.k = "` + id + `"` + source + "\n",
		`config.tags["x.y"] = "z1"  (from payments.fake_vault.a.zone)` + "\n",
		`config.hosts[0].label = "one"` + "\n",
		`config.hosts[1].label = "` + id + `"` + source + "\n",
		"        to in it is from payments.fake_vault.a.id\n",
	})
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	p = h.plan(t, change("b again", vault("modify", obj{"note": from("a.id"), "tags": obj{"k": from("a.zone")}, "skip_snapshot": true})))
	saysAll(t, "the page of a modify", p.Render, []string{
		"tags.k\n      before  \"" + id + "\"\n      after   \"z1\"  (from payments.fake_vault.a.zone)\n",
		"    note\n      stays as it is  (from payments.fake_vault.a.id)\n",
	})
}

// TestPlanDestroy_AttributesThatStillRefer: a reference holds until something
// changes the attribute, and not until something else about the resource does.
func TestPlanDestroy_AttributesThatStillRefer(t *testing.T) {
	h, _ := inTwoChanges(t)
	id := idOf(t, "a")
	vaultApplied(t, h, change("something else", vault("modify", obj{"note": id, "skip_snapshot": true})))
	refused := []string{"payments.fake_vault.a is still referenced by payments.fake_vault.b (note)"}
	saysAll(t, "after another change", planError(t, h, destroyed("a")), refused)
	saysAll(t, "with a modify that keeps it", planError(t, h, withDestroys(change("both", vault("modify", obj{"note": id, "zone": "z"})), "a")),
		[]string{"payments.fake_vault.a is still referenced by payments.fake_vault.b at note, which this change modifies and leaves as it is there"})

	// The same change can let go of it.
	seen := 0
	did(t, &seen)
	vaultApplied(t, h, withDestroys(change("both", vault("modify", obj{"note": "nothing", "zone": "z"})), "a"))
	if got := did(t, &seen); !slices.Equal(got, []string{"modify vault-b", "destroy vault-a"}) {
		t.Errorf("%v", got)
	}
}

// TestPlanDestroy_AfterItLetGo: what no attribute refers to any more is not
// orphaned, and nothing has to go first.
func TestPlanDestroy_AfterItLetGo(t *testing.T) {
	for name, note := range map[string]any{"changed": "other", "taken away": nil} {
		t.Run(name, func(t *testing.T) {
			h, _ := inTwoChanges(t)
			config := obj{}
			if note != nil {
				config["note"] = note
			}
			p := h.planApproved(t, change("let go", vault("modify", config)))
			planError(t, h, destroyed("a")) // for as long as that is not applied
			if out := h.apply(t, p); out.Outcome != outcomeApplied {
				t.Fatalf("%+v", out)
			}
			vaultApplied(t, h, destroyed("a"))
		})
	}
}

// TestPlanDestroy_HandChanges: a value that somebody changed outside ubx and
// that was kept is not the reference any more.
func TestPlanDestroy_HandChanges(t *testing.T) {
	h, _ := inTwoChanges(t)
	setInAPI(t, "note", "by hand")
	var out planJSON
	callToolJSON(t, h.session, "plan", obj{"stack": "payments", "summary": "keep it", "reconcile": obj{"address": "payments.fake_vault.b", "action": "keep"}}, &out)
	h.approveAll(t, out)
	vaultApplied(t, h, destroyed("a"))
}

// TestPlan_NoReferenceIsGuessed: b has a's id because somebody typed it.
func TestPlan_NoReferenceIsGuessed(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	p := h.plan(t, change("b", vault("create", obj{"note": idOf(t, "a")})))
	h.approveAll(t, p)
	h.apply(t, p.ProposalHash)
	if strings.Contains(p.Render, "(from ") {
		t.Errorf("%s", p.Render)
	}
	h.plan(t, destroyed("a")) // as before, it is not refused
}

// TestPlanDestroy_InOneChange: a value of the same change that is known when it
// is planned holds for as long as the attribute has it, like any other.
func TestPlanDestroy_InOneChange(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("both", vaultAs("a", "create", obj{"note": "n"}), vault("create", obj{"note": from("a.note")})))
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (note)"})
	vaultApplied(t, h, change("b", vault("modify", obj{"note": "own"})))
	vaultApplied(t, h, destroyed("a"))
}

// TestPlanDestroy_DependsOnAlone: a depends_on that no attribute explains holds
// for as long as both are there, and a modify in the same change ends it.
func TestPlanDestroy_DependsOnAlone(t *testing.T) {
	h := referenceStack(t)
	b := vault("create", nil)
	b["depends_on"] = []any{"payments.fake_vault.a"}
	vaultApplied(t, h, change("both", vaultAs("a", "create", nil), b))
	vaultApplied(t, h, change("something else", vault("modify", obj{"skip_snapshot": true})))
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{
		"payments.fake_vault.a is still referenced by payments.fake_vault.b, which this proposal does not also destroy or update",
		"The ledger says that it needs that one, and not for which attribute, as with a depends_on",
		"If payments.fake_vault.b does not need it any more, name it as a modify in the same change, with the config it has",
	})
	seen := 0
	did(t, &seen)
	vaultApplied(t, h, withDestroys(change("let go", vault("modify", obj{"skip_snapshot": true})), "a"))
	if got := did(t, &seen); got[len(got)-1] != "destroy vault-a" {
		t.Errorf("%v", got)
	}
}

// TestPlanDestroy_CreatedAgain: what referred to a before it was destroyed and
// created again does not need the new one.
func TestPlanDestroy_CreatedAgain(t *testing.T) {
	h, _ := inTwoChanges(t)
	goneBefore(t, h, "a")
	vaultApplied(t, h, change("a again", vaultAs("a", "create", nil)))
	vaultApplied(t, h, destroyed("a"))
}

// TestPlanDestroy_Cycle: each refers to the other, so neither can go first.
func TestPlanDestroy_Cycle(t *testing.T) {
	h, _ := inTwoChanges(t)
	vaultApplied(t, h, change("a too", vaultAs("a", "modify", obj{"note": from("b.id")})))
	saysAll(t, "the refusal", planError(t, h, destroyed("a", "b")), []string{
		"payments.fake_vault.a", "payments.fake_vault.b", "Change one of them first, in a change of its own",
	})
	vaultApplied(t, h, change("a lets go", vaultAs("a", "modify", nil)))
	vaultApplied(t, h, destroyed("a", "b"))
}

// TestPlanDestroy_NeededSince: something has come to refer to a after the
// destroy was planned, and after it was approved.
func TestPlanDestroy_NeededSince(t *testing.T) {
	for _, approved := range []bool{false, true} {
		h := referenceStack(t)
		vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
		var waiting planJSON
		var hash string
		if approved {
			hash = h.planApproved(t, destroyed("a"))
		} else {
			waiting = h.plan(t, destroyed("a"))
		}
		p := h.plan(t, change("b", vault("create", obj{"note": from("a.id")})))
		h.approveAll(t, p)
		if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
			t.Fatalf("%+v", out)
		}
		says := []string{"payments.fake_vault.b (note) has come to need it since this change was planned"}
		if approved {
			saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash}), says)
		} else if _, body := getPage(t, waiting.ApprovalURL); strings.Contains(body, `name="token"`) {
			t.Errorf("the page still offers to approve it:\n%s", body)
		}
		if inAPIAs(t, "a") == nil {
			t.Error("a is gone")
		}
	}
}

// TestPlanRestore_ReferenceToOneStillThere: only b is created again, and the
// restore records that its value is a's.
func TestPlanRestore_ReferenceToOneStillThere(t *testing.T) {
	h, created := inTwoChanges(t)
	vaultApplied(t, h, destroyed("b"))
	p := h.restored(t, created)
	saysAll(t, "the page", p.Render, []string{`config.note = "` + idOf(t, "a") + `"  (from payments.fake_vault.a.id)`})
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (note)"})
}

// TestPlanRestore_ModifyRecordsReferences: a is created again, and b, which is
// still there, is given what it has now. A second restore still knows it.
func TestPlanRestore_ModifyRecordsReferences(t *testing.T) {
	h, created := inTwoChanges(t)
	vaultApplied(t, h, change("b", vault("modify", obj{"note": "other"})))
	p := h.restored(t, created)
	saysAll(t, "the page", p.Render, []string{`after   "` + idOf(t, "a") + `"  (from payments.fake_vault.a.id)`})
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (note)"})
}

// TestPlan_ReferenceToSensitive: an apply can't take the value of a sensitive
// attribute from another resource, so it is not planned.
func TestPlan_ReferenceToSensitive(t *testing.T) {
	h := referenceStack(t)
	t.Setenv("FAKEPROVIDER_MAKES_KEY", "1")
	for name, config := range map[string]obj{
		"to a sensitive one": {"password": from("a.api_key")},
		"to another":         {"note": from("a.api_key")},
		"in a string":        {"tags": obj{"policy": `{"key":{"$ref":{"to":"payments.fake_vault.a.api_key"}}}`}},
	} {
		saysAll(t, name, planError(t, h, change("both", vaultAs("a", "create", nil), vault("create", config))), []string{
			"payments.fake_vault.b", "$ref to a sensitive attribute: payments.fake_vault.a.api_key",
			`Set both from a secret that the stack's .ubx/config declares: {"$secret": {"name": "..."}}`,
		})
	}
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	saysAll(t, "to one that is there", callToolError(t, h.session, "plan", planArgs("payments", change("b", vault("create", obj{"note": from("a.api_key")})))),
		[]string{"payments.fake_vault.b: note", "A $ref or $cross to a sensitive attribute", `{"$secret": {"name": "..."}}`})
	vaultApplied(t, h, destroyed("a"))

	// Both from the same secret.
	secret := obj{"$secret": obj{"name": "db_password"}}
	vaultApplied(t, h, change("both", vaultAs("a", "create", obj{"password": secret}), vault("create", obj{"password": secret})))
}

// TestPlanDestroy_OldLedger: a ledger from before has no such references, so
// its destroys are what they were, and the page adds nothing.
func TestPlanDestroy_OldLedger(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	l := core.Open(h.root)
	// What an older ubx made of a $ref to a: its value, and nothing else.
	vaultApplied(t, h, change("b", vault("create", obj{"note": idOf(t, "a")})))
	chain, err := l.Chain()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range chain {
		for _, in := range p.Resolution.Inputs {
			if in.Kind == "recorded_reference" {
				t.Fatalf("%+v", in)
			}
		}
	}
	p := h.plan(t, destroyed("a", "b"))
	if strings.Contains(p.Render, "depends_on") || strings.Contains(p.Render, "from payments") {
		t.Errorf("%s", p.Render)
	}
	h.plan(t, destroyed("a"))
}

// TestPlanRestore_ReferencesByCLI: ubx restore plans the same.
func TestPlanRestore_ReferencesByCLI(t *testing.T) {
	h, created := inTwoChanges(t)
	vaultApplied(t, h, destroyed("b"))
	withConfigSearchDir(t, h.root)
	sameByCLI(t, h, created)
}

// TestPlanDestroy_FromSensitiveAttribute: a value that is no secret can be set
// on a sensitive attribute, and then the ledger has a fingerprint there.
func TestPlanDestroy_FromSensitiveAttribute(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	login := func(label string) []any { return []any{obj{"label": label, "token": from("a.id")}} }
	vaultApplied(t, h, change("b", vault("create", obj{"password": from("a.id"), "login": login("one")})))
	saysAll(t, "created", callToolError(t, h.session, "plan", planArgs("payments", destroyed("a"))), []string{"payments.fake_vault.b (password)"})
	vaultApplied(t, h, change("b", vault("modify", obj{"password": from("a.id"), "note": "n", "login": login("two")})))
	saysAll(t, "modified", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (login.0.token, password)"})
	vaultApplied(t, h, destroyed("a", "b"))
}
