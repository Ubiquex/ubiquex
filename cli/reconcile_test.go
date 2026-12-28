package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// UBI-352, ADR 0014: plan's reconcile keeps or undoes what somebody changed
// outside ubx.

func reconcileArgs(addr, action string) obj {
	return obj{"stack": "payments", "summary": "settle it", "reconcile": obj{"address": addr, "action": action}}
}

// reconcile plans it for the vault b and returns the plan and the hash.
func (h *changeHarness) reconcile(t *testing.T, action string) planJSON {
	t.Helper()
	var out planJSON
	callToolJSON(t, h.session, "plan", reconcileArgs(vaultAddr, action), &out)
	if out.ProposalHash == "" {
		t.Fatalf("no plan was made: %s", out.Next)
	}
	return out
}

func (h *changeHarness) reconcileError(t *testing.T, addr, action string) string {
	t.Helper()
	before := snapshot(t, h.root)
	msg := callToolError(t, h.session, "plan", reconcileArgs(addr, action))
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused plan left %v", got)
	}
	return msg
}

// nothingToPlan is the next of a call that has to answer nothing_to_plan.
func (h *changeHarness) nothingToPlan(t *testing.T, action string) string {
	t.Helper()
	var out struct {
		planJSON
		NothingToPlan bool `json:"nothing_to_plan"`
	}
	callToolJSON(t, h.session, "plan", reconcileArgs(vaultAddr, action), &out)
	if !out.NothingToPlan || out.ProposalHash != "" || out.ApprovalURL != "" {
		t.Errorf("%+v", out)
	}
	return out.Next
}

// submit approves p on its page, as show had it.
func (h *changeHarness) submit(t *testing.T, p planJSON) (int, string) {
	t.Helper()
	_, body := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, body)
	return postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}, nil)
}

func removeInAPI(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+name+".json")); err != nil {
		t.Fatal(err)
	}
}

// everyFile is all that the stack's directory holds, plans and renders too.
func everyFile(t *testing.T, root string) string {
	t.Helper()
	all := ""
	for _, content := range snapshot(t, root) {
		all += content + "\n"
	}
	return all
}

func lineWith(t *testing.T, text, start string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), start) {
			return strings.TrimSpace(line)
		}
	}
	t.Errorf("no line starts with %q:\n%s", start, text)
	return ""
}

