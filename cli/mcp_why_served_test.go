package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// The served why tool (UBI-307). Each test is named for what the tool's
// description claims, so a claim with no test is visible by its absence.

func (h *changeHarness) why(t *testing.T, args map[string]any) whyServedJSON {
	t.Helper()
	if _, ok := args["stack"]; !ok {
		args["stack"] = "payments"
	}
	var out whyServedJSON
	callToolJSON(t, h.session, "why", args, &out)
	return out
}

// approve does what the human does on the page: open it, submit the form.
func (h *changeHarness) approve(t *testing.T, approvalURL string) string {
	t.Helper()
	_, body := getPage(t, approvalURL)
	rh, token, _ := formOf(t, body)
	if status, b := postApproval(t, approvalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil); status != http.StatusSeeOther {
		t.Fatalf("approval POST status %d:\n%s", status, b)
	}
	return rh
}

// serveLedger gives a hand-written ledger the .ubx/config a served stack
// needs and connects a server to it.
func serveLedger(t *testing.T, root, stack string) *changeHarness {
	t.Helper()
	writeConfig(t, root, `stack = "`+stack+`"

[provider]
path = "`+fakeProviderBinary+`"
`)
	return newChangeHarnessFor(t, root, "")
}

// verifyNoteFor is what `ubx verify --json` says about one acceptance, so a
// test can hold why's check_detail to it: the checks are verify's own.
func verifyNoteFor(t *testing.T, root, id string) acceptanceCheckJSON {
	t.Helper()
	out, _ := runUbx(t, nil, "verify", "--ledger", root, "--json")
	var v verifyJSON
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("ubx verify --json: %v\n%s", err, out)
	}
	for _, c := range v.Acceptance.Checks {
		if c.ProposalID == id {
			return c
		}
	}
	t.Fatalf("ubx verify reports no check for %s:\n%s", id, out)
	return acceptanceCheckJSON{}
}

// TestMCPWhy_PendingThenApproved: a plan at the gate is pending, with the
// approval_url plan returned and no records, by full hash or by prefix.
// Once the human approves on the page it is approved, by the loopback
// check verify runs, and the address it created answers the same.
func TestMCPWhy_PendingThenApproved(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)

	for _, subject := range []string{p.ProposalHash, p.ProposalHash[:12]} {
		w := h.why(t, map[string]any{"subject": subject})
		if w.Verdict != verdictPending || w.ApprovalURL != p.ApprovalURL || len(w.Records) != 0 || w.Subject.Proposal != p.ProposalHash {
			t.Fatalf("why %s before approval: %+v", subject, w)
		}
		if !w.ChainIntact {
			t.Fatalf("chain_intact false on a fresh ledger: %+v", w)
		}
	}

	rh := h.approve(t, p.ApprovalURL)
	w := h.why(t, map[string]any{"subject": p.ProposalHash})
	if w.Verdict != verdictApproved || w.ApprovalURL != "" || len(w.Records) != 1 {
		t.Fatalf("why after approval: %+v", w)
	}
	r := w.Records[0]
	if r.Check != checkVerified || r.Acceptance == nil || r.Acceptance.Method != core.MethodLoopback || r.Acceptance.RenderedHash != rh {
		t.Fatalf("record after approval: %+v", r)
	}
	if v := verifyNoteFor(t, h.root, p.ProposalHash); r.CheckDetail != v.Note || r.Outcome != v.Outcome {
		t.Fatalf("check_detail %q (%s) is not what ubx verify says: %q (%s)", r.CheckDetail, r.Outcome, v.Note, v.Outcome)
	}
	if r.Applied != nil {
		t.Fatalf("an approved but unapplied change reports an apply: %+v", r.Applied)
	}

	var applied applyJSON
	callToolJSON(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": p.ProposalHash}, &applied)

	w = h.why(t, map[string]any{"subject": "payments.fake_widget.b"})
	if w.Verdict != verdictApproved || w.Subject.Address != "payments.fake_widget.b" || len(w.Records) != 1 {
		t.Fatalf("why address: %+v", w)
	}
	if a := w.Records[0].Applied; a == nil || a.Outcome != "applied" || a.FinishedAt == "" {
		t.Fatalf("applied = %+v", w.Records[0].Applied)
	}
	var name *whyServedAttribute
	for i := range w.Attributes {
		if w.Attributes[i].Path == "name" {
			name = &w.Attributes[i]
		}
	}
	if name == nil || string(name.Value) != `"widget-b"` || name.SetBy == nil || *name.SetBy != 0 {
		t.Fatalf("attributes do not point name at the record that set it: %+v", w.Attributes)
	}

	for _, attr := range []string{"name", "config.name"} {
		w = h.why(t, map[string]any{"subject": "payments.fake_widget.b", "attribute": attr})
		if w.Verdict != verdictApproved || len(w.Attributes) != 1 || w.Attributes[0].Path != "name" {
			t.Fatalf("why attribute %s: %+v", attr, w)
		}
	}
	if msg := callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": "payments.fake_widget.b", "attribute": "nope"}); !strings.Contains(msg, "no current attribute") {
		t.Fatalf("unknown attribute: %s", msg)
	}
}

