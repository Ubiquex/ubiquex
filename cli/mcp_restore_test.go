package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-317. plan's restore takes a stack back to what its ledger had at an
// earlier proposal. Every value is made up.

func restoreArgs(to string) map[string]any {
	return obj{"stack": "payments", "summary": "take it back", "restore": obj{"to": to}}
}

func (h *changeHarness) planRestore(t *testing.T, to string) planJSON {
	t.Helper()
	var out planJSON
	callToolJSON(t, h.session, "plan", restoreArgs(to), &out)
	if out.ProposalHash == "" {
		t.Fatalf("no plan was made: %+v", out)
	}
	return out
}

func (h *changeHarness) restoreError(t *testing.T, to string) string {
	t.Helper()
	before := snapshot(t, h.root)
	msg := callToolError(t, h.session, "plan", restoreArgs(to))
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused restore left something on disk: %v", got)
	}
	return msg
}

// restored plans, approves and applies a restore, and returns the plan.
func (h *changeHarness) restored(t *testing.T, to string) planJSON {
	t.Helper()
	p := h.planRestore(t, to)
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	return p
}

func (h *changeHarness) approveAll(t *testing.T, p planJSON) {
	t.Helper()
	_, body := getPage(t, p.ApprovalURL)
	rh, token, shown := formOf(t, body)
	if shown != p.Render {
		t.Errorf("the page does not show the render:\n%s", shown)
	}
	form := url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}
	if status, b := postApproval(t, p.ApprovalURL, form, nil); status != http.StatusSeeOther {
		t.Fatalf("approval POST status %d:\n%s", status, b)
	}
}

// vaultAs is vault for a resource with another name.
func vaultAs(name, op string, config obj) obj {
	v := vault(op, config)
	v["name"] = name
	v["config"].(obj)["name"] = "vault-" + name
	return v
}

func inAPIAs(t *testing.T, name string) obj {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+name+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var held obj
	if err := json.Unmarshal(raw, &held); err != nil {
		t.Fatal(err)
	}
	return held
}

func destroyed(names ...string) obj {
	var all []any
	for _, n := range names {
		all = append(all, "payments.fake_vault."+n)
	}
	return obj{"intent": obj{"summary": "remove it"}, "destroys": all}
}

func radius(p planJSON) [3]int64 {
	return [3]int64{p.BlastRadius.Creates, p.BlastRadius.Modifies, p.BlastRadius.Destroys}
}

// TestPlan_ExactlyOneKind: the member that is there says what the plan is.
// None, both or another one is refused, and so is a call without a summary.
// The input from before UBI-317 is refused with the new one shown.
func TestPlan_ExactlyOneKind(t *testing.T) {
	h := newChangeHarness(t)
	before := snapshot(t, h.root)
	resources := createWidgetB["resources"]
	for name, c := range map[string]struct {
		args  obj
		wants []string
	}{
		"neither":             {obj{"summary": "s"}, []string{"exactly one of change, restore and reconcile"}},
		"both":                {obj{"summary": "s", "change": obj{"resources": resources}, "restore": obj{"to": "abcd"}}, []string{"change and restore were given", "only one"}},
		"null":                {obj{"summary": "s", "change": nil}, []string{"change"}},
		"no summary":          {obj{"change": obj{"resources": resources}}, []string{"summary"}},
		"an empty summary":    {obj{"summary": " \n", "restore": obj{"to": "abcd"}}, []string{"summary is required"}},
		"a kind":              {obj{"summary": "s", "kind": "change", "change": obj{"resources": resources}}, []string{"kind"}},
		"an empty reconcile":  {obj{"summary": "s", "reconcile": obj{}}, []string{"address"}},
		"another action":      {obj{"summary": "s", "reconcile": obj{"address": h.addr, "action": "adopt"}}, []string{`keep or undo, got "adopt"`, `"reconcile": {"address"`}},
		"with a reconcile":    {obj{"summary": "s", "restore": obj{"to": "abcd"}, "reconcile": obj{"address": h.addr, "action": "keep"}}, []string{"restore and reconcile were given", "only one"}},
		"all three":           {obj{"summary": "s", "change": obj{"resources": resources}, "restore": obj{"to": "abcd"}, "reconcile": obj{"address": h.addr, "action": "keep"}}, []string{"change, restore and reconcile were given"}},
		"the old input":       {obj{"intent": createWidgetB}, []string{"does not take intent any more", `"summary": `, `"change": {"resources": [...], "destroys": [...]}`, `"restore": {"to": `}},
		"the old one inside":  {obj{"summary": "s", "change": createWidgetB}, []string{"summary in intent", `"summary": `, `"change": {`}},
		"another stack's":     {obj{"summary": "s", "change": obj{"stack": "billing", "resources": resources}}, []string{`names stack "billing"`}},
		"a misspelled member": {obj{"summary": "s", "change": obj{"resource": resources}}, []string{"resource"}},
	} {
		c.args["stack"] = "payments"
		saysAll(t, name, callToolError(t, h.session, "plan", c.args), c.wants)
	}
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused call left something: %v", got)
	}
	p := h.plan(t, createWidgetB)
	if p.Kind != core.KindChange || !strings.Contains(p.Render, `intent.summary = "add widget b"`) || strings.Contains(p.Render, "It is a restore") {
		t.Errorf("a change: kind %q\n%s", p.Kind, p.Render)
	}
}