func recordedState(t *testing.T, h *changeHarness, address string) obj {
	t.Helper()
	var out stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": address}, &out)
	var state obj
	if err := json.Unmarshal(out.State, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// TestReconcile_Keep: the approval alone makes the ledger record what is
// there. Nothing is applied, the resource is not touched, and it can then be
// destroyed. why says that ubx did not set the value.
func TestReconcile_Keep(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "keyed": obj{"a": obj{"label": "x"}, "b": obj{"label": "y"}}})))
	setInAPI(t, "note", "somebody's")
	setInAPI(t, "keyed", obj{"a": obj{"label": "theirs"}, "b": obj{"label": "y"}})
	there := asHeld(t, inAPI(t))

	p := h.reconcile(t, "keep")
	if p.Kind != core.KindDriftAdopt || radius(p) != [3]int64{} {
		t.Errorf("%s %v", p.Kind, radius(p))
	}
	if got := lineWith(t, p.Render, "note:"); got != `note: recorded "one", live "somebody's"` {
		t.Errorf("%s", got)
	}
	saysAll(t, "the page", p.Render, []string{"= keep payments.fake_vault.b", `keyed.a.label: recorded "x", live "theirs"`,
		"What is there now wins: the ledger records it. The resource is not touched, and nothing has to be applied.",
		"== WHO CHANGED IT ==", "ubx has no audit log to read for this provider"})
	if strings.Contains(p.Render, "keyed.b") || strings.Count(p.Render, " wins") != 1 {
		t.Errorf("the page:\n%s", p.Render)
	}
	saysAll(t, "next", p.Next, []string{"the resource is not touched", "Their approval is all there is to do", "nothing has to be applied", "nothing has been approved",
		"To hear their answer, call apply", "waits up to 45 seconds for it, and then only says that this is recorded"})
	if got := recordedState(t, h, vaultAddr)["note"]; got != "one" {
		t.Errorf("planning it changed the ledger: %v", got)
	}

	_, body := getPage(t, p.ApprovalURL)
	saysAll(t, "the page before", body, []string{"no resource is touched, and nothing has to be applied"})
	h.approve(t, p.ApprovalURL)
	_, body = getPage(t, p.ApprovalURL)
	saysAll(t, "the page after", body, []string{"nothing has to be applied"})
	if strings.Contains(body, "tell it to call") {
		t.Errorf("the page sends the person to apply:\n%s", body)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}

	before := snapshot(t, h.root)
	out := h.apply(t, p.ProposalHash)
	saysAll(t, "apply", out.Note, []string{"apply isn't needed", "did nothing"})
	if out.ApplyRecord != nil || len(changed(before, snapshot(t, h.root))) > 0 {
		t.Errorf("apply did something: %+v", out)
	}
	if now := asHeld(t, inAPI(t)); now != there {
		t.Errorf("the resource was touched: %s, was %s", now, there)
	}

	w := h.why(t, obj{"subject": vaultAddr, "attribute": "note"})
	saysAll(t, "why", w.VerdictWhy, []string{"changed outside ubx, and not by it", "keeping it", "approved by"})
	if w.Verdict != verdictApproved || !strings.Contains(w.Attributes[0].OutsideUbx, "ubx did not set this") {
		t.Errorf("why: %s %+v", w.Verdict, w.Attributes)
	}
	if rec := w.Records[*w.Attributes[0].SetBy]; rec.Proposal != p.ProposalHash || len(rec.Changes) != 1 || rec.Changes[0].Outcome != outcomeRecorded || rec.Applied != nil ||
		rec.Attribution == nil || rec.Attribution.UnattributedReason != core.ReasonNoAuditLog || w.Words[core.ReasonNoAuditLog] == "" {
		t.Errorf("why: %+v, words %v", rec, w.Words)
	}
	for _, path := range []string{"name", "keyed.b.label"} {
		if a := h.why(t, obj{"subject": vaultAddr, "attribute": path}); a.Attributes[0].OutsideUbx != "" || strings.Contains(a.VerdictWhy, "outside") {
			t.Errorf("%s, which nobody changed: %+v, %s", path, a.Attributes, a.VerdictWhy)
		}
	}
	withConfigSearchDir(t, h.root)
	for _, subject := range []string{vaultAddr, p.ProposalHash} {
		saysAll(t, "ubx why "+subject, ubx(t, "why", subject, "--ledger-dir", h.root), []string{"changed outside ubx; what was approved is keeping it"})
	}

	vaultApplied(t, h, destroyed("b"))
	if held := inAPIAs(t, "b"); held != nil {
		t.Errorf("still there: %v", held)
	}
}

// TestReconcile_Undo: nothing has happened until apply succeeds, and then the
// recorded values are back.
func TestReconcile_Undo(t *testing.T) {
	h := vaultStack(t)
	first := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	setInAPI(t, "note", "somebody's")

	p := h.reconcile(t, "undo")
	if p.Kind != core.KindDriftRevert || radius(p) != [3]int64{0, 1, 0} {
		t.Errorf("%s %v", p.Kind, radius(p))
	}
	saysAll(t, "the page", p.Render, []string{"~ undo payments.fake_vault.b", `note: recorded "one", live "somebody's"`,
		"What the ledger recorded wins: applying this puts it back, and overwrites what somebody changed outside ubx."})
	saysAll(t, "next", p.Next, []string{"overwrites what somebody changed", "nothing has happened until apply succeeds", "call apply"})
	h.approve(t, p.ApprovalURL)

	// Approved, and nothing has happened: every tool says so.
	if got := inAPI(t)["note"]; got != "somebody's" {
		t.Errorf("the approval changed it to %v", got)
	}
	var list stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments"}, &list)
	if got := list.Resources[0].ProposalID; got != first {
		t.Errorf("state: the last change is %s, want %s", got, first)
	}
	w := h.why(t, obj{"subject": vaultAddr, "attribute": "note"})
	if rec := w.Records[*w.Attributes[0].SetBy]; rec.Proposal != first {
		t.Errorf("why: the value comes from %s, want %s", rec.Proposal, first)
	}
	for _, e := range h.history(t, obj{}).Entries {
		if e.ID == p.ProposalHash && e.Outcome != outcomeNotApplied {
			t.Errorf("history: %+v", e)
		}
	}
	if got := scanned(t, h); got.Status != scanDrifted {
		t.Errorf("scan: %+v", got)
	}
	later := h.plan(t, change("another", vault("modify", obj{"note": "two"})))
	if len(later.UnappliedChanges) != 1 || later.UnappliedChanges[0].ProposalID != p.ProposalHash {
		t.Errorf("unapplied_changes: %+v", later.UnappliedChanges)
	}

	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %s", out.Outcome, out.Note)
	}
	if got := inAPI(t)["note"]; got != "one" {
		t.Errorf("note is %v", got)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
	w = h.why(t, obj{"subject": vaultAddr, "attribute": "note"})
	if rec := w.Records[*w.Attributes[0].SetBy]; rec.Proposal != p.ProposalHash || w.Attributes[0].OutsideUbx != "" || rec.Changes[0].Outcome != outcomeApplied {
		t.Errorf("why: %+v", rec)
	}
}