// TestMCPWhy_LocalIsNotReverifiable: an acceptance from `ubx accept` names
// its approver and carries nothing to check it against.
func TestMCPWhy_LocalIsNotReverifiable(t *testing.T) {
	h := newChangeHarness(t)
	w := h.why(t, map[string]any{"subject": h.addr})
	if w.Verdict != verdictNotReverifiable || len(w.Records) != 1 {
		t.Fatalf("why on a locally accepted adoption: %+v", w)
	}
	r := w.Records[0]
	if r.Check != checkConvenience || r.Acceptance.Method != "local" || r.Kind != core.KindAdoption {
		t.Fatalf("record: %+v", r)
	}
	if v := verifyNoteFor(t, h.root, r.Proposal); r.CheckDetail != v.Note {
		t.Fatalf("check_detail %q is not ubx verify's %q", r.CheckDetail, v.Note)
	}
}

// TestMCPWhy_FailedWhenTheRenderNoLongerMatches: the page the human
// approved was changed after approval, so the acceptance does not hold.
func TestMCPWhy_FailedWhenTheRenderNoLongerMatches(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	rh := h.approve(t, p.ApprovalURL)
	stored := filepath.Join(h.root, "ledger", "rendered", rh+".render")
	if err := os.WriteFile(stored, []byte("a different page\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := h.why(t, map[string]any{"subject": p.ProposalHash})
	if w.Verdict != verdictFailed || w.Records[0].Check != checkFailed || !w.ChainIntact {
		t.Fatalf("why on a tampered render: %+v", w)
	}
	v := verifyNoteFor(t, h.root, p.ProposalHash)
	if w.Records[0].CheckDetail != v.Note || w.Records[0].Outcome != v.Outcome || v.OK {
		t.Fatalf("why says %q (%s), ubx verify says %q (%s, ok=%v)", w.Records[0].CheckDetail, w.Records[0].Outcome, v.Note, v.Outcome, v.OK)
	}
}

// TestMCPWhy_BrokenChainIsFailed: an entry edited after it was written
// makes every answer failed, whatever the subject's own record says.
func TestMCPWhy_BrokenChainIsFailed(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	h.approve(t, p.ApprovalURL)
	path := filepath.Join(h.root, "ledger", "proposals", p.ProposalHash+".prop.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(raw, []byte("add widget b"), []byte("add widget x"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	// The adopted fixture's own record is untouched, and still reads as
	// failed: the chain it sits in does not verify. So does a prefix,
	// which cannot be expanded over a chain the ledger will not read.
	for _, subject := range []string{p.ProposalHash, h.addr, p.ProposalHash[:12]} {
		w := h.why(t, map[string]any{"subject": subject})
		if w.ChainIntact || w.Verdict != verdictFailed || len(w.Findings) == 0 || len(w.Records) != 0 || !strings.Contains(w.VerdictWhy, "chain is broken") {
			t.Fatalf("why %s on a broken chain: %+v", subject, w)
		}
		if w.Findings[0].ProposalID != p.ProposalHash {
			t.Fatalf("finding does not name the altered entry: %+v", w.Findings)
		}
	}
}

// TestMCPWhy_UnapprovedPlans: a plan the ledger has moved past, or one
// that is not what it was when it was made, can never be approved, and is not pending.
func TestMCPWhy_UnapprovedPlans(t *testing.T) {
	h := newChangeHarness(t)
	first := h.plan(t, createWidgetB)
	second := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}}},
	})
	h.approve(t, second.ApprovalURL)
	w := h.why(t, map[string]any{"subject": first.ProposalHash})
	if w.Verdict != verdictUnapproved || w.ApprovalURL != "" || !strings.Contains(w.VerdictWhy, "moved past") {
		t.Fatalf("why on a stale plan: %+v", w)
	}

	third := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget d"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "d", "op": "create", "config": map[string]any{"name": "widget-d"}}},
	})
	h.corrupt(t, third.ProposalHash, "widget-d", "widget-x")
	w = h.why(t, map[string]any{"subject": third.ProposalHash})
	if w.Verdict != verdictUnapproved || !strings.Contains(w.VerdictWhy, "edited or corrupted") {
		t.Fatalf("why on a tampered plan: %+v", w)
	}
}

