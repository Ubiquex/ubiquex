package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-406, ADR 0024: a provider is asked about a modify while it is planned, and
// again before it is sent. FAKEPROVIDER_FIXED and FAKEPROVIDER_PLAN_MODE are in
// provider/internal/fakeprovider/cloud.go.

func linesOf(t *testing.T, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// started is how many processes of the provider have answered something.
func started(t *testing.T) int {
	t.Helper()
	ids := map[string]bool{}
	for _, line := range linesOf(t, "calls") {
		_, id, _ := strings.Cut(line, " ")
		ids[id] = true
	}
	return len(ids)
}

// needsNew fails unless said names path and what to do.
func needsNew(t *testing.T, said, path string) {
	t.Helper()
	saysAll(t, "the refusal", said, []string{"payments.fake_mixed.b can't be changed at " + path + ": ", "plan the destroy", "plan the create"})
}

// nothingWaits fails if a plan of the stack can be approved, on the page or as a file.
func (c cloud) nothingWaits(t *testing.T) {
	t.Helper()
	if waiting := c.served.byName["payments"].waitingPlans(t); len(waiting) > 0 {
		t.Errorf("%d plans wait", len(waiting))
	}
	if files, _ := filepath.Glob(filepath.Join(c.root, ".ubx", "plans", "*")); len(files) > 0 {
		t.Errorf("plan files: %v", files)
	}
}

// TestPlanAhead_FixedAtCreation: every way to a change of what is fixed at creation
// is refused while it is planned, and nothing waits for an approval. What the
// provider names and the change leaves alone doesn't matter.
func TestPlanAhead_FixedAtCreation(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	config := obj{"name": "b", "zone": "z9", "options": obj{"note": "on", "size": 7}}
	first := c.create(t, config)
	p, _ := c.modify(t, obj{"name": "b", "zone": "z8", "options": obj{"note": "on", "size": 7}})
	c.applied(t, p)
	t.Setenv("FAKEPROVIDER_FIXED", "name,zone,options.size")

	change := c.args("modify", obj{"name": "b", "zone": "z7", "options": obj{"note": "on", "size": 8}})
	needsNew(t, callToolError(t, c.session, "plan", planArgs("payments", change)), "options.size, zone")
	needsNew(t, callToolError(t, c.session, "plan", restoreArgs(first)), "zone")
	taken := c.args("modify", obj{"name": "b", "options": obj{"note": "on", "size": nil}})
	needsNew(t, callToolError(t, c.session, "plan", planArgs("payments", taken)), "options.size")
	c.setHeld(t, "zone", "theirs")
	undo := callToolError(t, c.session, "plan", reconcileArgs(c.addr, "undo"))
	needsNew(t, undo, "zone")
	saysAll(t, "the refusal of undo", undo, []string{"action keep"})
	c.nothingWaits(t)

	intent := filepath.Join(t.TempDir(), "change.json")
	doc := map[string]any{"kind": "ubx:intent/v1", "schema_version": 1, "stack": "payments"}
	for k, v := range change {
		doc[k] = v
	}
	writeFile(t, intent, jsonOf(t, doc))
	for _, command := range []string{"plan", "resolve"} {
		_, err := runUbx(t, nil, command, intent, "--ledger", c.root)
		requireExitCode(t, err, 2, "")
		needsNew(t, err.Error(), "options.size, zone")
	}
	_, err := runUbx(t, nil, "scan", "--type", c.typ, "--name", "b", "--ledger", c.root, "--no-attribution", "--propose", "revert")
	requireExitCode(t, err, 2, "")
	needsNew(t, err.Error(), "zone")
	c.nothingWaits(t)

	// With both proposals there is still the one that keeps it.
	out, _ := runUbx(t, nil, "scan", "--type", c.typ, "--name", "b", "--ledger", c.root, "--no-attribution", "--propose", "both")
	saysAll(t, "the scan", out, []string{"drift_adopt"})

	c.setHeld(t, "zone", "z8")
	p, _ = c.modify(t, obj{"name": "b", "note": "new", "options": obj{"note": "too"}})
	if strings.Contains(p.Render+p.Next, "could not be asked") {
		t.Errorf("it says that nobody asked:\n%s\n%s", p.Next, p.Render)
	}
	c.applied(t, p)
}

// TestPlanAhead_AtTheApply: a plan that was approved before the provider said that
// it needs a new resource sends nothing. Neither does one that the provider refuses,
// or gives no answer about, or whose resource has changed.
func TestPlanAhead_AtTheApply(t *testing.T) {
	for name, tc := range map[string]struct {
		env, value string
		held       bool
		says       []string
	}{
		"a new resource": {"FAKEPROVIDER_FIXED", "zone", false, []string{"payments.fake_mixed.b can't be changed at zone", "Nothing was sent"}},
		"refused":        {"FAKEPROVIDER_PLAN_MODE", "refuse", false, []string{"the provider refuses this change, and nothing was sent", "can't be changed yet"}},
		"no answer":      {"FAKEPROVIDER_PLAN_MODE", "fail", false, []string{"ask the provider about this change"}},
		"changed since":  {"FAKEPROVIDER_FIXED", "zone", true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := cloudStack(t, "fake_mixed")
			c.create(t, obj{"name": "b", "zone": "z9"})
			p, _ := c.modify(t, obj{"name": "b", "zone": "z8", "plain": []any{obj{"text": "x", "token": ref("db_password")}}})
			c.approveAll(t, p)
			sent := len(linesOf(t, "asked.jsonl"))
			t.Setenv(tc.env, tc.value)
			if tc.held {
				c.setHeld(t, "zone", "theirs")
			}
			out := c.apply(t, p.ProposalHash)
			said := jsonOf(t, out)
			if out.Outcome == outcomeApplied {
				t.Errorf("it was applied: %s", said)
			}
			saysAll(t, "the apply", said, tc.says)
			if strings.Contains(said, pwValue) {
				t.Errorf("a secret is in it: %s", said)
			}
			if n := len(linesOf(t, "asked.jsonl")); n != sent {
				t.Errorf("the provider was asked for %d changes", n-sent)
			}
		})
	}
}