// TestReconcile_UndoPutsBackARemovedAttribute, and takes away an added one.
func TestReconcile_UndoPutsBackARemovedAttribute(t *testing.T) {
	h := vaultStack(t)
	keyed := obj{"a": obj{"label": "x"}, "app.kubernetes.io/name": obj{"label": "y"}}
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "keyed": keyed})))
	was := asHeld(t, inAPI(t))
	setInAPI(t, "note", nil)
	setInAPI(t, "keyed", obj{"a": obj{"label": "x"}, "added": obj{"label": "z"}})
	p := h.reconcile(t, "undo")
	saysAll(t, "the page", p.Render, []string{`keyed["app.kubernetes.io/name"]`, "keyed.added", "note: recorded \"one\", live "})
	h.approve(t, p.ApprovalURL)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	if now := asHeld(t, inAPI(t)); now != was {
		t.Errorf("it is %s, was %s", now, was)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
}

// TestReconcile_NothingDiffers: no plan, and what "nothing" covers is said.
func TestReconcile_NothingDiffers(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password,note")
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
	before := snapshot(t, h.root)
	for _, action := range []string{"keep", "undo"} {
		saysAll(t, action, h.nothingToPlan(t, action), []string{"nothing that differs", "nothing says whether one of them changed: password", "An ordinary attribute that the provider does not return", "is not seen"})
	}
	// Nor does a change to an ordinary attribute that isn't returned show.
	setInAPI(t, "note", "somebody's")
	saysAll(t, "not seen", h.nothingToPlan(t, "keep"), []string{"a change to it is not seen"})
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("it left %v", got)
	}
}

// TestReconcile_Address: only a live resource of the named stack.
func TestReconcile_Address(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	vaultApplied(t, h, destroyed("b"))
	for addr, wants := range map[string][]string{
		"payments.fake_vault.b":    {"the ledger holds no live resource at payments.fake_vault.b", "nothing to reconcile"},
		"payments.fake_vault.none": {"the ledger holds no live resource at payments.fake_vault.none", "`ubx scan --lookup`"},
		"billing.fake_vault.b":     {`belongs to stack "billing"`},
		"fake_vault.b":             {"is not of the form <stack>.<type>.<name>"},
	} {
		saysAll(t, addr, h.reconcileError(t, addr, "keep"), wants)
	}
	for _, member := range []string{"lookup", "value", "observed", "source"} {
		args := reconcileArgs(vaultAddr, "keep")
		args["reconcile"].(obj)[member] = "x"
		saysAll(t, member, callToolError(t, h.session, "plan", args), []string{member})
	}
}