// TestPlan_ChangeCannotSayItIsARestore: why and history call a proposal with
// a restore source a restore, so a change can't bring one.
func TestPlan_ChangeCannotSayItIsARestore(t *testing.T) {
	h := newChangeHarness(t)
	source := []any{obj{"kind": "restore", "ref": strings.Repeat("ab", 32)}}
	b := maps.Clone(createWidgetB["resources"].([]any)[0].(map[string]any))
	b["sources"] = source
	for name, change := range map[string]obj{
		"of the change":  {"intent": obj{"sources": source}, "resources": createWidgetB["resources"]},
		"of a resource":  {"resources": []any{b}},
		"of an override": {"resources": createWidgetB["resources"], "overrides": []any{obj{"address": "payments.fake_widget.b", "config": obj{}, "sources": source}}},
	} {
		msg := callToolError(t, h.session, "plan", obj{"stack": "payments", "summary": "s", "change": change})
		if !strings.Contains(msg, "source") {
			t.Errorf("%s: %s", name, msg)
		}
	}
	// What else a source can say, a change can still say.
	p := h.plan(t, obj{"intent": obj{"summary": "s", "assumptions": []any{obj{"text": "one is enough"}}}, "resources": createWidgetB["resources"]})
	if !strings.Contains(p.Render, "one is enough") {
		t.Errorf("the assumption is gone:\n%s", p.Render)
	}
}

// TestPlanRestore_AfterAModify: what was changed, added and taken away comes
// back, a key with a dot in it included. Planned, refused, approved, applied
// and read back.
func TestPlanRestore_AfterAModify(t *testing.T) {
	h := vaultStack(t)
	was := obj{"note": "one", "tags": obj{"a": "1", dotted: "1", "b": "1"}, "one": obj{"label": "l", "token": nil}}
	created := vaultApplied(t, h, change("add b", vault("create", was)))
	then := inAPI(t)
	vaultApplied(t, h, change("change it", vault("modify", obj{"note": "two", "tags": obj{"a": "1", dotted: "2", "c.d": "3"}})))
	if asHeld(t, then) == asHeld(t, inAPI(t)) {
		t.Fatal("nothing was changed")
	}

	p := h.planRestore(t, created)
	if radius(p) != [3]int64{0, 1, 0} || p.Kind != core.KindChange {
		t.Fatalf("%+v", p)
	}
	saysAll(t, "the page", p.Render, []string{
		"It is a restore: it takes the stack back to what the ledger had at proposal " + created + ".",
		"That proposal took effect at " + appliedAt(t, h, created) + ".",
		"~ modify " + vaultAddr, "note\n      before  \"two\"\n      after   \"one\"",
		"tags[\"" + dotted + "\"]\n      before  \"2\"\n      after   \"1\"", "tags[\"c.d\"]\n      before  \"3\"\n      after   (not set)", "tags.b\n      before  (not set)\n      after   \"1\"",
		`intent.summary = "take it back"`,
	})
	if msg := callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": p.ProposalHash}); !strings.Contains(msg, "approve") {
		t.Errorf("before the approval: %s", msg)
	}
	if asHeld(t, then) == asHeld(t, inAPI(t)) {
		t.Fatal("restored without an approval")
	}
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	if got, want := asHeld(t, inAPI(t)), asHeld(t, then); got != want {
		t.Errorf("the provider holds\n%s\nand held\n%s", got, want)
	}
	if got := scanned(t, h).Status; got != "clean" {
		t.Errorf("scan says %s", got)
	}
}

// appliedAt is when the ledger says that id's only resource was applied.
func appliedAt(t *testing.T, h *changeHarness, id string) string {
	t.Helper()
	ts := lastApply(t, h.root, id).Transitions
	return ts[len(ts)-1].At
}

// TestPlanRestore_AfterADestroy: the resource is created again.
func TestPlanRestore_AfterADestroy(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "tags": obj{dotted: "1"}})))
	then := inAPI(t)
	vaultApplied(t, h, destroyed("b"))
	if inAPIAs(t, "b") != nil {
		t.Fatal("not destroyed")
	}
	p := h.restored(t, created)
	if radius(p) != [3]int64{1, 0, 0} || !strings.Contains(p.Render, "+ create "+vaultAddr) {
		t.Errorf("%s", p.Render)
	}
	if got, want := asHeld(t, inAPI(t)), asHeld(t, then); got != want {
		t.Errorf("the provider holds\n%s\nand held\n%s", got, want)
	}
}