// TestPlanAhead_NotAsked: a provider that gives no answer while a change is planned,
// or that needs a secret that isn't set, doesn't stop the plan. The page and next
// say that it wasn't asked, and nothing of what it said.
func TestPlanAhead_NotAsked(t *testing.T) {
	says := func(t *testing.T, p planJSON) {
		t.Helper()
		for what, text := range map[string]string{"the page": p.Render, "next": p.Next} {
			saysAll(t, what, text, []string{core.WhyNotAsked})
			if strings.Contains(text, "fakeprovider: no answer") {
				t.Errorf("%s has what the provider said: %s", what, text)
			}
		}
	}
	t.Run("no answer", func(t *testing.T) {
		c := cloudStack(t, "fake_mixed")
		c.create(t, obj{"name": "b", "zone": "z9"})
		t.Setenv("FAKEPROVIDER_PLAN_MODE", "fail")
		p, _ := c.modify(t, obj{"name": "b", "zone": "z8"})
		says(t, p)
		c.setHeld(t, "zone", "theirs")
		callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "undo"), &p)
		says(t, p)
	})
	t.Run("a secret that isn't set", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("FAKEPROVIDER_MODE", "cloud-v6")
		t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
		t.Setenv(pwVar, pwValue)
		withSettings(t, root, "payments", secrets("db_password"), func(s *core.StackSettings) {
			for i := range s.Providers {
				s.Providers[i].Config = core.ProviderSettings{"token": obj{"$secret": obj{"name": "db_password"}}}
			}
		})
		c := cloud{newChangeHarnessFor(t, root, "payments.fake_mixed.b"), "fake_mixed"}
		c.create(t, obj{"name": "b", "zone": "z9"})
		t.Setenv("FAKEPROVIDER_FIXED", "zone")
		needsNew(t, callToolError(t, c.session, "plan", planArgs("payments", c.args("modify", obj{"name": "b", "zone": "z8"}))), "zone")
		if err := os.Unsetenv(pwVar); err != nil {
			t.Fatal(err)
		}
		p, _ := c.modify(t, obj{"name": "b", "zone": "z8"})
		says(t, p)
		if len(p.SecretsNotSet) != 1 {
			t.Errorf("secrets_not_set: %v", p.SecretsNotSet)
		}
	})
}

// TestPlanAhead_Secrets: no value of a secret is read or sent while a change is
// planned, and a provider that doesn't like what stands for one refuses nothing. A
// secret that a change sets may have the value that is there, so nothing is said
// about it before the apply.
func TestPlanAhead_Secrets(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	config := obj{"name": "b", "named": []any{obj{"name": "x", "token": ref("db_password")}, obj{"name": "y", "token": ref("other")}}}
	c.create(t, config)
	config["note"] = "new"
	config["named"] = []any{obj{"name": "x", "token": ref("other")}, obj{"name": "y", "token": ref("other")}}

	t.Setenv("FAKEPROVIDER_PLAN_MODE", "refuse")
	p, _ := c.modify(t, config)
	saysAll(t, "next", p.Next, []string{core.WhyNotAsked})

	t.Setenv("FAKEPROVIDER_PLAN_MODE", "")
	t.Setenv("FAKEPROVIDER_FIXED", "named")
	p, _ = c.modify(t, config)
	if strings.Contains(p.Next, core.WhyNotAsked) {
		t.Errorf("next: %s", p.Next)
	}
	for _, line := range linesOf(t, "planned.jsonl") {
		if strings.Contains(line, pwValue) || strings.Contains(line, otherValue) || strings.Contains(line, "$") {
			t.Errorf("the provider was asked about %s", line)
		}
	}
	config["named"] = []any{obj{"name": "x", "token": ref("db_password"), "note": "n"}, obj{"name": "y", "token": ref("other")}}
	needsNew(t, callToolError(t, c.session, "plan", planArgs("payments", c.args("modify", config))), "named")
	if all := everyFile(t, c.root); strings.Contains(all, pwValue) {
		t.Error("the stack's directory has a value")
	}
}

// TestPlanAhead_StartedOnce: a provider that was started for its schema is the one
// that is asked, and an undo asks the one that read the resource.
func TestPlanAhead_StartedOnce(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, obj{"name": "b", "zone": "z9"})
	once := func(what string, do func()) {
		t.Helper()
		before := started(t)
		do()
		if n := started(t) - before; n != 1 {
			t.Errorf("%s started the provider %d times", what, n)
		}
	}
	intent := filepath.Join(t.TempDir(), "change.json")
	writeFile(t, intent, `{"kind":"ubx:intent/v1","schema_version":1,"stack":"payments","intent":{"summary":"s"},"resources":[{"type":"fake_mixed","name":"b","op":"modify","config":{"name":"b","zone":"z8"}}]}`)
	once("ubx plan", func() {
		if _, err := runUbx(t, nil, "plan", intent, "--ledger", c.root); err != nil {
			t.Fatal(err)
		}
	})
	once("a plan with the schema that was kept", func() { c.modify(t, obj{"name": "b", "zone": "z8"}) })
	c.setHeld(t, "zone", "theirs")
	once("undo", func() {
		var p planJSON
		callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "undo"), &p)
	})
}