// TestReconcile_ChangedAgain: what differs from what the plan was made on is
// refused at the approval, on the page and in the CLI, and at apply.
func TestReconcile_ChangedAgain(t *testing.T) {
	again := []string{"changed again since this was planned", "note", "Plan it again"}
	for _, action := range []string{"keep", "undo"} {
		t.Run(action, func(t *testing.T) {
			h := vaultStack(t)
			withConfigSearchDir(t, h.root)
			vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
			setInAPI(t, "note", "somebody's")
			p := h.reconcile(t, action)
			head := ledgerHead(t, h.root)

			setInAPI(t, "note", "another's")
			status, body := h.submit(t, p)
			if status != 409 {
				t.Errorf("the page answered %d", status)
			}
			saysAll(t, "the page", body, append(again, "Nothing was recorded"))
			if strings.Contains(body, "another&#39;s") {
				t.Errorf("the page shows the value:\n%s", body)
			}
			for _, cmd := range [][]string{{"accept", p.ProposalHash}, {"ship", p.ProposalHash, "--yes", "--provider", fakeProviderBinary}} {
				out, err := runUbx(t, nil, append(cmd, "--ledger-dir", h.root)...)
				if err == nil {
					t.Errorf("ubx %s took it", cmd[0])
				}
				saysAll(t, "ubx "+cmd[0], out+errText(err), again)
			}
			if now := ledgerHead(t, h.root); now != head {
				t.Error("something was accepted")
			}

			// What was planned on is there again.
			setInAPI(t, "note", "somebody's")
			h.approve(t, p.ApprovalURL)
			if action == "keep" {
				return
			}
			setInAPI(t, "note", "another's")
			out := h.apply(t, p.ProposalHash)
			if out.Outcome != outcomeRefused || inAPI(t)["note"] != "another's" {
				t.Errorf("%s, note is %v", out.Outcome, inAPI(t)["note"])
			}
			saysAll(t, "apply", lastError([]*core.ApplyRecord{out.ApplyRecord}, paymentsAddr("fake_vault", "b"), out.Outcome, 2000), again)

			// And a new one settles it.
			next := h.reconcile(t, action)
			h.approve(t, next.ApprovalURL)
			if out := h.apply(t, next.ProposalHash); out.Outcome != outcomeApplied || inAPI(t)["note"] != "one" {
				t.Errorf("%s, note is %v", out.Outcome, inAPI(t)["note"])
			}
		})
	}
}

// TestReconcile_ApprovalWaitsForAnApply, on the page and in the CLI.
func TestReconcile_ApprovalWaitsForAnApply(t *testing.T) {
	for _, action := range []string{"keep", "undo", "gone"} {
		t.Run(action, func(t *testing.T) {
			h := vaultStack(t)
			withConfigSearchDir(t, h.root)
			vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
			if action == "gone" {
				removeInAPI(t, "b")
			} else {
				setInAPI(t, "note", "somebody's")
			}
			p := h.reconcile(t, strings.Replace(action, "gone", "keep", 1))
			head := ledgerHead(t, h.root)
			_, release, err := core.Open(h.root).LockApply()
			if err != nil {
				t.Fatal(err)
			}
			status, body := h.submit(t, p)
			if status != 409 {
				t.Errorf("the page answered %d", status)
			}
			saysAll(t, "the page", body, []string{"An apply is running", "Nothing was recorded", "approve again when it has ended"})
			for _, cmd := range [][]string{{"accept", p.ProposalHash}, {"ship", p.ProposalHash, "--yes", "--provider", fakeProviderBinary}} {
				out, err := runUbx(t, nil, append(cmd, "--ledger-dir", h.root, "--confirm-destroys")...)
				if err == nil {
					t.Errorf("ubx %s took it", cmd[0])
				}
				saysAll(t, "ubx "+cmd[0], out+errText(err), []string{"another apply of this stack is running", "accepted"})
			}
			if now := ledgerHead(t, h.root); now != head {
				t.Error("something was accepted")
			}
			release()
			h.approve(t, p.ApprovalURL)
		})
	}
}