// TestPlanRestore_AfterACreate: what was added since is destroyed, and the
// page takes no approval of that without the box.
func TestPlanRestore_AfterACreate(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", nil)))
	vaultApplied(t, h, change("add c", vaultAs("c", "create", nil)))
	p := h.planRestore(t, created)
	if radius(p) != [3]int64{0, 0, 1} || !strings.Contains(p.Render, "- destroy payments.fake_vault.c") {
		t.Fatalf("%s", p.Render)
	}
	_, body := getPage(t, p.ApprovalURL)
	if !strings.Contains(body, "confirm_destroys") {
		t.Error("the page has no box to confirm the destroy")
	}
	rh, token, _ := formOf(t, body)
	if status, _ := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status == http.StatusSeeOther {
		t.Fatal("approved without the box")
	}
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied || inAPIAs(t, "c") != nil || inAPIAs(t, "b") == nil {
		t.Errorf("%s: b %v, c %v", out.Outcome, inAPIAs(t, "b"), inAPIAs(t, "c"))
	}
}

// TestPlanRestore_AcrossSeveralChanges: one modified, one destroyed, one
// added and one that nobody touched. Then the restore is itself undone.
func TestPlanRestore_AcrossSeveralChanges(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "b1"})))
	vaultApplied(t, h, change("add c", vaultAs("c", "create", obj{"note": "c1"})))
	to := vaultApplied(t, h, change("add e", vaultAs("e", "create", obj{"note": "e1"})))
	all := func() string {
		out := ""
		for _, n := range []string{"b", "c", "d", "e"} {
			out += n + ": " + asHeld(t, inAPIAs(t, n)) + "\n"
		}
		return out
	}
	then := all()
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "b2"})))
	vaultApplied(t, h, change("change b again", vault("modify", obj{"note": "b3", "tags": obj{"x": "y"}})))
	vaultApplied(t, h, destroyed("c"))
	last := vaultApplied(t, h, change("add d", vaultAs("d", "create", obj{"note": "d1"})))
	latest := all()

	p := h.restored(t, to)
	if radius(p) != [3]int64{1, 1, 1} || strings.Contains(p.Render, "fake_vault.e") {
		t.Errorf("%s", p.Render)
	}
	if got := all(); got != then {
		t.Errorf("the provider holds\n%s\nand held\n%s", got, then)
	}
	if p = h.restored(t, last); radius(p) != [3]int64{1, 1, 1} {
		t.Errorf("%s", p.Render)
	}
	if got := all(); got != latest {
		t.Errorf("undone, the provider holds\n%s\nand held\n%s", got, latest)
	}
}

// TestPlanRestore_NothingToDo: the answer says so, and there is no plan.
func TestPlanRestore_NothingToDo(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	head := vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	waiting := h.plan(t, change("change it", vault("modify", obj{"note": "three"})))
	before := snapshot(t, h.root)
	var out planNothingJSON
	res := callTool(t, h.session, "plan", restoreArgs(head))
	if err := json.Unmarshal([]byte(toolTextContent(t, res)), &out); err != nil || res.IsError || !out.NothingToPlan {
		t.Fatalf("%v: %s", err, toolTextContent(t, res))
	}
	saysAll(t, "next", out.Next, []string{"No plan was made", head, "call scan"})
	if strings.Contains(toolTextContent(t, res), "proposal_hash") || strings.Contains(toolTextContent(t, res), "approval_url") {
		t.Errorf("it names a plan: %s", toolTextContent(t, res))
	}
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("it left %v", got)
	}
	if got := h.served.byName["payments"].plans.hashes(); len(got) != 1 || got[0] != waiting.ProposalHash {
		t.Errorf("waiting: %v", got)
	}
}

// TestPlanRestore_ToIsAnIDOrAPrefix: an id or a unique prefix of one of the
// stack's own proposals, and nothing else. An alias, another stack's id and
// one that nobody has get the same words.
func TestPlanRestore_ToIsAnIDOrAPrefix(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	full := h.planRestore(t, created)
	for _, to := range []string{created[:8], strings.ToUpper(created[:10])} {
		if p := h.planRestore(t, to); radius(p) != radius(full) || !strings.Contains(p.Render, "at proposal "+created+".") {
			t.Errorf("%s: %s", to, p.Render)
		}
	}
	withConfigSearchDir(t, h.root)
	ubx(t, "alias", "set", "beefcafe", created, "--ledger-dir", h.root)
	pending := h.plan(t, change("change it", vault("modify", obj{"note": "three"}))).ProposalHash
	other := newChangeHarness(t)
	others := other.planApproved(t, createWidgetB)
	words := func(to string) string { return strings.ReplaceAll(h.restoreError(t, to), to, "ID") }
	nobodys := words(strings.Repeat("0123", 16))
	for name, to := range map[string]string{"an alias": "beefcafe", "another stack's": others, "a prefix of another stack's": others[:12], "a plan": pending} {
		if got := words(to); got != nobodys {
			t.Errorf("%s:\n%s\nand for one that does not exist:\n%s", name, got, nobodys)
		}
	}
	saysAll(t, "the refusal", nobodys, []string{"has no proposal ID", "Aliases are not accepted", "history"})
	for _, to := range []string{"", "  ", created[:3]} {
		saysAll(t, "too short", h.restoreError(t, to), []string{"fewer than 4 characters"})
	}
}

