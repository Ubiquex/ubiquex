package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// UBI-355: a modify of something else, at a provider that writes the whole
// resource and never returns its password. fake_vault is one.

// note is a modify of b that keeps config and sets the note.
func note(text string, config map[string]any) map[string]any {
	all := map[string]any{"note": text}
	for k, v := range config {
		all[k] = v
	}
	return change("the note", vault("modify", all))
}

var withPassword = map[string]any{"password": ref("db_password")}

// unreturned is a vaultStack with a b that config made, whose provider returns
// nothing at path from then on.
func unreturned(t *testing.T, path string, config map[string]any) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	vaultApplied(t, h, change("add b", vault("create", config)))
	t.Setenv("FAKEPROVIDER_UNRETURNED", path)
	return h
}

// refusedModify applies id, which must not reach the provider, and returns
// what the record says of b.
func refusedModify(t *testing.T, h *changeHarness, id string, says ...string) *core.ResourceApply {
	t.Helper()
	before, _ := json.Marshal(inAPI(t))
	out := h.apply(t, id)
	ra := lastApply(t, h.root, id)
	b, _ := json.Marshal(ra)
	if after, _ := json.Marshal(inAPI(t)); string(after) != string(before) {
		t.Fatalf("the provider has %s, had %s", after, before)
	}
	if out.Outcome != outcomeRefused || out.Words[executor.OutcomeCannotSendAgain] == "" || len(ra.Errors) != 1 || len(ra.SentAgainUnchanged) > 0 {
		t.Fatalf("%s: %s", out.Outcome, b)
	}
	for _, tr := range ra.Transitions {
		if tr.State != core.ResourcePending {
			t.Errorf("it is recorded as %s", tr.State)
		}
	}
	saysAll(t, "the refusal", ra.Errors[0].Message, says)
	if strings.Contains(string(b), "ade-up") {
		t.Errorf("the record has a value: %s", b)
	}
	return ra
}

// editApply changes the record of b in id's first apply, as an older ubx may
// have left it.
func editApply(t *testing.T, root, id string, edit func(b map[string]any)) {
	t.Helper()
	editRecord(t, root, id, func(rec map[string]any) { edit(rec["resources"].([]any)[0].(map[string]any)) })
}

// unseal makes id's first apply one that never ended.
func unseal(t *testing.T, root, id string) {
	t.Helper()
	editRecord(t, root, id, func(rec map[string]any) { delete(rec, "summary") })
}

func editRecord(t *testing.T, root, id string, edit func(rec map[string]any)) {
	t.Helper()
	found := 0
	for path, content := range snapshot(t, root) {
		var rec map[string]any
		if !strings.Contains(path, id) || json.Unmarshal([]byte(content), &rec) != nil || rec["resources"] == nil {
			continue
		}
		edit(rec)
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, string(raw))
		found++
	}
	if found != 1 {
		t.Fatalf("%d apply records of %s", found, id)
	}
}