// TestMCPWhy_RefusesAliasesAndBadSubjects: aliases are never resolved
// (Q-6), and a subject is checked against the stack it is asked about.
func TestMCPWhy_RefusesAliasesAndBadSubjects(t *testing.T) {
	h := newChangeHarness(t)
	cases := map[string]map[string]any{
		"Aliases are not accepted": {"subject": "prod-rollback"},
		"too short":                {"subject": "abc"},
		"no proposal or pending":   {"subject": strings.Repeat("e", 64)},
		"not \"payments\"":         {"subject": "other.fake_widget.a"},
		"proposal":                 {"subject": strings.Repeat("e", 64), "attribute": "name"},
		"touches":                  {"subject": "payments.fake_widget.never"},
	}
	for want, args := range cases {
		args["stack"] = "payments"
		if msg := callToolError(t, h.session, "why", args); !strings.Contains(msg, want) {
			t.Errorf("why %v: error does not say %q:\n%s", args, want, msg)
		}
	}
}

// TestMCPWhy_RemovedMethodsFixture is UBI-300's fixture as a why test:
// pr_merge and pr_review records read as removed_method, with verify's
// own sentence, their approvers kept, and never as verified.
func TestMCPWhy_RemovedMethodsFixture(t *testing.T) {
	dir, mergeID, reviewID := writeRemovedMethodLedger(t)
	h := serveLedger(t, dir, "demo")
	for id, want := range map[string]whyServedAcceptance{
		mergeID:  {Method: "pr_merge", Approvers: []string{"roozbeh", "alice"}, Platform: "github", PRNumber: 42, MergeSHA: "8c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d"},
		reviewID: {Method: "pr_review", Approvers: []string{"bob"}, Platform: "gitlab", PRNumber: 7, ReviewComment: "LGTM, matches the runbook"},
	} {
		w := h.why(t, map[string]any{"stack": "demo", "subject": id})
		if w.Verdict != verdictNotReverifiable || !w.ChainIntact || len(w.Records) != 1 {
			t.Fatalf("why %s: %+v", id, w)
		}
		r := w.Records[0]
		if r.Check != checkRemovedMethod || !reflect.DeepEqual(*r.Acceptance, want) {
			t.Fatalf("record %s: %+v", id, r)
		}
		if v := verifyNoteFor(t, dir, id); r.CheckDetail != v.Note || !v.RemovedMethod {
			t.Fatalf("check_detail %q is not ubx verify's %q", r.CheckDetail, v.Note)
		}
		if !strings.Contains(w.VerdictWhy, "removed method") {
			t.Fatalf("verdict_detail does not mark the method removed: %s", w.VerdictWhy)
		}
	}
	// Neither create was ever applied, so no record
	// touches the address yet: the proposal is the subject to ask about.
	if msg := callToolError(t, h.session, "why", map[string]any{"stack": "demo", "subject": "demo.fake_widget.queue"}); !strings.Contains(msg, "has not taken effect: its outcome is not_applied") {
		t.Fatalf("why on an address whose create never applied: %s", msg)
	}
}