// TestRestoreTarget_SharedLedger: in a ledger that holds two stacks, another
// one's proposals are not found, and don't make a prefix ambiguous. Two of
// the stack's own do.
func TestRestoreTarget_SharedLedger(t *testing.T) {
	l := core.Open(t.TempDir())
	parent := ""
	// add appends a proposal of stack whose id begins with prefix.
	add := func(stack, prefix string) string {
		t.Helper()
		for i := 0; ; i++ {
			p := &core.Proposal{SchemaVersion: core.SchemaVersion, Stack: stack, Parent: parent, Kind: core.KindChange, Intent: core.Intent{Summary: fmt.Sprint(i)},
				Resolution: core.Resolution{ResolvedAt: "2026-12-20T00:00:00Z"}, CostDelta: core.CostDelta{MonthlyUSD: json.RawMessage(`0`)}}
			hash, err := core.Hash(p)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(hash, prefix) {
				parent = acceptedUnchecked(t, l, p).ID
				return parent
			}
		}
	}
	own := add("payments", "")
	others := add("billing", own[:minRefLen])
	if got, err := restoreTarget(l, "payments", own[:minRefLen]); err != nil || got.ID != own {
		t.Errorf("beside another stack's: %v, %v", got, err)
	}
	_, err := restoreTarget(l, "payments", others)
	_, nobody := restoreTarget(l, "payments", strings.Repeat("0", 64))
	if err == nil || nobody == nil || strings.ReplaceAll(err.Error(), others, "ID") != strings.ReplaceAll(nobody.Error(), strings.Repeat("0", 64), "ID") {
		t.Errorf("another stack's: %v\none that does not exist: %v", err, nobody)
	}
	second := add("payments", own[:minRefLen])
	_, err = restoreTarget(l, "payments", own[:minRefLen])
	if !errors.Is(err, ErrRefAmbiguous) || !strings.Contains(err.Error(), own) || !strings.Contains(err.Error(), second) || strings.Contains(err.Error(), others) {
		t.Errorf("two of its own: %v", err)
	}
}

// TestPlanRestore_OnlyWhatTookEffect: a change that failed, one that nobody
// applied and one with a part that failed do not shape what was there. The
// page says what became of the one that is named.
func TestPlanRestore_OnlyWhatTookEffect(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	failed := h.planApproved(t, change("fails", vault("modify", obj{"note": "failed"})))
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "fail")
	h = newChangeHarnessFor(t, h.root, vaultAddr)
	h.apply(t, failed)
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "")
	h = newChangeHarnessFor(t, h.root, vaultAddr)
	never := h.planApproved(t, change("nobody applies it", vault("modify", obj{"note": "never"})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	for _, to := range []string{failed, never} {
		p := h.planRestore(t, to)
		saysAll(t, "the page", p.Render, []string{"at proposal " + to + ".", "That proposal never took effect.", "before  \"two\"\n      after   \"one\""})
		if radius(p) != [3]int64{0, 1, 0} {
			t.Errorf("%s", p.Render)
		}
	}
}

// TestPlanRestore_LedgerOrderCounts: the ledger is in the order of approval.
// A change that was approved before the named one is part of what was there,
// also if it was applied after it.
func TestPlanRestore_LedgerOrderCounts(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	early := h.planApproved(t, change("approved first", vault("modify", obj{"note": "early"})))
	to := vaultApplied(t, h, change("add c", vaultAs("c", "create", nil)))
	if out := h.apply(t, early); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "late"})))
	h.restored(t, to)
	if got := inAPI(t)["note"]; got != "early" {
		t.Errorf("note is %v", got)
	}
}

// TestPlanRestore_SecretsAreSetByTheirNames: a sensitive attribute of every
// kind is set again from the secret it was set from, after a destroy and
// after a change to another secret. What is sent is what the name has now.
func TestPlanRestore_SecretsAreSetByTheirNames(t *testing.T) {
	const rotated = "Made-up-rotated-one"
	for name, k := range sensitiveKinds(ref("db_password")) {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			created := vaultApplied(t, h, change("add b", vault("create", k.config)))
			then := asHeld(t, inAPI(t))
			restores := func(what string) {
				t.Setenv(pwVar, rotated)
				p := h.restored(t, created)
				t.Setenv(pwVar, pwValue)
				saysAll(t, what, p.Render, []string{`{"$secret":{"name":"db_password"}}`, `It sets something from "db_password"`, "The value sent is the one that the name has now, which may not be the one that the resource had then."})
				want, _ := json.Marshal(pwValue)
				now, _ := json.Marshal(rotated)
				if got := asHeld(t, inAPI(t)); got != strings.ReplaceAll(then, string(want), string(now)) || got == then {
					t.Errorf("%s: the provider holds\n%s\nand held\n%s", what, got, then)
				}
			}
			vaultApplied(t, h, change("another secret", vault("modify", sensitiveKinds(ref("other"))[name].config)))
			restores("after a modify")
			vaultApplied(t, h, destroyed("b"))
			restores("after a destroy")
			for path, content := range snapshot(t, h.root) {
				for _, v := range []string{rotated, pwValue, otherValue} {
					for _, form := range valueForms(v) {
						if strings.Contains(content, form) {
							t.Fatalf("%s has a value", path)
						}
					}
				}
			}
		})
	}
}