// TestSendAgain_EveryKind: a sensitive attribute of any kind is still at the
// provider after a modify of something else. The page and the plan's card
// name its secret under that modify, and the record says that it was sent again
// and is no change.
func TestSendAgain_EveryKind(t *testing.T) {
	const why = "because a provider that writes the whole resource would clear it otherwise"
	returned := map[string]string{"nested block": "login.token", "nested attribute, list": "many.token", "nested attribute, set": "some.token",
		"nested attribute, map": "keyed.token", "nested attribute, dotted key": "keyed.token", "in a list, dotted key": "hosts.users.token", "nested attribute, two levels": "deep.parts.token", "override in a list of objects": "report.body"}
	for name, k := range sensitiveKinds(ref("db_password")) {
		t.Run(name, func(t *testing.T) {
			path := returned[name]
			if path == "" {
				path = k.path
			}
			h := unreturned(t, path, k.config)
			if got := scanned(t, h); got.Status != scanClean || !reflect.DeepEqual(got.NotKnown, []string{k.path}) {
				t.Fatalf("the provider still returns it: %+v", got)
			}
			before := inAPI(t)
			plan := h.plan(t, note("two", k.config))
			_, page := getPage(t, plan.ApprovalURL)
			if !strings.Contains(plan.Render, why) || !strings.Contains(plan.Render, `{"$secret":{"name":"db_password"}}`) || !strings.Contains(page, why) {
				t.Errorf("the approver does not read it:\n%s", plan.Render)
			}
			h.approve(t, plan.ApprovalURL)
			out := h.apply(t, plan.ProposalHash)
			ra := lastApply(t, h.root, plan.ProposalHash)
			b, _ := json.Marshal(out)
			if out.Outcome != outcomeApplied {
				t.Fatalf("%s", b)
			}
			if before["note"] = "two"; !reflect.DeepEqual(inAPI(t), before) {
				t.Errorf("the provider has %v, want %v", inAPI(t), before)
			}
			again := ra.SentAgainUnchanged[k.path]
			if len(ra.Secrets) > 0 || len(ra.NotKnown) > 0 || again.SHA256 == "" || !strings.Contains(string(again.Reference), "db_password") || strings.Contains(string(b), "ade-up") {
				t.Errorf("the record: %s", b)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
			for path, content := range snapshot(t, h.root) {
				if strings.Contains(content, "ade-up") {
					t.Errorf("%s has the value", path)
				}
			}
			// And once more, from what the modify left in the ledger.
			vaultApplied(t, h, note("three", k.config))
			if before["note"] = "three"; !reflect.DeepEqual(inAPI(t), before) {
				t.Errorf("then the provider has %v, want %v", inAPI(t), before)
			}
		})
	}
}

// TestSendAgain_OnlyWhatIsNotReturned: where the provider returns the
// password, its secret is not read, and having no value for it is no problem.
// plan says beforehand that it is not set.
func TestSendAgain_OnlyWhatIsNotReturned(t *testing.T) {
	says := map[string]string{"not set": "is not set, or is empty", "not declared": "does not declare"}
	for _, returned := range []bool{true, false} {
		for name, lose := range map[string]func(*testing.T, *changeHarness){
			"not set": func(t *testing.T, _ *changeHarness) { t.Setenv(pwVar, "") },
			"not declared": func(_ *testing.T, h *changeHarness) {
				delete(h.served.byName["payments"].Cfg.Secrets, "db_password")
			},
		} {
			t.Run(map[bool]string{true: "returned, ", false: "not returned, "}[returned]+name, func(t *testing.T) {
				path := "password"
				if returned {
					path = ""
				}
				h := unreturned(t, path, withPassword)
				addFake(t, h)
				// Two resources, and only b has the password.
				both := note("two", withPassword)
				both["resources"] = append(both["resources"].([]any), map[string]any{"type": "fake_vault", "name": "c", "op": "modify", "config": map[string]any{"name": "vault-c", "note": "two"}})
				t.Setenv(pwVar, "")
				plan := h.plan(t, both)
				if !reflect.DeepEqual(plan.SecretsNotSetMaybeNeeded, []string{"db_password"}) || len(plan.SecretsNotSet) > 0 {
					t.Errorf("%q, %q", plan.SecretsNotSetMaybeNeeded, plan.SecretsNotSet)
				}
				saysAll(t, "next", plan.Next, []string{"no value for the secret db_password", "needed only if the provider does not return"})
				t.Setenv(pwVar, pwValue)
				h.approve(t, plan.ApprovalURL)
				lose(t, h)

				out := h.apply(t, plan.ProposalHash)
				got := map[string]*core.ResourceApply{}
				for _, ra := range out.ApplyRecord.Resources {
					got[ra.Address.Name] = ra
				}
				b, _ := json.Marshal(out)
				if s, _ := got["c"].LastState(); s != core.ResourceApplied {
					t.Errorf("the other resource: %s", b)
				}
				if returned {
					if out.Outcome != outcomeApplied || inAPI(t)["password"] != pwValue || len(got["b"].SentAgainUnchanged) > 0 {
						t.Errorf("%s", b)
					}
					return
				}
				if out.Outcome != outcomePartly || inAPI(t)["note"] != nil || inAPI(t)["password"] != pwValue || len(got["b"].Errors) != 1 {
					t.Fatalf("%s", b)
				}
				saysAll(t, "the refusal", got["b"].Errors[0].Message, []string{"no value for password", "db_password", says[name], "The change has to set password as well"})
				if name == "not set" {
					t.Setenv(pwVar, pwValue)
					if out := h.apply(t, plan.ProposalHash); out.Outcome != outcomeApplied || inAPI(t)["note"] != "two" || inAPI(t)["password"] != pwValue {
						t.Errorf("again, with the value: %+v", out)
					}
				}
			})
		}
	}
}

// TestSendAgain_ValueGoesOnlyToTheProvider: a value that is sent again is in no
// answer, page, output or file, also where the provider's error quotes it as
// the old one and as the new one.
func TestSendAgain_ValueGoesOnlyToTheProvider(t *testing.T) {
	for _, mode := range []string{"", "fail-quoting"} {
		for _, by := range []string{"mcp", "cli"} {
			t.Run(by+", "+mode, func(t *testing.T) {
				h := unreturned(t, "password", withPassword)
				withConfigSearchDir(t, h.root)
				var seen strings.Builder
				tool := func(name string, args map[string]any) {
					args["stack"] = "payments"
					seen.WriteString(toolTextContent(t, callTool(t, h.session, name, args)) + "\n")
				}
				cli := func(args ...string) {
					out, err := runUbx(t, nil, append(args, "--ledger-dir", h.root)...)
					seen.WriteString(out + errText(err) + "\n")
				}
				output := captured(t, func() {
					plan := h.plan(t, note("two", withPassword))
					seen.WriteString(plan.Render + plan.Next)
					t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
					if by == "mcp" {
						h.approve(t, plan.ApprovalURL)
						tool("apply", map[string]any{"proposal_hash": plan.ProposalHash})
					} else {
						cli("ship", plan.ProposalHash, "--provider", fakeProviderBinary, "--yes")
					}
					if ra := lastApply(t, h.root, plan.ProposalHash); len(ra.SentAgainUnchanged) != 1 || len(ra.Secrets) > 0 {
						t.Errorf("%+v", ra)
					}
					tool("why", map[string]any{"subject": plan.ProposalHash})
					tool("history", map[string]any{})
					cli("why", plan.ProposalHash)
					cli("why", plan.ProposalHash, "--json")
				})
				saysAll(t, "why", seen.String(), []string{"sent_again_unchanged", "sent again, not changed: password", core.MaySendAgain})
				if quoted := strings.Contains(seen.String(), "bad request"); quoted != (mode != "") {
					t.Errorf("the provider's error: %s", seen.String())
				}
				if strings.Contains(seen.String()+output, "ade-up") {
					t.Errorf("it has the value: %s", seen.String()+output)
				}
				for path, content := range snapshot(t, h.root) {
					if strings.Contains(content, "ade-up") {
						t.Errorf("%s has the value", path)
					}
				}
				if mode == "" {
					return
				}
				// The value was sent as the old one and as the planned one.
				was, now, _ := strings.Cut(seen.String()[strings.Index(seen.String(), "bad request"):], "was map")
				for what, side := range map[string]string{"planned": was, "prior": now} {
					if _, after, _ := strings.Cut(side, "password:"); after == "" || strings.HasPrefix(after, "<nil>") || strings.HasPrefix(after, `\u003cnil`) {
						t.Errorf("the %s state had no password: %.300s", what, side)
					}
				}
			})
		}
	}
}

// TestPlan_SaysASecretMayBeNeeded: `ubx plan` shows the secret under the
// modify, and says if it has no value here.
func TestPlan_SaysASecretMayBeNeeded(t *testing.T) {
	h := unreturned(t, "password", withPassword)
	withConfigSearchDir(t, h.root)
	intent := note("two", withPassword)
	intent["stack"], intent["kind"], intent["schema_version"] = "payments", "ubx:intent/v1", 1
	raw, _ := json.Marshal(intent)
	file := filepath.Join(t.TempDir(), "intent.json")
	writeFile(t, file, string(raw))
	for _, value := range []string{pwValue, ""} {
		t.Setenv(pwVar, value)
		out, err := runUbx(t, nil, "plan", file, "--ledger-dir", h.root)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		saysAll(t, "the plan", out, []string{core.MaySendAgain, "password", "db_password"})
		if strings.Contains(out, "no value here now for the secret db_password") != (value == "") {
			t.Errorf("with %q:\n%s", value, out)
		}
	}
}

// addFake creates c, a fake_vault without a password.
func addFake(t *testing.T, h *changeHarness) {
	t.Helper()
	vaultApplied(t, h, change("add c", map[string]any{"type": "fake_vault", "name": "c", "op": "create", "config": map[string]any{"name": "vault-c", "note": "one"}}))
}

// TestSendAgain_Rotated: the secret has another value now. Sending that would
// change the password, which nobody approved. What the refusal says to do
// works.
func TestSendAgain_Rotated(t *testing.T) {
	h := unreturned(t, "password", withPassword)
	id := h.planApproved(t, note("two", withPassword))
	t.Setenv(pwVar, "Rotated-made-up-1")
	refusedModify(t, h, id, "no value for password", "the secret db_password has another value now", "The change has to set password as well", "from a secret under another name")
	vaultApplied(t, h, note("two", map[string]any{"password": ref("other")}))
	if held := inAPI(t); held["note"] != "two" || held["password"] != otherValue {
		t.Errorf("the provider has %v", held)
	}
}

// TestSendAgain_NoReference: a change set the password, and the ledger has
// only its fingerprint, as from an older ubx.
func TestSendAgain_NoReference(t *testing.T) {
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", withPassword)))
	editApply(t, h.root, created, func(b map[string]any) { delete(b, "secrets") })
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
	if fp, refs := recordedPassword(t, h); !strings.Contains(fp, core.RedactedMarkerKey) || refs != "" {
		t.Fatalf("the ledger has %s from %s", fp, refs)
	}
	id := editedPlan(t, h, note("two", withPassword), leavesPassword)
	refusedModify(t, h, id, "no value for password", "the ledger has no declared secret to send it again from", "The change has to set password as well, from a declared secret")
	vaultApplied(t, h, note("two", withPassword))
	if held := inAPI(t); held["note"] != "two" || held["password"] != pwValue {
		t.Errorf("the provider has %v", held)
	}
}

// editedPlan is the hash of the plan for intent after edit, approved.
func editedPlan(t *testing.T, h *changeHarness, intent map[string]any, edit func(*core.Modification)) string {
	t.Helper()
	raw, err := os.ReadFile(planFilePath(h.root, h.plan(t, intent).ProposalHash))
	if err != nil {
		t.Fatal(err)
	}
	var p core.Proposal
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	edit(&p.Delta.Modifies[0])
	p.ID = ""
	return accepted(t, h, &p)
}

func accepted(t *testing.T, h *changeHarness, p *core.Proposal) string {
	t.Helper()
	a, err := core.Accept(core.Open(h.root), p)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// leavesPassword makes a plan that sets the password one that does not name
// it, as a program that says nothing about the password has it.
func leavesPassword(m *core.Modification) {
	delete(m.Before, "password")
	delete(m.After, "password")
	m.BeforeSecrets = nil
}

// TestSendAgain_ApprovedBefore: an approval from before a page named the
// secret does not cover sending it again. It is refused only if the provider
// does not return the password.
func TestSendAgain_ApprovedBefore(t *testing.T) {
	for _, path := range []string{"password", ""} {
		h := unreturned(t, path, withPassword)
		id := editedPlan(t, h, note("two", withPassword), func(m *core.Modification) {
			if len(m.UnchangedSecrets) != 1 {
				t.Fatalf("%+v", m)
			}
			m.UnchangedSecrets = nil
		})
		if path != "" {
			refusedModify(t, h, id, "no value for password", "whoever approved this was not told that the secret db_password may be sent again", "Plan the change again")
			id = h.planApproved(t, note("two", withPassword))
		}
		if out := h.apply(t, id); out.Outcome != outcomeApplied || inAPI(t)["password"] != pwValue || inAPI(t)["note"] != "two" {
			t.Errorf("%+v", out.ApplyRecord)
		}
	}
}

// TestSendAgain_ProviderMadeIt: nobody has the value to send. The rest of the
// resource is modified, and every answer says that the value is not known.
func TestSendAgain_ProviderMadeIt(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_MAKES_KEY", "1")
	vaultApplied(t, h, change("add b", vault("create", nil)))
	t.Setenv("FAKEPROVIDER_UNRETURNED", "api_key")
	withConfigSearchDir(t, h.root)
	for _, by := range []string{"mcp", "cli"} {
		plan := h.plan(t, note(by, nil))
		if strings.Contains(plan.Render, "sends its secret again") {
			t.Errorf("the page names a secret:\n%s", plan.Render)
		}
		var said string
		if by == "mcp" {
			h.approve(t, plan.ApprovalURL)
			out := h.apply(t, plan.ProposalHash)
			if out.Outcome != outcomeApplied {
				t.Fatalf("%+v", out.ApplyRecord)
			}
			said = out.Note
		} else {
			out, err := runUbx(t, nil, "ship", plan.ProposalHash, "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--yes")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			said = out
		}
		saysAll(t, by, said, []string{"does not return it: " + vaultAddr + ": api_key", "could not send it"})
		ra := lastApply(t, h.root, plan.ProposalHash)
		if !reflect.DeepEqual(ra.NotKnown, []string{"api_key"}) || len(ra.SentAgainUnchanged) > 0 {
			t.Errorf("%+v", ra)
		}
		if held := inAPI(t); held["note"] != by || held["api_key"] == nil {
			t.Errorf("the provider has %v", held)
		}
		out, err := runUbx(t, nil, "why", plan.ProposalHash, "--ledger-dir", h.root)
		if err != nil || !strings.Contains(out, "does not return it: api_key") {
			t.Errorf("ubx why: %v\n%s", err, out)
		}
	}
}

// TestSendAgain_SetThoughComputed: the provider can make the value itself, but
// a change set it, so it is not the provider's to keep.
func TestSendAgain_SetThoughComputed(t *testing.T) {
	config := map[string]any{"api_key": ref("db_password")}
	h := vaultStack(t)
	created := vaultApplied(t, h, change("add b", vault("create", config)))
	editApply(t, h.root, created, func(b map[string]any) { delete(b, "secrets") })
	t.Setenv("FAKEPROVIDER_UNRETURNED", "api_key")
	refusedModify(t, h, h.planApproved(t, note("two", nil)), "no value for api_key", "The change has to set api_key as well, from a declared secret")
}

// TestSendAgain_Adopted: the password was there before ubx was, and no change
// has set it. Nobody can send it, but a change can set it.
func TestSendAgain_Adopted(t *testing.T) {
	h := adopted(t, `{"id":"vault-vault-b","name":"vault-b","note":"one","password":"By-hand-made-up"}`)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
	id := editedPlan(t, h, note("two", withPassword), leavesPassword)
	refusedModify(t, h, id, "no value for password", "The change has to set password as well, from a declared secret")

	// A revert can't set anything that did not drift.
	setInAPI(t, "note", "somebody's")
	refusedModify(t, h, accepted(t, h, scanProposal(t, h, "--propose", "revert")),
		"no value for password", "A revert can't set it, so plan a change that puts back what this one does and sets password as well")
}

// TestSendAgain_Revert: a revert sends the secret again too, and so says the
// page. The first one's secret has another value by then.
func TestSendAgain_Revert(t *testing.T) {
	h := unreturned(t, "password", map[string]any{"password": ref("db_password"), "note": "one"})
	setInAPI(t, "note", "somebody's")
	p := scanProposal(t, h, "--propose", "revert")
	page, err := core.RenderProposal(p)
	if err != nil || !strings.Contains(string(page), core.MaySendAgain+"\n      password  "+`{"$secret":{"name":"db_password"}}`) {
		t.Errorf("%v\n%s", err, page)
	}
	id := accepted(t, h, p)
	t.Setenv(pwVar, "Rotated-made-up-1")
	refusedModify(t, h, id, "the secret db_password has another value now", "A revert can't set it")
	t.Setenv(pwVar, pwValue)
	out := h.apply(t, id)
	if ra := lastApply(t, h.root, id); out.Outcome != outcomeApplied || len(ra.Secrets) > 0 || ra.SentAgainUnchanged["password"].SHA256 == "" {
		t.Errorf("%+v", ra)
	}
	if held := inAPI(t); held["note"] != "one" || held["password"] != pwValue {
		t.Errorf("the provider has %v", held)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
}

// TestSendAgain_AfterACrash: ubx stopped while the provider was asked, before
// the change was made or after. The next apply finds out which. If it was not
// made, the one after that sends it, and the password with it.
func TestSendAgain_AfterACrash(t *testing.T) {
	for _, made := range []bool{true, false} {
		for _, rotated := range []bool{true, false} {
			t.Run(map[bool]string{true: "made", false: "not made"}[made]+map[bool]string{true: ", rotated", false: ""}[rotated], func(t *testing.T) {
				h := unreturned(t, "password", map[string]any{"password": ref("db_password"), "note": "one"})
				id := vaultApplied(t, h, note("two", withPassword))
				editApply(t, h.root, id, func(b map[string]any) {
					b["transitions"] = b["transitions"].([]any)[:2]
					delete(b, "provider_result")
				})
				unseal(t, h.root, id)
				if !made {
					setInAPI(t, "note", "one")
				}
				if rotated {
					t.Setenv(pwVar, "Rotated-made-up-1")
				}
				out := h.apply(t, id)
				if !made {
					if out.Outcome != outcomeFailed || !strings.Contains(out.Note, "Calling apply again retries") {
						t.Errorf("%s: %s", out.Outcome, out.Note)
					}
					out = h.apply(t, id)
				}
				b, _ := json.Marshal(out)
				held := inAPI(t)
				if rotated && !made {
					if out.Outcome == outcomeApplied || held["note"] != "one" || held["password"] != pwValue || !strings.Contains(string(b), "has another value now") {
						t.Errorf("the provider has %v: %s", held, b)
					}
					t.Setenv(pwVar, pwValue)
					out, held = h.apply(t, id), inAPI(t)
				}
				if out.Outcome != outcomeApplied || held["note"] != "two" || held["password"] != pwValue {
					t.Errorf("%s, and the provider has %v: %s", out.Outcome, held, b)
				}
				if fp, refs := recordedPassword(t, h); !strings.Contains(fp, core.RedactedMarkerKey) || !strings.Contains(refs, "db_password") {
					t.Errorf("the ledger has %s from %s", fp, refs)
				}
			})
		}
	}
}

// adopted is b as somebody made it by hand, adopted while the provider still
// returned what it has.
func adopted(t *testing.T, held string) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"), held)
	acceptScan(t, h, "--lookup", `{"name":"vault-b"}`)
	return h
}

// acceptScan accepts the proposal that a scan of b writes.
func acceptScan(t *testing.T, h *changeHarness, more ...string) {
	t.Helper()
	accepted(t, h, scanProposal(t, h, more...))
}

func scanProposal(t *testing.T, h *changeHarness, more ...string) *core.Proposal {
	t.Helper()
	out := filepath.Join(t.TempDir(), "proposal.json")
	msg, err := runUbx(t, nil, append([]string{"scan", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments", "--type", "fake_vault", "--name", "b", "--out", out}, more...)...)
	raw, rerr := os.ReadFile(out)
	if rerr != nil {
		t.Fatalf("%v\n%s", err, msg)
	}
	var p core.Proposal
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return &p
}