// TestMCPWhy_HCLBlueprintFixture is UBI-301's fixture as a why test: a
// .ubx.hcl blueprint call's provenance reads as recorded, on the resource
// it produced, and is not marked as carried forward.
func TestMCPWhy_HCLBlueprintFixture(t *testing.T) {
	dir, id := writeHCLCallLedger(t)
	h := serveLedger(t, dir, "demo")
	w := h.why(t, map[string]any{"stack": "demo", "subject": "demo.fake_widget.primary"})
	if w.Verdict != verdictNotReverifiable || len(w.Records) != 1 || w.Records[0].Proposal != id || w.Records[0].Check != checkConvenience {
		t.Fatalf("why on the .ubx.hcl entry: %+v", w)
	}
	var bp []whyServedSource
	for _, s := range w.Records[0].Sources {
		if s.Kind == "blueprint" {
			bp = append(bp, s)
		}
	}
	if len(bp) != 1 || bp[0].Address != "demo.fake_widget.primary" || bp[0].DeclaredSource != "/srv/blueprints/platform" ||
		bp[0].DeclaredArgs["primary_name"] != "widget-from-hcl" || bp[0].CarriedForward != nil {
		t.Fatalf("blueprint provenance on the address: %+v", w.Records[0].Sources)
	}
	if !strings.Contains(w.Words["blueprint"], "nobody approved the blueprint itself") {
		t.Errorf("words: %v", w.Words)
	}
	// As a proposal, both resources' sources are listed.
	w = h.why(t, map[string]any{"stack": "demo", "subject": id[:8]})
	n := 0
	for _, s := range w.Records[0].Sources {
		if s.Kind == "blueprint" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("proposal subject lists %d blueprint sources, want 2: %+v", n, w.Records[0].Sources)
	}
}

const dialogueEntry = `{
  "schema_version": 2, "id": "ID", "stack": "demo", "parent": "", "kind": "change",
  "intent": {"summary": "queue, from a chat", "sources": [{"kind": "dialogue", "ref": "REF", "content_hash": "HASH"}]},
  "delta": {"creates": [{"stack": "demo", "type": "fake_widget", "name": "chat", "config": {"name": "from-chat"}}]},
  "resolution": {"resolved_at": "2026-08-01T09:00:00Z"},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-08-01T09:05:00Z"},
  "status": "accepted"
}`

const dialogueFile = `{"schema_version": 1, "stack": "demo", "adapter": "claude", "model": "m", "started_at": "2026-08-01T08:50:00Z",
 "turns": [{"text": "I need a queue for payments", "at": "2026-08-01T08:50:00Z"}, {"text": "yes, one is enough", "at": "2026-08-01T08:52:00Z"}],
 "draft": null}`

// TestMCPWhy_DialogueSourcedRecord: a record from `ubx chat` carries the
// conversation, and only while the file still matches what was approved.
func TestMCPWhy_DialogueSourcedRecord(t *testing.T) {
	sum := sha256.Sum256([]byte(dialogueFile))
	hash := "sha256:" + hex.EncodeToString(sum[:])
	ref := filepath.Join("dialogues", hex.EncodeToString(sum[:])+".dlg.json")

	dir := t.TempDir()
	entry := strings.NewReplacer("REF", ref, "HASH", hash).Replace(dialogueEntry)
	id := writeHandWrittenEntry(t, dir, entry, "2026-08-01T09:06:00Z", "chat")
	if err := os.MkdirAll(filepath.Join(dir, "dialogues"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ref), dialogueFile)
	h := serveLedger(t, dir, "demo")

	w := h.why(t, map[string]any{"stack": "demo", "subject": "demo.fake_widget.chat"})
	d := w.Records[0].Dialogue
	if w.Records[0].Proposal != id || d == nil || d.Status != dialogueRead || d.Conversation == nil ||
		len(d.Conversation.Turns) != 2 || d.Conversation.Turns[0].Text != "I need a queue for payments" {
		t.Fatalf("dialogue on the record: %+v", d)
	}

	writeFile(t, filepath.Join(dir, ref), strings.Replace(dialogueFile, "one is enough", "make it two", 1))
	w = h.why(t, map[string]any{"stack": "demo", "subject": id})
	if d := w.Records[0].Dialogue; d == nil || d.Status != dialogueHashMismatch || d.Conversation != nil {
		t.Fatalf("an edited dialogue file is still offered: %+v", d)
	}

	os.Remove(filepath.Join(dir, ref))
	w = h.why(t, map[string]any{"stack": "demo", "subject": id})
	if d := w.Records[0].Dialogue; d == nil || d.Status != dialogueMissing {
		t.Fatalf("missing dialogue file: %+v", d)
	}

	// A ref outside the stack root is not opened at all.
	outside := &core.Proposal{Intent: core.Intent{Sources: []core.IntentSource{{Kind: core.SourceKindDialogue, Ref: "../elsewhere.dlg.json", ContentHash: hash}}}}
	if d := servedDialogue(inDir(dir), outside); d == nil || d.Status != dialogueOutsideRoot {
		t.Fatalf("ref outside the root: %+v", d)
	}

	// Nor is a file of the directory that the server runs in, for a stack that
	// has none of its own.
	writeFile(t, filepath.Join(dir, ref), dialogueFile)
	t.Chdir(dir)
	inside := &core.Proposal{Intent: core.Intent{Sources: []core.IntentSource{{Kind: core.SourceKindDialogue, Ref: ref, ContentHash: hash}}}}
	if d := servedDialogue(inDir(dir), inside); d == nil || d.Conversation == nil {
		t.Fatalf("the dialogue is not read here: %+v", d)
	}
	if d := servedDialogue(ledgerPlace{address: remoteAddress}, inside); d == nil || d.Status != dialogueMissing || d.Conversation != nil {
		t.Fatalf("for a ledger in a store: %+v", d)
	}
}