// TestPlanRestore_RefusesWhatItCannotSend: a name that is no longer declared,
// a value typed beside a reference and an adopted value each refuse the
// restore. All of them are named at once, and no value is.
func TestPlanRestore_RefusesWhatItCannotSend(t *testing.T) {
	h := vaultStack(t)
	config := obj{"password": ref("db_password"), "settings": obj{"A": ref("other")}, "one": obj{"label": "l", "token": ref("db_password")}}
	vaultApplied(t, h, change("add b", vault("create", config)))
	created := vaultApplied(t, h, change("add c", vaultAs("c", "create", obj{"password": ref("other"), "note": "c"})))
	// Somebody sets two of them by hand, and the ledger takes that over.
	setInAPI(t, "one", obj{"label": "l", "token": "Adopted-made-up"})
	acceptScan(t, h)
	to := core.Open(h.root)
	head, err := to.Head()
	if err != nil || head == created {
		t.Fatal(head, err)
	}
	vaultApplied(t, h, destroyed("b", "c"))
	raw, err := os.ReadFile(filepath.Join(h.root, ".ubx", "config"))
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, h.root, strings.Replace(string(raw), "other = {", "renamed = {", 1))
	h = newChangeHarnessFor(t, h.root, "")
	msg := h.restoreError(t, head)
	saysAll(t, "the refusal", msg, []string{
		vaultAddr + ": one.token (the ledger has no secret for it)",
		vaultAddr + ": settings (it was set from other, which the stack does not declare)",
		"payments.fake_vault.c: password (it was set from other, which the stack does not declare)",
		"It declares: db_password, renamed",
	})
	if strings.Contains(msg, vaultAddr+": password") {
		t.Errorf("the password can be sent: %s", msg)
	}
	if strings.Contains(msg, "ade-up") {
		t.Errorf("a value is shown: %s", msg)
	}
	// The earlier head has a reference for the token.
	if msg = h.restoreError(t, created); strings.Contains(msg, "one.token") || !strings.Contains(msg, ": settings (") {
		t.Errorf("%s", msg)
	}
}

// TestPlanRestore_InClear: a value that the ledger's files hold has no
// reference, so the restore is refused, and the value is not shown.
func TestPlanRestore_InClear(t *testing.T) {
	h, created, _ := clearStack(t)
	files := ledgerFiles(t, h.root)
	msg := callToolError(t, h.session, "plan", restoreArgs(created))
	if got := changed(files, ledgerFiles(t, h.root)); len(got) > 0 {
		t.Errorf("the ledger changed: %v", got)
	}
	saysAll(t, "the refusal", msg, []string{vaultAddr + ": one.token (the ledger has no secret for it)"})
	if strings.Contains(msg, "Clear-") {
		t.Errorf("the value is shown: %s", msg)
	}
}

// TestPlanRestore_SecretLeftAsItIs: a sensitive attribute that the restore
// does not change follows the rules of any modify. It is named, and sent
// again if the provider does not return it. Nobody asks whether the config
// still declares a name that the restore does not set.
func TestPlanRestore_SecretLeftAsItIs(t *testing.T) {
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password"), "one": obj{"label": "l", "token": ref("other")}})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two", "password": ref("db_password"), "one": obj{"label": "l", "token": ref("other")}})))
	raw, err := os.ReadFile(filepath.Join(h.root, ".ubx", "config"))
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, h.root, strings.Replace(string(raw), "other = {", "renamed = {", 1))
	h = newChangeHarnessFor(t, h.root, vaultAddr)
	p := h.restored(t, created)
	saysAll(t, "the page", p.Render, []string{"password", `unchanged`})
	if strings.Contains(p.Render, "It sets something from") {
		t.Errorf("it sets no secret:\n%s", p.Render)
	}
	if got := lastApply(t, h.root, p.ProposalHash).SentAgainUnchanged; len(got) != 1 {
		t.Errorf("sent again: %v", got)
	}
	held := inAPI(t)
	if held["password"] != pwValue || held["note"] != "one" {
		t.Errorf("the provider holds %v", held)
	}
}

