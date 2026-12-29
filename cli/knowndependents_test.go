package cli

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

func TestKnownDependentsFor(t *testing.T) {
	here := t.TempDir()
	t.Chdir(here)
	beside := func(name string) string { return filepath.Join(filepath.Dir(here), name) }

	for _, tc := range []struct {
		name  string
		cfg   []string
		flags []string
		want  []string
	}{
		{"neither", nil, nil, nil},
		{"settings only", []string{"/stacks/networking"}, nil, []string{"/stacks/networking"}},
		// One that starts at the working directory is made whole: what was
		// checked is recorded, and has to say the same anywhere else.
		{"flag only", nil, []string{"../security"}, []string{beside("security")}},
		{"a store", nil, []string{"s3://acme/web/"}, []string{"s3://acme/web/"}},
		// The load-bearing case: a flag adds a neighbour, it does not
		// replace the configured ones. Replacing would turn "also check
		// here" into "check only here" without saying so, which is the
		// wrong direction for a safety check to fail in.
		{"flag adds to settings", []string{"/stacks/networking"}, []string{"../security"},
			[]string{"/stacks/networking", beside("security")}},
		{"twice", []string{beside("a"), "/b"}, []string{"../a"}, []string{beside("a"), "/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := knownDependentsFor(&Config{KnownDependents: tc.cfg}, tc.flags)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	for _, ref := range []string{"", "s3:x@acme", "~somebody/web"} {
		if got, err := knownDependentsFor(&Config{}, []string{ref}); err == nil {
			t.Errorf("%q: %v", ref, got)
		}
	}
}

// knownTo has the settings of the stack in dir name others as its dependents.
func knownTo(t *testing.T, dir, stack string, others ...string) {
	t.Helper()
	recordSettings(t, core.Open(dir), stack, func(s *core.StackSettings) { s.KnownDependents = others })
}

// seedShippedWidget creates and ships one fake_widget into dir's ledger,
// returning its address. A shipped create is what the orphan check and
// the fold both operate on, so an adopted resource would not exercise
// the same path.
func seedShippedWidget(t *testing.T, dir, stack, name string) string {
	t.Helper()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	intentPath := filepath.Join(dir, name+"-intent.json")
	writeIntentFile(t, intentPath, map[string]interface{}{
		"schema_version": 1,
		"kind":           "ubx:intent/v1",
		"stack":          stack,
		"intent":         map[string]interface{}{"summary": "create " + name},
		"resources": []map[string]interface{}{
			{"type": "fake_widget", "name": name, "op": "create",
				"config": map[string]interface{}{"name": name + "-widget"}},
		},
	})
	withSettings(t, dir, stack)
	planOut, err := runUbx(t, env, "plan", intentPath, "--ledger", dir)
	if err != nil {
		t.Fatalf("seed plan: %v\n%s", err, planOut)
	}
	hash := mustExtractPlanHash(t, dir, planOut)
	if _, err := runUbx(t, env, "ship", hash, "--ledger", dir, "--yes"); err != nil {
		t.Fatalf("seed ship: %v", err)
	}
	return stack + ".fake_widget." + name
}

// pinAcross makes consumerDir's stack hold a real cross_stack_pin
// against targetAddr in producerDir, the exact record the orphan check
// walks neighbour ledgers looking for.
func pinAcross(t *testing.T, consumerDir, consumerStack, producerDir, targetAddr string) {
	t.Helper()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	intentPath := filepath.Join(consumerDir, "cross-intent.json")
	writeIntentFile(t, intentPath, map[string]interface{}{
		"schema_version": 1,
		"kind":           "ubx:intent/v1",
		"stack":          consumerStack,
		"intent":         map[string]interface{}{"summary": "consume across stacks"},
		"resources": []map[string]interface{}{
			{"type": "fake_widget", "name": "consumer", "op": "create",
				"config": map[string]interface{}{
					"name": map[string]interface{}{
						"$cross": map[string]interface{}{"ledger_dir": producerDir, "to": targetAddr + ".name"},
					},
				}},
		},
	})
	withSettings(t, consumerDir, consumerStack)
	planOut, err := runUbx(t, env, "plan", intentPath, "--ledger", consumerDir)
	if err != nil {
		t.Fatalf("cross plan: %v\n%s", err, planOut)
	}
	hash := mustExtractPlanHash(t, consumerDir, planOut)
	if _, err := runUbx(t, env, "ship", hash, "--ledger", consumerDir, "--yes"); err != nil {
		t.Fatalf("cross ship: %v", err)
	}
}

// The decisive test: known_dependents in the settings, no flag anywhere,
// and a real cross-stack pin is found and the destroy refused.
//
// Everything else here is about a status string. This is about whether
// the setting actually buys protection, which is the only reason to
// add it.
func TestDestroy_KnownDependentsFromTheSettings_RefusesOrphaningDestroy(t *testing.T) {
	producer := t.TempDir()
	consumer := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	target := seedShippedWidget(t, producer, "payments", "target")
	pinAcross(t, consumer, "networking", producer, target)

	knownTo(t, producer, "payments", consumer)

	withSettings(t, producer, "payments")
	out, err := planDestroy(t, env, producer, target)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "pinned by a cross-stack reference") {
		t.Fatalf("expected the configured neighbour's pin to refuse this destroy, got: %v", err)
	}
}

// The same setup with nothing configured still succeeds, and says so.
// This is the state every destroy was in before this change: allowed,
// unchecked, and silent about it.
func TestDestroy_NoKnownDependents_WarnsRatherThanChecking(t *testing.T) {
	producer := t.TempDir()
	consumer := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	target := seedShippedWidget(t, producer, "payments", "target")
	pinAcross(t, consumer, "networking", producer, target)

	withSettings(t, producer, "payments")
	out, err := planDestroy(t, env, producer, target)
	if err != nil {
		t.Fatalf("an unchecked destroy still resolves, by design: %v\n%s", err, out)
	}
	if !strings.Contains(out, "no dependent stacks were checked") {
		t.Fatalf("the gap must be visible in the receipt, not only in the proposal JSON, got: %s", out)
	}
	if !strings.Contains(out, "known_dependents") || !strings.Contains(out, "--known-dependent") {
		t.Fatalf("the warning must name both remedies, got: %s", out)
	}
}

// A configured neighbour that does not pin the target renders the
// positive result, naming what was checked. Without this line a clean
// check and a ubx that performs no check at all look identical.
func TestDestroy_KnownDependentsClear_RendersWhatWasChecked(t *testing.T) {
	producer := t.TempDir()
	neighbour := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	target := seedShippedWidget(t, producer, "payments", "target")
	seedShippedWidget(t, neighbour, "networking", "unrelated")
	knownTo(t, producer, "payments", neighbour)

	withSettings(t, producer, "payments")
	out, err := planDestroy(t, env, producer, target)
	if err != nil {
		t.Fatalf("plan the destroy: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cross-stack check:") || !strings.Contains(out, neighbour) {
		t.Fatalf("expected the receipt to name the neighbour that was checked, got: %s", out)
	}
	if strings.Contains(out, "no dependent stacks were checked") {
		t.Fatalf("a performed check must not also warn that none was performed: %s", out)
	}
}

// The flag adds to the configured list rather than replacing it, proven
// where it matters: the configured neighbour is the one holding the pin,
// and a flag naming an unrelated directory must not disarm it.
func TestDestroy_FlagDoesNotReplaceConfiguredDependents(t *testing.T) {
	producer := t.TempDir()
	pinning := t.TempDir()
	unrelated := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	target := seedShippedWidget(t, producer, "payments", "target")
	pinAcross(t, pinning, "networking", producer, target)
	seedShippedWidget(t, unrelated, "security", "unrelated")
	knownTo(t, producer, "payments", pinning)

	withSettings(t, producer, "payments")
	out, err := planDestroy(t, env, producer, target,
		"--known-dependent", unrelated)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "pinned by a cross-stack reference") {
		t.Fatalf("a --known-dependent flag replaced the configured list instead of adding to it, disarming a real pin: %v", err)
	}
}

// The ship confirmation is the last moment before a destroy is approved,
// and often a different person, or the same person days later, than the
// one who read the plan.
func TestShip_ConfirmationSurfacesUncheckedOrphanRisk(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	target := seedShippedWidget(t, ledgerDir, "payments", "target")
	withSettings(t, ledgerDir, "payments")
	termOut, err := planDestroy(t, env, ledgerDir, target)
	if err != nil {
		t.Fatalf("plan the destroy: %v\n%s", err, termOut)
	}
	hash := mustExtractPlanHash(t, ledgerDir, termOut)

	shipOut, _ := runUbx(t, env, "ship", hash,
		"--ledger", ledgerDir, "--confirm-destroys")
	if !strings.Contains(shipOut, "no dependent stacks were checked") {
		t.Fatalf("the ship confirmation must carry the same warning the plan did, got: %s", shipOut)
	}
}

// TestDestroy_ADependentThatCannotBeOpened refuses the destroy, over MCP and in
// the terminal, and names it. No flag gets past that, and one that names another
// is only looked at too.
func TestDestroy_ADependentThatCannotBeOpened(t *testing.T) {
	here := t.TempDir()
	acceptLocalProposal(t, here, "one", "")
	for what, gone := range map[string]string{"a directory": filepath.Join(t.TempDir(), "gone"), "a store": "mem://made-up-elsewhere/dns/"} {
		t.Run(what, func(t *testing.T) {
			s := newRecordedStack(t)
			settings := s.settings("1.4.0", "1.4.0", nil)
			settings.KnownDependents = []string{gone}
			s.approve(t, settings)
			s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
			destroy := intentOfDestroy(t, "payments.fake_vault.b")
			said := map[string]string{}
			for how, args := range map[string][]string{"plan": {"plan", destroy}, "resolve": {"resolve", destroy}, "plan with the flag": {"plan", destroy, "--known-dependent", here}} {
				out, err := s.run(t, args...)
				if exitCode(err) != 2 {
					t.Errorf("%s ended with %d\n%s", how, exitCode(err), out)
				}
				said[how] = errText(err)
			}
			h := s.served(t)
			said["the plan tool"] = callToolError(t, h.session, "plan", planArgs("payments", obj{"destroys": []string{"payments.fake_vault.b"}}))
			for how, text := range said {
				saysAll(t, how, text, []string{"there is no ledger at a known dependent, so nobody knows whether that stack uses what is to be destroyed", gone})
			}
			if got := inAPIAs(t, "b")["note"]; got != "one" {
				t.Errorf("the provider has %v", got)
			}
		})
	}
}
