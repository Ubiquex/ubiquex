package cli

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// UBI-414, ADR 0022: a number is its decimal value.

const gaugeAddr = "payments.fake_gauge.b"

func gaugeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FAKEPROVIDER_MODE", "gauge-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
}

func gaugeStack(t *testing.T) *changeHarness {
	t.Helper()
	gaugeEnv(t)
	root := t.TempDir()
	withSettings(t, root, "payments")
	return newChangeHarnessFor(t, root, gaugeAddr)
}

// gaugeOf is an intent's resource b. The numbers in config are written as they
// are here.
func gaugeOf(op, config string) obj {
	return obj{"type": "fake_gauge", "name": "b", "op": op, "config": json.RawMessage(`{"name":"b",` + config + `}`)}
}

func stateOf(t *testing.T, h *changeHarness, addr string) map[string]any {
	t.Helper()
	var out stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": addr}, &out)
	return numbersIn(t, string(out.State))
}

func numbersIn(t *testing.T, raw string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := decimal.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (h *changeHarness) hasNoDrift(t *testing.T) {
	t.Helper()
	if res := h.scan(t, nil); res.IsError || !strings.Contains(toolTextContent(t, res), `"status":"clean"`) {
		t.Errorf("a scan says %s", toolTextContent(t, res))
	}
}

const (
	// The integer is two more than what a float64 has for it.
	gaugeConfig = `"level":0.5,"low":-2.25,"tiny":1.5e-9,"huge":18446744073709551618,"steps":[0.1,5,-0],"open":{"n":123456789012345678901.125}`
	sameConfig  = `"level":0.50,"low":-225e-2,"tiny":0.0000000015,"huge":18446744073709551618.0,"steps":[1e-1,5.0,0],"open":{"n":123456789012345678901.1250}`
)

func TestPlanTool_NumbersThereAndBack(t *testing.T) {
	for _, respell := range []string{"", "1"} {
		t.Run("respell="+respell, func(t *testing.T) {
			h := gaugeStack(t)
			t.Setenv("FAKEPROVIDER_RESPELL", respell)

			p := h.plan(t, change("add b", gaugeOf("create", gaugeConfig)))
			_, page := getPage(t, p.ApprovalURL)
			page = html.UnescapeString(page)
			for _, n := range []string{"0.5", "-2.25", "1.5e-9", "18446744073709551618", "0.1", "123456789012345678901.125"} {
				if !strings.Contains(page, n) {
					t.Errorf("the page doesn't have %s", n)
				}
			}
			h.approve(t, p.ApprovalURL)
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
				t.Fatalf("%+v", out)
			}

			want := numbersIn(t, `{"id":"gauge-b","name":"b","reading":1.5,"pin":null,"token":null,`+gaugeConfig+`}`)
			if got := stateOf(t, h, gaugeAddr); !reflect.DeepEqual(got, want) {
				t.Errorf("the state has\n%v, not\n%v", got, want)
			}
			h.hasNoDrift(t)

			// The same values, written otherwise.
			again := h.plan(t, change("the same", gaugeOf("modify", sameConfig)))
			if m := h.waiting(t, "payments", again.ProposalHash).Delta.Modifies; len(m) != 1 || len(m[0].Before)+len(m[0].After) > 0 {
				t.Errorf("a plan with the same values has a difference: %+v", m)
			}

			// Another value that the same float64 has.
			hash := h.applied(t, gaugeOf("modify", strings.Replace(gaugeConfig, "551618", "551619", 1)))
			if got := stateOf(t, h, gaugeAddr)["huge"]; got != json.Number("18446744073709551619") {
				t.Errorf("huge is %v", got)
			}
			h.hasNoDrift(t)
			raw, err := json.Marshal(h.why(t, obj{"stack": "payments", "subject": hash}))
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"18446744073709551618", "18446744073709551619"} {
				if !strings.Contains(string(raw), n) {
					t.Errorf("why doesn't have %s: %s", n, raw)
				}
			}
			if got := historyIDs(h.history(t, obj{})); !slices.Contains(got, hash) {
				t.Errorf("history: %v", got)
			}
			h.restored(t, p.ProposalHash)
			if got := stateOf(t, h, gaugeAddr); !reflect.DeepEqual(got, want) {
				t.Errorf("restored, the state has\n%v, not\n%v", got, want)
			}
			h.hasNoDrift(t)
			if out, err := runUbx(t, nil, "verify", "--ledger", h.root); err != nil {
				t.Errorf("verify: %v\n%s", err, out)
			}
		})
	}
}