// TestPlanRestore_WhatTheProviderMade: a value that the provider chose is not
// sent, whether it is sensitive or not, and does not stand in the way. The
// page says that it will be another one. A value of the same attribute that a
// change had set is put back.
func TestPlanRestore_WhatTheProviderMade(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MAKES_KEY", "1")
	t.Setenv("FAKEPROVIDER_ZONE", "zone-1")
	h := vaultStack(t)
	made := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	set := vaultApplied(t, h, change("choose", vault("modify", obj{"note": "one", "zone": "mine", "api_key": ref("db_password")})))
	if held := inAPI(t); held["zone"] != "mine" || held["api_key"] != pwValue {
		t.Fatalf("%v", held)
	}

	// Set since: the zone was known before, and the key was not.
	p := h.planRestore(t, made)
	saysAll(t, "back to what the provider chose", p.Render, []string{"zone\n      before  \"mine\"\n      after   \"zone-1\"",
		"It does not put these attributes back to what they were:\n    " + vaultAddr + ": api_key: it was different then, but the provider can set it itself, so it stays as it is now"})
	saysAll(t, "next", p.Next, []string{vaultAddr + ": api_key"})

	vaultApplied(t, h, destroyed("b"))
	p = h.planRestore(t, made)
	saysAll(t, "created again", p.Render, []string{
		vaultAddr + ": api_key: the resource is created again, and the provider gives this a new value",
		vaultAddr + ": zone: the resource is created again, and the provider gives this a new value"})
	if strings.Contains(p.Render, "config.zone") || strings.Contains(p.Render, "$secret") {
		t.Errorf("it sends what the provider chose:\n%s", p.Render)
	}
	p = h.restored(t, set)
	if strings.Contains(p.Render, "does not put these attributes back") {
		t.Errorf("%s", p.Render)
	}
	if held := inAPI(t); held["zone"] != "mine" || held["api_key"] != pwValue {
		t.Errorf("what was set is not back: %v", held)
	}
}

// appliedWith records that the last apply of change left b with result, which
// a provider that never gives the password back answers with null.
func appliedWith(t *testing.T, h *changeHarness, change obj, secrets map[string]core.SecretUse, result obj) string {
	t.Helper()
	l := core.Open(h.root)
	id := h.planApproved(t, change)
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-12-20T00:01:01Z"
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_vault", "b"), Secrets: secrets, ProviderResult: raw, Lookup: json.RawMessage(`{"id":"vault-vault-b","name":"vault-b"}`),
		Transitions: []core.Transition{{State: core.ResourcePending, At: at}, {State: core.ResourceInFlight, At: at}, {State: core.ResourceApplied, At: at}}}}
	if _, err := l.SealApply(rec, core.ApplySummary{Outcome: "applied", StartedAt: at, FinishedAt: at, ResourcesApplied: 1}); err != nil {
		t.Fatal(err)
	}
	return id
}

func sentFrom(name string) core.SecretUse {
	raw, _ := json.Marshal(ref(name))
	return core.SecretUse{Reference: raw, SHA256: strings.Repeat("ab", 32)}
}

// TestPlanRestore_NotReturned: the ledger has no trace of the password but
// the name it was set from, because the provider gives nothing back for it.
func TestPlanRestore_NotReturned(t *testing.T) {
	gives := func(note string) obj {
		return obj{"id": "vault-vault-b", "name": "vault-b", "note": note, "password": nil, "one": nil}
	}
	t.Run("another secret then", func(t *testing.T) {
		h := vaultStack(t)
		created := appliedWith(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})), map[string]core.SecretUse{"password": sentFrom("db_password")}, gives("one"))
		appliedWith(t, h, change("another", vault("modify", obj{"note": "one", "password": ref("other")})), map[string]core.SecretUse{"password": sentFrom("other")}, gives("one"))
		p := h.planRestore(t, created)
		saysAll(t, "the page", p.Render, []string{`after   {"$secret":{"name":"db_password"}}`, `"other"`})
	})
	t.Run("none then", func(t *testing.T) {
		h := vaultStack(t)
		created := appliedWith(t, h, change("add b", vault("create", obj{"note": "one"})), nil, gives("one"))
		note := appliedWith(t, h, change("the note", vault("modify", obj{"note": "two"})), nil, gives("two"))
		appliedWith(t, h, change("a password", vault("modify", obj{"note": "two", "password": ref("db_password")})), map[string]core.SecretUse{"password": sentFrom("db_password")}, gives("two"))
		const left = "password: it was not set then, but the provider does not return it, so it may still have the value it was given since"
		if p := h.planRestore(t, created); !strings.Contains(p.Render, left) || radius(p) != [3]int64{0, 1, 0} {
			t.Errorf("%s", p.Render)
		}
		text := toolTextContent(t, callTool(t, h.session, "plan", restoreArgs(note)))
		saysAll(t, "with nothing else to do", text, []string{`"nothing_to_plan":true`, vaultAddr + ": password (it was not set then"})
	})
	t.Run("no place for it", func(t *testing.T) {
		h := vaultStack(t)
		one := func(name string) obj { return obj{"note": "one", "one": obj{"label": "l", "token": ref(name)}} }
		created := appliedWith(t, h, change("add b", vault("create", one("db_password"))), map[string]core.SecretUse{"one.token": sentFrom("db_password")}, gives("one"))
		note := appliedWith(t, h, change("another", vault("modify", one("other"))), map[string]core.SecretUse{"one.token": sentFrom("other")}, gives("one"))
		saysAll(t, "the refusal", h.restoreError(t, created), []string{vaultAddr + ": one.token (the ledger does not show where in the resource it was)"})
		// Nothing has touched it since, so it can stay.
		appliedWith(t, h, change("the note", vault("modify", obj{"note": "two", "one": one("other")["one"]})), nil, gives("two"))
		if p := h.planRestore(t, note); radius(p) != [3]int64{0, 1, 0} {
			t.Errorf("%s", p.Render)
		}
	})
}

