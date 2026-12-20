package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// UBI-329: the plan tool applies an intent's overrides before Resolve, in
// the order `ubx plan` does. It used to decode them and drop them, so the
// proposal the human approved was not the change the agent asked for, and
// neither was told.

// overrideIntent creates fake_widget.target named original-name, with
// overrides appended as given.
func overrideIntent(overrides ...map[string]any) map[string]any {
	ov := make([]any, 0, len(overrides))
	for _, o := range overrides {
		ov = append(ov, o)
	}
	return map[string]any{
		"intent": map[string]any{"summary": "a widget whose name an override replaces"},
		"resources": []any{map[string]any{
			"type": "fake_widget", "name": "target", "op": "create",
			"config": map[string]any{"name": "original-name"},
		}},
		"overrides": ov,
	}
}

// planSession serves root alone, with an approval page, so plan runs.
func planSession(t *testing.T, root string) *mcp.ClientSession {
	t.Helper()
	served, err := loadServedSet([]string{root}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	return connectServed(t, served)
}

// An override's value is in the proposal, and in the render the human is
// shown, in place of the resource's own.
func TestMCPPlan_OverrideIsInTheProposal(t *testing.T) {
	root, _ := servedFixtureStack(t)
	session := planSession(t, root)

	var out planJSON
	callToolJSON(t, session, "plan", map[string]any{"stack": "payments", "intent": overrideIntent(map[string]any{
		"address": "payments.fake_widget.target",
		"config":  map[string]any{"name": "overridden-name"},
	})}, &out)

	draft, err := readPlanFile(root, out.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(draft.Delta.Creates) != 1 {
		t.Fatalf("want one create, got %d", len(draft.Delta.Creates))
	}
	create := string(draft.Delta.Creates[0])
	if !strings.Contains(create, "overridden-name") || strings.Contains(create, "original-name") {
		t.Fatalf("the proposal does not carry the override's value: %s", create)
	}
	if !strings.Contains(out.Render, "overridden-name") || strings.Contains(out.Render, "original-name") {
		t.Fatalf("the render the human sees does not carry the override's value:\n%s", out.Render)
	}
}

// An override is applied before the served-set pre-pass, so a $cross it
// brings in is refused exactly as one written in the resource would be.
// Nothing is planned and the unserved stack is never read.
func TestMCPPlan_OverrideCrossToAnUnservedStackIsRefused(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	billing := billingStack(t)
	plansBefore := planFiles(t, payments)
	billingBefore := snapshot(t, billing)

	for mode, session := range servedModes(t, payments) {
		msg := callToolError(t, session, "plan", map[string]any{"stack": "payments", "intent": overrideIntent(map[string]any{
			"address": "payments.fake_widget.target",
			"config": map[string]any{"name": map[string]any{
				"$cross": map[string]any{"ledger_dir": billing, "to": "billing.fake_widget.invoice.name"},
			}},
		})})
		for _, want := range []string{"billing.fake_widget.invoice.name", "not a stack this server serves"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: the refusal does not say %q:\n%s", mode, want, msg)
			}
		}
		if strings.Contains(msg, "invoice-secret-name") {
			t.Errorf("%s: the refusal carries a value read from the unserved stack:\n%s", mode, msg)
		}
	}
	if got := planFiles(t, payments); strings.Join(got, ",") != strings.Join(plansBefore, ",") {
		t.Fatalf("a refused plan wrote a plan file: before %v, after %v", plansBefore, got)
	}
	if got := changed(billingBefore, snapshot(t, billing)); len(got) != 0 {
		t.Fatalf("the unserved stack's root changed: %v", got)
	}
}

// An override that cannot be applied is refused by name, never dropped:
// one naming a resource the intent does not have, and one naming another
// stack. Nothing is planned.
func TestMCPPlan_OverrideThatCannotApplyIsRefused(t *testing.T) {
	root, _ := servedFixtureStack(t)
	session := planSession(t, root)
	plansBefore := planFiles(t, root)

	cases := []struct {
		address string
		want    string
	}{
		{"payments.fake_widget.missing", `override "payments.fake_widget.missing": no such resource in this document`},
		{"billing.fake_widget.target", `override "billing.fake_widget.target": targets stack "billing"`},
	}
	for _, c := range cases {
		msg := callToolError(t, session, "plan", map[string]any{"stack": "payments", "intent": overrideIntent(map[string]any{
			"address": c.address,
			"config":  map[string]any{"name": "overridden-name"},
		})})
		if !strings.Contains(msg, c.want) {
			t.Errorf("override on %s: want a refusal saying %q, got:\n%s", c.address, c.want, msg)
		}
	}
	if got := planFiles(t, root); strings.Join(got, ",") != strings.Join(plansBefore, ",") {
		t.Fatalf("a refused plan wrote a plan file: before %v, after %v", plansBefore, got)
	}
}