// Whoever changes a number outside ubx makes a drift, and it can be undone.
func TestReconcile_AFraction(t *testing.T) {
	h := gaugeStack(t)
	h.applied(t, gaugeOf("create", `"level":0.5`))
	held := filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "b.msgpack")
	levelAt := func() any {
		t.Helper()
		raw, err := os.ReadFile(held)
		if err != nil {
			t.Fatal(err)
		}
		var g map[string]any
		if err := msgpack.Unmarshal(raw, &g); err != nil {
			t.Fatal(err)
		}
		return g["level"]
	}
	raw, err := os.ReadFile(held)
	if err != nil {
		t.Fatal(err)
	}
	was, now := binary.BigEndian.AppendUint64(nil, math.Float64bits(0.5)), binary.BigEndian.AppendUint64(nil, math.Float64bits(0.75))
	if bytes.Count(raw, was) != 1 {
		t.Fatalf("%x", raw)
	}
	if err := os.WriteFile(held, bytes.Replace(raw, was, now, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if text := toolTextContent(t, h.scan(t, nil)); !strings.Contains(text, `"drifted"`) || !strings.Contains(text, "0.75") {
		t.Fatalf("a scan doesn't find it: %s", text)
	}
	var p planJSON
	callToolJSON(t, h.session, "plan", reconcileArgs(gaugeAddr, core.ReconcileUndo), &p)
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	if got := levelAt(); got != 0.5 {
		t.Errorf("the provider has %v", got)
	}
	h.hasNoDrift(t)
}

func TestPlanSettings_Numbers(t *testing.T) {
	_, h := servedWithSettings(t)
	h.settled(t, obj{"providers": obj{"acme/widgets": obj{"config": json.RawMessage(`{"retries":9007199254740993,"wait":0.50}`)}}})
	raw, err := json.Marshal(h.settingsNow(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{`"retries":9007199254740993`, `"wait":0.5}`} {
		if !strings.Contains(string(raw), n) {
			t.Errorf("no %s in %s", n, raw)
		}
	}
}

// A secret can be a number too. It is a fingerprint in the ledger, the same one
// however the provider writes it.
func TestApply_ASecretFraction(t *testing.T) {
	h := gaugeStack(t)
	if text := callToolError(t, h.session, "plan", planArgs("payments", change("a pin", gaugeOf("create", `"pin":7341.25`)))); strings.Contains(text, "7341") {
		t.Errorf("the refusal has it: %s", text)
	}
	t.Setenv("FAKEPROVIDER_PIN", "7341.25")
	h.applied(t, gaugeOf("create", `"level":0.5`))
	if raw, _ := json.Marshal(stateOf(t, h, gaugeAddr)["pin"]); !strings.Contains(string(raw), "sha256") {
		t.Errorf("the pin in the state is %s", raw)
	}
	h.hasNoDrift(t)
	t.Setenv("FAKEPROVIDER_PIN", "7341.250")
	h.hasNoDrift(t)
	if all := everyFile(t, h.root); strings.Contains(all, "7341") {
		t.Errorf("the ledger has it: %s", all)
	}
	t.Setenv("FAKEPROVIDER_PIN", "7341.26")
	if text := toolTextContent(t, h.scan(t, nil)); !strings.Contains(text, `"drifted"`) || strings.Contains(text, "7341") {
		t.Errorf("another pin: %s", text)
	}
}

func TestPlanTool_ANumberThatIsMadeToFillTheMemory(t *testing.T) {
	h := gaugeStack(t)
	// The first two aren't even read by the library that the tools are made with.
	for _, n := range []string{"1e999999999", strings.Repeat("9", 100000), "-1e-999999999", "0." + strings.Repeat("9", 100000)} {
		for _, config := range []string{`"level":` + n, `"steps":[` + n + `]`, `"open":{"a":[{"b":` + n + `}]}`} {
			text := callToolError(t, h.session, "plan", planArgs("payments", change("add b", gaugeOf("create", config))))
			if !strings.Contains(text, "of type float64") && !strings.Contains(text, "and this one has more") || len(text) > 1000 {
				t.Errorf("%.60s: %.1000s", config, text)
			}
		}
	}
}

// --- the programs ---

// numberPrograms are one program with the same numbers in each language. What a
// language can't hold is written as its SDK has it.
var numberPrograms = map[string]struct {
	entry, src string
	needs      func(*testing.T)
}{
	"go": {"main.go", `package main

import (
	"encoding/json"

	sdk "github.com/ubiquex/ubx-sdk-go/runtime"
)

func main() {
	fields := sdk.FieldMap{"Name": {WireName: "name"}, "Level": {WireName: "level"}, "Low": {WireName: "low"}, "Tiny": {WireName: "tiny"}, "Huge": {WireName: "huge"}, "Steps": {WireName: "steps"}}
	sdk.Main(sdk.Stack("payments", func() {
		sdk.Intent(sdk.IntentInfo{Summary: "numbers"})
		sdk.Resource(sdk.ResourceBinding{WireType: "fake_gauge", Fields: fields}, "b", struct {
			Name                          string
			Level, Low, Tiny, Huge, Steps any
		}{"b", 0.5, -2.25, 1.5e-9, json.Number("%HUGE%"), []any{0.1, 5}})
	}))
}
`, requireHermeticSandbox},
	"python": {"main.py", `import dataclasses
from typing import Any

import ubx_sdk as sdk

Gauge = sdk.ResourceBinding(wire_type="fake_gauge", fields={k: sdk.FieldSpec(wire_name=k) for k in ["name", "level", "low", "tiny", "huge", "steps"]})


@dataclasses.dataclass
class Config:
    name: Any = None
    level: Any = None
    low: Any = None
    tiny: Any = None
    huge: Any = None
    steps: Any = None


def describe():
    sdk.intent("numbers")
    sdk.resource(Gauge, "b", Config(name="b", level=0.5, low=-2.25, tiny=1.5e-9, huge=%HUGE%, steps=[0.1, 5]))


if __name__ == "__main__":
    sdk.run("payments", describe)
`, func(t *testing.T) {
		if _, err := exec.LookPath("wasmtime"); err != nil {
			t.Skip("wasmtime not found in PATH")
		}
	}},
	"typescript": {"main.ts", `import { intent, resource, stack } from "@ubx/sdk";

const Gauge = { wireType: "fake_gauge", fields: { name: "name", level: "level", low: "low", tiny: "tiny", huge: "huge", steps: "steps" } };

export default stack("payments", () => {
  intent({ summary: "numbers" });
  resource(Gauge, "b", { name: "b", level: 0.5, low: -2.25, tiny: 1.5e-9, huge: %HUGE%, steps: [0.1, 5] });
});
`, requireDeno},
}

func TestPlan_NumbersOfAProgram(t *testing.T) {
	for lang, prog := range numberPrograms {
		t.Run(lang, func(t *testing.T) {
			prog.needs(t)
			// A number in TypeScript is a float64, which has 15 digits for sure.
			huge := "18446744073709551618"
			if lang == "typescript" {
				huge = "18446744073709500000"
			}
			gaugeEnv(t)
			dir, root := t.TempDir(), t.TempDir()
			withSettings(t, root, "payments")
			if lang == "go" {
				mod := "module numbers\n\ngo 1.23\n\nrequire github.com/ubiquex/ubx-sdk-go v0.0.0\n\nreplace github.com/ubiquex/ubx-sdk-go => " + sdkGoModuleRoot(t) + "\n"
				if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			entry := filepath.Join(dir, prog.entry)
			write := func(huge string) {
				if err := os.WriteFile(entry, []byte(strings.ReplaceAll(prog.src, "%HUGE%", huge)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			plan := func() string {
				out, err := runUbx(t, nil, "plan", "--from-code", entry, "--ledger", root, "--timeout", "60s")
				if err != nil {
					t.Fatalf("plan: %v\n%s", err, out)
				}
				return out
			}
			write(huge)
			hash := mustExtractPlanHash(t, root, plan())
			if out, err := runUbx(t, nil, "ship", hash, "--ledger", root, "--yes"); err != nil || !strings.Contains(out, "outcome: shipped") {
				t.Fatalf("ship: %v\n%s", err, out)
			}
			state, found, err := core.Open(root).FoldState(core.Address{Stack: "payments", Type: "fake_gauge", Name: "b"})
			if err != nil || !found {
				t.Fatal(found, err)
			}
			want := numbersIn(t, fmt.Sprintf(`{"id":"gauge-b","name":"b","reading":1.5,"pin":null,"token":null,"open":null,"level":0.5,"low":-2.25,"tiny":1.5e-9,"huge":%s,"steps":[0.1,5]}`, huge))
			if got := numbersIn(t, string(state)); !reflect.DeepEqual(got, want) {
				t.Errorf("the state has\n%v, not\n%v", got, want)
			}
			t.Setenv("FAKEPROVIDER_RESPELL", "1")
			if out := plan(); !strings.Contains(out, "+0 ~0 -0") {
				t.Errorf("the same program plans something:\n%s", out)
			}

			refused, why := "1"+strings.Repeat("0", 999), "and this one has more"
			if lang == "typescript" {
				refused, why = "18446744073709551616", "18446744073709552000 in huge has more digits"
			}
			write(refused)
			if out, err := runUbx(t, nil, "plan", "--from-code", entry, "--ledger", root, "--timeout", "60s"); err == nil || !strings.Contains(err.Error(), why) {
				t.Errorf("a number that can't be kept: %v\n%s", err, out)
			}
		})
	}
}