// TestReconcile_Sensitive: a sensitive attribute is only ever said to have
// changed. keep leaves a fingerprint with no secret, and undo sends the
// recorded secret again.
func TestReconcile_Sensitive(t *testing.T) {
	setUp := func(t *testing.T) *changeHarness {
		h := vaultStack(t)
		vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
		setInAPI(t, "password", "somebody-elses-password")
		return h
	}
	hidden := func(t *testing.T, h *changeHarness, texts ...string) {
		t.Helper()
		for _, text := range append(texts, everyFile(t, h.root)) {
			for _, secret := range []string{"somebody-elses-password", pwValue} {
				if strings.Contains(text, secret) {
					t.Errorf("%q is in:\n%s", secret, text)
				}
			}
		}
	}

	t.Run("keep", func(t *testing.T) {
		h := setUp(t)
		p := h.reconcile(t, "keep")
		if got := lineWith(t, p.Render, "password:"); got != "password: changed. It is sensitive, so no value is shown" {
			t.Errorf("%s", got)
		}
		saysAll(t, "the page", p.Render, []string{"A later change to this resource may have to set it from a declared secret", `was set from {"$secret":{"name":"db_password"}}`})
		saysAll(t, "next", p.Next, []string{"a sensitive value changed too", "no secret for it"})
		if strings.Contains(p.Render, core.RedactedMarkerKey) {
			t.Errorf("the page shows a fingerprint:\n%s", p.Render)
		}
		h.approve(t, p.ApprovalURL)
		if fp, refs := recordedPassword(t, h); !strings.Contains(fp, core.RedactedMarkerKey) || refs != "" {
			t.Errorf("the ledger has %s from %q", fp, refs)
		}
		if got := scanned(t, h); got.Status != scanClean || inAPI(t)["password"] != "somebody-elses-password" {
			t.Errorf("%+v", got)
		}
		hidden(t, h, p.Render, p.Next)
		// It is set from a secret again by an ordinary change.
		vaultApplied(t, h, change("ours again", vault("modify", obj{"password": ref("db_password")})))
		if inAPI(t)["password"] != pwValue {
			t.Error("it is not set again")
		}
	})

	t.Run("undo", func(t *testing.T) {
		h := setUp(t)
		p := h.reconcile(t, "undo")
		if got := lineWith(t, p.Render, "password:"); got != `password: changed. It is sensitive, and is set again from {"$secret":{"name":"db_password"}}` {
			t.Errorf("%s", got)
		}
		saysAll(t, "the page", p.Render, []string{"the value"})
		// The value is the one that the name has when it is applied.
		t.Setenv(pwVar, pwValue+"-rotated")
		h.approve(t, p.ApprovalURL)
		out := h.apply(t, p.ProposalHash)
		if out.Outcome != outcomeApplied || inAPI(t)["password"] != pwValue+"-rotated" {
			t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord)
		}
		if _, refs := recordedPassword(t, h); refs != `{"$secret":{"name":"db_password"}}` {
			t.Errorf("the ledger has it from %q", refs)
		}
		if got := scanned(t, h); got.Status != scanClean {
			t.Errorf("%+v", got)
		}
		hidden(t, h, p.Render, p.Next)
	})

	t.Run("undo without a value here", func(t *testing.T) {
		h := setUp(t)
		t.Setenv(pwVar, "")
		p := h.reconcile(t, "undo")
		if strings.Join(p.SecretsNotSet, ",") != "db_password" {
			t.Errorf("secrets_not_set: %v", p.SecretsNotSet)
		}
		h.approve(t, p.ApprovalURL)
		saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": p.ProposalHash}), []string{"db_password"})
		if inAPI(t)["password"] != "somebody-elses-password" {
			t.Error("it was sent something")
		}
	})

	t.Run("undo without a secret", func(t *testing.T) {
		h := setUp(t)
		h.approve(t, h.reconcile(t, "keep").ApprovalURL)
		setInAPI(t, "password", "a third one")
		saysAll(t, "undo", h.reconcileError(t, vaultAddr, "undo"), []string{"password", "declared secret", "action keep"})
		h.approve(t, h.reconcile(t, "keep").ApprovalURL)
		if got := scanned(t, h); got.Status != scanClean {
			t.Errorf("%+v", got)
		}
	})

	t.Run("undo with a secret the stack does not declare any more", func(t *testing.T) {
		h := setUp(t)
		writeConfig(t, h.root, "stack = \"payments\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
		h = newChangeHarnessFor(t, h.root, vaultAddr)
		saysAll(t, "undo", h.reconcileError(t, vaultAddr, "undo"), []string{"db_password", "action keep"})
	})
}

// TestReconcile_SensitiveEveryKind: at any depth, undo sends the secret back
// and neither the page nor the ledger has a value.
func TestReconcile_SensitiveEveryKind(t *testing.T) {
	kinds := sensitiveKinds(ref("db_password"))
	theirs := sensitiveKinds("somebody-elses-password")
	for name, k := range kinds {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", k.config)))
			was := asHeld(t, inAPI(t))
			for key, v := range theirs[name].config {
				if s, ok := v.(string); ok && s != "somebody-elses-password" {
					v = s // a document as text
				}
				setInAPI(t, key, v)
			}
			if asHeld(t, inAPI(t)) == was {
				t.Skip("the API holds it in another form")
			}
			for _, action := range []string{"keep", "undo"} {
				p := h.reconcile(t, action)
				if text := p.Render + p.Next + everyFile(t, h.root); strings.Contains(text, "somebody-elses-password") || strings.Contains(text, pwValue) || !strings.Contains(p.Render, "ensitive") {
					t.Errorf("%s:\n%s", action, text)
				}
				if action == "keep" {
					continue
				}
				h.approve(t, p.ApprovalURL)
				if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
					t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord.Resources[0].Errors)
				}
				if now := asHeld(t, inAPI(t)); now != was {
					t.Errorf("it is %s, was %s", now, was)
				}
			}
			if strings.Contains(everyFile(t, h.root), "somebody-elses-password") {
				t.Error("the ledger has the value")
			}
		})
	}
}