// TestMCPWhy_RestoreCarriesBlueprintSourceForward is the UBI-307 comment's
// criterion. A pre-ADR-0008 blueprint entry is restored after the
// resource was changed by hand. The restore's resource source is the
// blueprint one, carried from the head it restored, and why says so and
// names the entry that recorded the blueprint call: not this restore, and
// not the restored head, which here is a later, unrelated entry.
func TestMCPWhy_RestoreCarriesBlueprintSourceForward(t *testing.T) {
	requireHermeticSandbox(t)
	dir := t.TempDir()
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	blueprintEntry := writeHandWrittenEntry(t, ledgerDir, restoreProvBlueprintEntry, "2026-09-14T10:06:00Z", "a")
	targetHead := resolveAcceptShip(t, dir, ledgerDir, env, `{
  "schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
  "intent": {"summary": "an unrelated widget"},
  "resources": [{"type": "fake_widget", "name": "z", "op": "create", "config": {"name": "widget-z"}}]
}`, "create-z")
	resolveAcceptShip(t, dir, ledgerDir, env, restoreProvDestroyIntent, "destroy-a", "--confirm-destroys")
	resolveAcceptShip(t, dir, ledgerDir, env, restoreProvRecreateIntent, "recreate-a-v2")

	restoreID := planRestoreOf(t, ledgerDir, targetHead)
	if out, err := runUbx(t, env, "ship", restoreID, "--yes", "--provider", fakeProviderBinary, "--ledger", ledgerDir); err != nil {
		t.Fatalf("ubx ship (restore): %v\n%s", err, out)
	}

	h := serveLedger(t, ledgerDir, "payments")
	w := h.why(t, map[string]any{"subject": "payments.fake_widget.a"})
	if len(w.Records) < 4 || w.Records[0].Proposal != restoreID {
		t.Fatalf("newest record is not the restore: %+v", w.Records)
	}
	var carried *whyServedSource
	sawRestore := false
	for i, s := range w.Records[0].Sources {
		switch s.Kind {
		case "restore":
			sawRestore = s.Ref == targetHead && s.Address == ""
		case "blueprint":
			carried = &w.Records[0].Sources[i]
		}
	}
	if !sawRestore || carried == nil || carried.CarriedForward == nil {
		t.Fatalf("restore record sources: %+v", w.Records[0].Sources)
	}
	cf := carried.CarriedForward
	if cf.ByRestore != restoreID || cf.RestoredHead != targetHead || cf.From != blueprintEntry {
		t.Fatalf("carried_forward = %+v, want by %s from head %s, recorded by %s", cf, restoreID, targetHead, blueprintEntry)
	}
	for _, want := range []string{"carried forward by restore " + restoreID, "recorded by " + blueprintEntry, "did not run a blueprint"} {
		if !strings.Contains(cf.Note, want) {
			t.Fatalf("note does not say %q: %s", want, cf.Note)
		}
	}

	// The blueprint entry's own source is its own, not carried.
	last := w.Records[len(w.Records)-1]
	if last.Proposal != blueprintEntry {
		t.Fatalf("oldest record is %s, want the blueprint entry %s", last.Proposal, blueprintEntry)
	}
	for _, s := range last.Sources {
		if s.CarriedForward != nil {
			t.Fatalf("the blueprint entry's own source is marked carried: %+v", s)
		}
	}
}