// TestPlanRestore_ValuesFromOtherResources: the ledger has the value that a
// reference gave, and not what it referred to. A restore sends that value,
// and doesn't know which resource has to come first.
func TestPlanRestore_ValuesFromOtherResources(t *testing.T) {
	h := vaultStack(t)
	reads := vault("create", obj{"note": obj{"$ref": obj{"to": "payments.fake_vault.a.id"}}})
	p := h.plan(t, change("both", vaultAs("a", "create", nil), reads))
	if !strings.Contains(p.Render, `depends_on[0] = "payments.fake_vault.a"`) {
		t.Fatalf("%s", p.Render)
	}
	created := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), reads))
	vaultApplied(t, h, destroyed("a", "b"))
	p = h.planRestore(t, created)
	if !strings.Contains(p.Render, `config.note = "vault-vault-a"`) || strings.Contains(p.Render, "depends_on") {
		t.Errorf("%s", p.Render)
	}
}

// TestPlanRestore_UnsettledIsRefused: what the ledger does not say, then or
// now, of a resource that the restore touches.
func TestPlanRestore_UnsettledIsRefused(t *testing.T) {
	h := oldStack(t)
	chain, err := core.Open(h.root).Chain()
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, p := range chain {
		res := callTool(t, h.session, "plan", restoreArgs(p.ID))
		msg := toolTextContent(t, res)
		if strings.Contains(msg, "$unsettled") {
			t.Errorf("back to %s: the marker is taken for a value:\n%s", p.Intent.Summary, msg)
		}
		if res.IsError {
			refused++
			saysAll(t, p.Intent.Summary, msg, []string{oldAddr("beside") + `: keyed["x.y"], as it is now`, "the ledger does not say what is there", "`plan` with `reconcile`", "`ubx scan --propose adopt`"})
		}
	}
	if refused == 0 || refused == len(chain) {
		t.Errorf("%d of %d were refused", refused, len(chain))
	}
	// Adopting what is there settles it from now on. What was there then
	// stays unknown.
	unknown := chain[len(chain)-1].ID
	adopts, out, err := scanOld(t, h, "beside", "adopt")
	if err != nil && adopts == nil {
		t.Fatalf("%v\n%s", err, out)
	}
	adopted := accepted(t, h, adopts)
	saysAll(t, "back to before the adoption", h.restoreError(t, unknown), []string{oldAddr("beside") + `: keyed["x.y"], as it was then`})
	vaultApplied(t, h, change("the note", obj{"type": "fake_vault", "name": "beside", "op": "modify", "config": withNote(t, h, "beside", "changed")}))
	if p := h.planRestore(t, adopted); radius(p) != [3]int64{0, 1, 0} {
		t.Errorf("back to the adoption: %s", p.Render)
	}
}

// withNote is the config of what the provider has, with another note.
func withNote(t *testing.T, h *changeHarness, name, note string) obj {
	t.Helper()
	held := inAPIAs(t, name)
	maps.DeleteFunc(held, func(k string, v any) bool { return v == nil || k == "id" || k == "password" })
	held["note"] = note
	return held
}

// TestPlanRestore_ReadsNoLiveState: the provider is asked for its schema only.
func TestPlanRestore_ReadsNoLiveState(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	setInAPI(t, "note", "by hand")
	before := snapshot(t, os.Getenv("FAKEPROVIDER_STATE_DIR"))
	p := h.planRestore(t, created)
	if got := changed(before, snapshot(t, os.Getenv("FAKEPROVIDER_STATE_DIR"))); len(got) > 0 {
		t.Errorf("the provider was asked: %v", got)
	}
	saysAll(t, "the page", p.Render, []string{"It goes from what the ledger has now to what it had then. Nothing was read from the provider to make it.", `before  "two"`})
	if strings.Contains(p.Render, "by hand") {
		t.Errorf("%s", p.Render)
	}
}