// TestReconcile_NotKnown: a sensitive attribute that is not returned stays as
// the ledger has it, and the page and next name it. undo sends it again by
// the rules of any modify.
func TestReconcile_NotKnown(t *testing.T) {
	setUp := func(t *testing.T) *changeHarness {
		h := vaultStack(t)
		t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
		vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
		setInAPI(t, "note", "somebody's")
		return h
	}
	names := []string{"nobody knows whether they", "password"}

	t.Run("keep", func(t *testing.T) {
		h := setUp(t)
		fp, refs := recordedPassword(t, h)
		p := h.reconcile(t, "keep")
		saysAll(t, "the page", p.Render, names)
		saysAll(t, "next", p.Next, names)
		h.approve(t, p.ApprovalURL)
		if now, nowRefs := recordedPassword(t, h); now != fp || nowRefs != refs {
			t.Errorf("the ledger has %s from %s, had %s from %s", now, nowRefs, fp, refs)
		}
	})
	t.Run("undo", func(t *testing.T) {
		h := setUp(t)
		p := h.reconcile(t, "undo")
		saysAll(t, "the page", p.Render, append(names, "db_password"))
		saysAll(t, "next", p.Next, names)
		h.approve(t, p.ApprovalURL)
		out := h.apply(t, p.ProposalHash)
		if out.Outcome != outcomeApplied || inAPI(t)["password"] != pwValue || inAPI(t)["note"] != "one" {
			t.Errorf("%s %v", out.Outcome, inAPI(t))
		}
		if _, sent := lastApply(t, h.root, p.ProposalHash).SentAgainUnchanged["password"]; !sent {
			t.Error("sent_again_unchanged does not have it")
		}
	})
	t.Run("undo after the secret was rotated", func(t *testing.T) {
		h := setUp(t)
		p := h.reconcile(t, "undo")
		h.approve(t, p.ApprovalURL)
		t.Setenv(pwVar, "another value")
		out := h.apply(t, p.ProposalHash)
		if out.Outcome != outcomeRefused || inAPI(t)["note"] != "somebody's" || inAPI(t)["password"] != pwValue {
			t.Errorf("%s %v", out.Outcome, inAPI(t))
		}
	})
}

// TestReconcile_Unsettled: keep says what is there where the ledger does not.
// undo has nothing to go back to.
func TestReconcile_Unsettled(t *testing.T) {
	h := oldStack(t)
	addr := oldAddr("beside")
	saysAll(t, "undo", h.reconcileError(t, addr, "undo"), []string{"does not say what to go back to ($unsettled)", "action keep"})
	var p planJSON
	callToolJSON(t, h.session, "plan", reconcileArgs(addr, "keep"), &p)
	saysAll(t, "the page", p.Render, []string{"recorded (the ledger does not say), live "})
	h.approve(t, p.ApprovalURL)
	if api, ledger := keyedOf(t, h, "beside"); api != ledger {
		t.Errorf("the provider has %s, the ledger %s", api, ledger)
	}
	if got := scannedOld(t, h, "beside"); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
}

// TestReconcile_GoneIsKept: keep of a resource that is gone is a destroy that
// finds nothing. It says that it needs apply, unlike every other keep.
func TestReconcile_GoneIsKept(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
	removeInAPI(t, "b")
	p := h.reconcile(t, "keep")
	if p.Kind != core.KindChange || radius(p) != [3]int64{0, 0, 1} {
		t.Errorf("%s %v", p.Kind, radius(p))
	}
	saysAll(t, "the page", p.Render, []string{"- gone payments.fake_vault.b", "Nothing is destroyed", "ubx stops managing it"})
	saysAll(t, "the page", p.Render, []string{"blast_radius.destroys = 1. This counts what is recorded as gone above. Nothing is destroyed."})
	saysAll(t, "next", p.Next, []string{"records it as gone", "this one does need apply", "call apply"})
	_, body := getPage(t, p.ApprovalURL)
	if strings.Contains(body, "confirm_destroys") {
		t.Error("the page asks to confirm a destroy")
	}
	h.approve(t, p.ApprovalURL)
	out := h.apply(t, p.ProposalHash)
	ra := lastApply(t, h.root, p.ProposalHash)
	if out.Outcome != outcomeApplied || ra.Reconciliation[len(ra.Reconciliation)-1].Outcome != executor.OutcomeAlreadyAbsent {
		t.Errorf("%s: %+v", out.Outcome, ra)
	}
	w := h.why(t, obj{"subject": vaultAddr})
	saysAll(t, "why", w.VerdictWhy, []string{"it is gone, and ubx did not destroy it"})
	withConfigSearchDir(t, h.root)
	saysAll(t, "ubx why", ubx(t, "why", vaultAddr, "--ledger-dir", h.root), []string{"gone outside ubx; what was approved is recording that"})
	if got := scanned(t, h); got.Status != scanNotFound {
		t.Errorf("%+v", got)
	}
}