// TestMCPWhy_DescriptionStaysTrue pins the claims in the description to
// the constants the tool returns, so renaming a verdict fails here.
func TestMCPWhy_DescriptionStaysTrue(t *testing.T) {
	for _, s := range []string{verdictApproved, verdictPending, verdictDeclined, verdictUnapproved, verdictNotReverifiable, verdictFailed,
		"approval_url", "chain_intact", "set_by", "aliases are not accepted", "`ubx verify`", "writes nothing"} {
		if !strings.Contains(whyServedToolDescription, s) {
			t.Errorf("description no longer mentions %q", s)
		}
	}
}

const driftAdoptionEntry = `{
  "schema_version": 2, "id": "ID", "stack": "demo", "parent": "", "kind": "adoption",
  "intent": {"summary": "adopt w"},
  "delta": {"creates": [{"stack": "demo", "type": "fake_widget", "name": "w", "state": {"id": "w-1", "name": "w", "size": 1}}]},
  "resolution": {"resolved_at": "2026-08-01T09:00:00Z", "inputs": [{"kind": "live_state", "resource": "demo.fake_widget.w", "observed_hash": "sha256:01"}]},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-08-01T09:05:00Z"},
  "status": "accepted"
}`

const driftAdoptEntry = `{
  "schema_version": 2, "id": "ID", "stack": "demo", "parent": "PARENT", "kind": "drift_adopt",
  "intent": {"summary": "w was resized in the console", "sources": [
    {"kind": "cloudtrail", "event_id": "e-1", "event_name": "ResizeWidget", "event_time": "2026-08-02T08:00:00Z", "actor_arn": "arn:aws:iam::1:user/dana"}
  ]},
  "delta": {"modifies": [{"target": {"stack": "demo", "type": "fake_widget", "name": "w"}, "before": {"size": 1}, "after": {"size": 2}}]},
  "resolution": {"resolved_at": "2026-08-02T09:00:00Z", "inputs": [{"kind": "live_state", "resource": "demo.fake_widget.w", "observed_hash": "sha256:02"}]},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 0, "modifies": 1, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-08-02T09:05:00Z"},
  "status": "accepted"
}`

// TestMCPWhy_DriftAttribution: a drift record carries who the audit log
// says made the change, and the attribute it moved points at it.
func TestMCPWhy_DriftAttribution(t *testing.T) {
	dir := t.TempDir()
	adopted := writeHandWrittenEntry(t, dir, driftAdoptionEntry, "2026-08-01T09:06:00Z")
	drift := writeHandWrittenEntry(t, dir, strings.Replace(driftAdoptEntry, "PARENT", adopted, 1), "2026-08-02T09:06:00Z")
	h := serveLedger(t, dir, "demo")

	w := h.why(t, map[string]any{"stack": "demo", "subject": "demo.fake_widget.w"})
	if len(w.Records) != 2 || w.Records[0].Proposal != drift || w.Records[1].Proposal != adopted {
		t.Fatalf("records: %+v", w.Records)
	}
	if a := w.Records[0].Attribution; a == nil || len(a.Actors) != 1 || a.Actors[0] != "arn:aws:iam::1:user/dana" {
		t.Fatalf("drift attribution: %+v", w.Records[0].Attribution)
	}
	if w.Records[1].Attribution != nil {
		t.Fatalf("an adoption reports drift attribution: %+v", w.Records[1].Attribution)
	}
	setBy := map[string]int{}
	for _, a := range w.Attributes {
		if a.SetBy != nil {
			setBy[a.Path] = *a.SetBy
		}
	}
	if setBy["size"] != 0 || setBy["name"] != 1 {
		t.Fatalf("set_by = %v, want size from the drift record (0) and name from the adoption (1)", setBy)
	}
	w = h.why(t, map[string]any{"stack": "demo", "subject": "demo.fake_widget.w", "attribute": "size"})
	if w.Verdict != verdictNotReverifiable || !strings.Contains(w.VerdictWhy, "roozbeh") {
		t.Fatalf("why size: %+v", w)
	}
}