// TestPlanRestore_DriftIsRefusedAtApply: a resource that somebody changed by
// hand is not modified, and not destroyed.
func TestPlanRestore_DriftIsRefusedAtApply(t *testing.T) {
	for name, undoes := range map[string]obj{
		"a modify":  change("change b", vault("modify", obj{"note": "two"})),
		"a destroy": change("add d", vaultAs("d", "create", obj{"note": "two"})),
	} {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
			vaultApplied(t, h, undoes)
			p := h.planRestore(t, created)
			h.approveAll(t, p)
			which := map[string]string{"a modify": "b", "a destroy": "d"}[name]
			held := inAPIAs(t, which)
			held["note"] = "by hand"
			raw, _ := json.Marshal(held)
			writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+which+".json"), string(raw))
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeRefused {
				t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			if got := inAPIAs(t, which)["note"]; got != "by hand" {
				t.Errorf("the provider holds %v", got)
			}
		})
	}
}

// TestPlanRestore_NewerChange: once something newer has changed the resource,
// the restore is refused, on the page and at apply.
func TestPlanRestore_NewerChange(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	p := h.planRestore(t, created)
	h.approveAll(t, p)
	newer := vaultApplied(t, h, change("change b", vault("modify", obj{"note": "three"})))
	saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": p.ProposalHash}), []string{newer, vaultAddr})
	if got := inAPI(t)["note"]; got != "three" {
		t.Errorf("note is %v", got)
	}
}

// TestPlanRestore_EarlierCreateMayHaveGoneThrough: a create that may have
// gone through is named, as for any change.
func TestPlanRestore_EarlierCreateMayHaveGoneThrough(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	vaultApplied(t, h, destroyed("b"))
	maybe := h.planApproved(t, change("again", vault("create", obj{"note": "two"})))
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "apply-then-fail")
	h = newChangeHarnessFor(t, h.root, vaultAddr)
	h.apply(t, maybe)
	p := h.planRestore(t, created)
	saysAll(t, "the page", p.Render, []string{"may be there already: proposal " + maybe})
	saysAll(t, "next", p.Next, []string{maybe})
}

// TestPlanRestore_WhyAndHistorySayWhatItWas: both name the proposal that the
// restore went back to, before and after it is applied, and say nothing of
// the kind about another change.
func TestPlanRestore_WhyAndHistorySayWhatItWas(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	modified := vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two"})))
	p := h.planRestore(t, created)
	says := func(when string, sources []whyServedSource) {
		t.Helper()
		if !slices.ContainsFunc(sources, func(s whyServedSource) bool { return s.Kind == "restore" && s.Ref == created }) {
			t.Errorf("%s: why has the sources %+v", when, sources)
		}
	}
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	says("the proposal", h.why(t, obj{"subject": p.ProposalHash}).Records[0].Sources)
	says("the resource", h.why(t, obj{"subject": vaultAddr}).Records[0].Sources)
	got := map[string]string{}
	for _, e := range h.history(t, obj{}).Entries {
		got[e.ID] = e.Restored
	}
	if want := (map[string]string{created: "", modified: "", p.ProposalHash: created}); !maps.Equal(got, want) {
		t.Errorf("history: %v", got)
	}
	withConfigSearchDir(t, h.root)
	if out := ubx(t, "why", p.ProposalHash, "--ledger-dir", h.root, "--full-hashes"); !strings.Contains(out, "restored ledger head") {
		t.Errorf("ubx why:\n%s", out)
	}
}

// TestRestore_CLIMakesTheSameChange: `ubx restore` and plan's restore make
// one change, from the summary down to the delta.
func TestRestore_CLIMakesTheSameChange(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
	to := vaultApplied(t, h, change("add c", vaultAs("c", "create", obj{"password": ref("other")})))
	vaultApplied(t, h, change("change b", vault("modify", obj{"note": "two", "password": ref("other")})))
	vaultApplied(t, h, destroyed("c"))
	vaultApplied(t, h, change("add d", vaultAs("d", "create", nil)))
	withConfigSearchDir(t, h.root)
	out := ubx(t, "restore", to, "--ledger-dir", h.root)
	saysAll(t, "ubx restore", out, []string{"restoring payments -> ledger head " + to[:12], "\nplan: ", "\nubx-proposal: ", "\nnext: "})
	byCLI, err := readPlanFile(h.root, mustExtractPlanHash(t, h.root, out))
	if err != nil {
		t.Fatal(err)
	}
	tool, err := readPlanFile(h.root, h.planRestore(t, to).ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	if byCLI.Intent.Summary != "restore payments to ledger head "+displayHash(to, false) {
		t.Errorf("summary %q", byCLI.Intent.Summary)
	}
	byCLI.Intent.Summary, byCLI.Resolution.ResolvedAt = tool.Intent.Summary, tool.Resolution.ResolvedAt
	a, _ := json.MarshalIndent(byCLI, "", " ")
	b, _ := json.MarshalIndent(tool, "", " ")
	if string(a) != string(b) {
		t.Errorf("ubx restore:\n%s\nplan:\n%s", a, b)
	}
	if want := [3]int64{1, 1, 1}; [3]int64{tool.BlastRadius.Creates, tool.BlastRadius.Modifies, tool.BlastRadius.Destroys} != want || len(tool.Intent.Sources) != 1 || tool.Kind != core.KindChange {
		t.Errorf("%s", b)
	}
}