// TestReconcile_GoneAndBack: a resource that is there again is not destroyed
// by a plan that was to record it as gone.
func TestReconcile_GoneAndBack(t *testing.T) {
	h := vaultStack(t)
	withConfigSearchDir(t, h.root)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	was := inAPI(t)
	back := func() {
		raw, _ := json.Marshal(was)
		writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"), string(raw))
	}
	removeInAPI(t, "b")
	p := h.reconcile(t, "keep")

	back()
	status, body := h.submit(t, p)
	if status != 409 {
		t.Errorf("the page answered %d", status)
	}
	saysAll(t, "the page", body, []string{"is there again", "Plan it again"})
	removeInAPI(t, "b")
	h.approve(t, p.ApprovalURL)
	back()
	out := h.apply(t, p.ProposalHash)
	if out.Outcome != outcomeRefused {
		t.Errorf("%s", out.Outcome)
	}
	if asHeld(t, inAPI(t)) != asHeld(t, was) {
		t.Error("it was touched")
	}
	saysAll(t, "apply", lastError([]*core.ApplyRecord{out.ApplyRecord}, paymentsAddr("fake_vault", "b"), out.Outcome, 2000), []string{"there"})
	if msg, err := runUbx(t, nil, "ship", p.ProposalHash, "--provider", fakeProviderBinary, "--ledger-dir", h.root); err == nil || inAPIAs(t, "b") == nil {
		t.Errorf("ubx ship: %v %s", err, msg)
	}
	saysAll(t, "keep now", h.nothingToPlan(t, "keep"), []string{"nothing that differs"})
}

// TestReconcile_GoneWithDependents: what refers to it has to go too, and that
// is an ordinary change.
func TestReconcile_GoneWithDependents(t *testing.T) {
	h := vaultStack(t)
	on := vaultAs("c", "create", obj{"note": "two"})
	on["depends_on"] = []any{vaultAddr}
	vaultApplied(t, h, change("add both", vault("create", obj{"note": "one"}), on))
	removeInAPI(t, "b")
	saysAll(t, "keep", h.reconcileError(t, vaultAddr, "keep"), []string{"cannot be recorded as gone on its own", "payments.fake_vault.c", "change that has payments.fake_vault.b in destroys"})
	vaultApplied(t, h, destroyed("b", "c"))
}

// TestReconcile_UndoGoneTakesTwo: undo of a resource that is gone is refused,
// and what the refusal says to do works.
func TestReconcile_UndoGoneTakesTwo(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one", "password": ref("db_password")})))
	was := asHeld(t, inAPI(t))
	removeInAPI(t, "b")
	head := ledgerHead(t, h.root)
	saysAll(t, "undo", h.reconcileError(t, vaultAddr, "undo"), []string{"one plan can't do it", "action keep", "approved and applied", "restore to " + head})

	gone := h.reconcile(t, "keep")
	h.approve(t, gone.ApprovalURL)
	if out := h.apply(t, gone.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	h.restored(t, head)
	if now := asHeld(t, inAPI(t)); now != was {
		t.Errorf("it is %s, was %s", now, was)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
}

// TestReconcile_NoChangeCanSayItIsOne: a change cannot carry what reconcile
// records, so the page and why never take one for the other.
func TestReconcile_NoChangeCanSayItIsOne(t *testing.T) {
	h := vaultStack(t)
	for _, kind := range []string{"reconcile", "cloudtrail", "audit_unattributed"} {
		c := change("add b", vault("create", obj{"note": "one"}))
		c["intent"].(obj)["sources"] = []any{obj{"kind": kind, "actor_arn": "somebody", "ref": "x"}}
		if msg := callToolError(t, h.session, "plan", planArgs("payments", c)); !strings.Contains(msg, kind) {
			t.Errorf("%s: %s", kind, msg)
		}
	}
}

// TestReconcile_EndsAModifyWhoseResourceIsGone: a modify that cannot learn
// its result, because the resource went, is settled by recording that.
func TestReconcile_EndsAModifyWhoseResourceIsGone(t *testing.T) {
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	id := h.planApproved(t, change("two", vault("modify", obj{"note": "two"})))
	l := core.Open(h.root)
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	rec.Resources = []*core.ResourceApply{{Address: paymentsAddr("fake_vault", "b"), Transitions: []core.Transition{{State: core.ResourcePending}, {State: core.ResourceInFlight}}}}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatal(err)
	}
	removeInAPI(t, "b")
	if out := h.apply(t, id); out.Outcome == outcomeApplied {
		t.Fatalf("%+v", out)
	}
	p := h.reconcile(t, "keep")
	h.approve(t, p.ApprovalURL)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	msg := callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": id})
	saysAll(t, "the modify", msg, []string{p.ProposalHash})
}

// TestReconcile_ReadsWithTheRecordedLookup, and through the provider source
// that the ledger recorded, of the several that the stack declares. A resource
// that cannot be read makes no plan, and says why.
func TestReconcile_ReadsWithTheRecordedLookup(t *testing.T) {
	live, liveErr := `{"id":"made-id","name":"made","note":"theirs"}`, error(nil)
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}, "two": {"fake_widget"}},
		live: func(context.Context, string) (string, error) { return live, liveErr }}
	root, _ := serveLive(t, l)
	createdBy(t, root, "made", "two", "")
	h := newChangeHarnessFor(t, root, "")
	made := "payments.fake_widget.made"
	keep := func() (*core.Proposal, error) {
		p, _, err := planReconcile(context.Background(), core.Open(root), h.served.byName["payments"], nil, &planReconcileInput{Address: made, Action: core.ReconcileKeep}, "keep it")
		return p, err
	}
	p, err := keep()
	if err != nil {
		t.Fatal(err)
	}
	if reads := l.take(); !strings.HasPrefix(reads, "two fake_widget ") || !strings.Contains(reads, `"id":"made-id"`) || strings.Contains(reads, "one ") {
		t.Errorf("read by %q", reads)
	}
	if got := p.ReadThrough(paymentsAddr("fake_widget", "made")); !strings.Contains(got, "two") {
		t.Errorf("it records that it was read through %q", got)
	}

	// The check at the approval reads it in the same way.
	liveErr = errors.New("Throttled")
	if err := recheckReconcile(context.Background(), core.Open(root), h.served.byName["payments"].Cfg, p); err == nil || !strings.Contains(err.Error(), "Throttled") || errors.Is(err, core.ErrStaleObservation) {
		t.Errorf("%v", err)
	}
	if reads := l.take(); !strings.HasPrefix(reads, "two ") {
		t.Errorf("read again by %q", reads)
	}
	if _, err := keep(); err == nil || !strings.Contains(err.Error(), made+" could not be read") || !strings.Contains(err.Error(), "Throttled") {
		t.Errorf("%v", err)
	}
}

// TestScan_ProposeBothWithoutASecret: a revert that cannot be made does not
// stand in the way of adopting what is there.
func TestScan_ProposeBothWithoutASecret(t *testing.T) {
	h := vaultStack(t)
	withConfigSearchDir(t, h.root)
	vaultApplied(t, h, change("add b", vault("create", obj{"password": ref("db_password")})))
	setInAPI(t, "password", "somebody-elses-password")
	h.approve(t, h.reconcile(t, "keep").ApprovalURL)
	setInAPI(t, "password", "a third one")
	for _, args := range [][]string{{"--type", "fake_vault", "--name", "b", "--provider", fakeProviderBinary}, {}} {
		out, err := runUbx(t, nil, append([]string{"scan", "--stack", "payments", "--ledger-dir", h.root, "--propose", "both", "--no-attribution"}, args...)...)
		if exitCode(err) != 1 {
			t.Errorf("%v: %v", args, err)
		}
		saysAll(t, "ubx scan", out, []string{"no revert was proposed", "password", "ubx ship "})
	}
	if _, err := runUbx(t, nil, "scan", "--stack", "payments", "--ledger-dir", h.root, "--propose", "revert", "--no-attribution", "--type", "fake_vault", "--name", "b", "--provider", fakeProviderBinary); exitCode(err) != 2 || !strings.Contains(errText(err), "password") {
		t.Errorf("%v", err)
	}
}
