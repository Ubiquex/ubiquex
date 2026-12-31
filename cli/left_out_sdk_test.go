package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// leftOutProgram is a program of a fake_mixed in one language. first is what it
// has at the start. second leaves out zone, labels, options.size, options.token and
// what the provider made, has another options.note, and null for a key of keys.
// third has null for zone and options.size too, where the language can say that.
type leftOutProgram struct {
	require              func(*testing.T)
	entry, bindings      string // files
	declares, program    string // program has CONFIG in it
	first, second, third string
}

var leftOutPrograms = map[string]leftOutProgram{
	"TypeScript": {
		require: requireDeno, entry: "main.ts", bindings: "bindings.ts",
		declares: `import type { ResourceBinding } from "@ubx/sdk";
type Options = { note?: string | null; size?: number | null; token?: string };
export interface Config { name: string; zone?: string | null; labels?: Record<string, string>; options?: Options; keys?: Record<string, string | null>; named?: { name: string; note?: string }[] }
export const Mixed: ResourceBinding<Config, Config> = {
  wireType: "fake_mixed",
  fields: { name: "name", zone: "zone", labels: "labels", keys: "keys",
    options: { wireName: "options", kind: "object", fields: { note: "note", size: "size", token: "token" } },
    named: { wireName: "named", kind: "list", fields: { name: "name", note: "note" } } },
};
`,
		program: `import { intent, resource, stack } from "@ubx/sdk";
import { Mixed } from "./bindings.ts";
export default stack("payments", () => {
  intent({ summary: "from a program" });
  resource(Mixed, "b", { CONFIG });
});
`,
		first:  `name: "b", zone: "z9", labels: { l: "1" }, options: { note: "on", size: 7, token: "t" }, keys: { mine: "1", too: "2" }, named: [{ name: "x" }, { name: "y", note: "ny" }]`,
		second: `name: "b", options: { note: "new" }, keys: { mine: null, too: "2" }, named: [{ name: "y", note: "ny" }, { name: "x" }]`,
		third:  `name: "b", zone: null, options: { note: "new", size: null }, keys: { too: "2" }, named: [{ name: "y", note: "ny" }, { name: "x" }]`,
	},
	"Go": {
		require: requireHermeticSandbox, entry: "main.go", bindings: "bindings.go",
		declares: `package main

import sdk "github.com/ubiquex/ubx-sdk-go/runtime"

type Config struct{ Name, Zone, Labels, Options, Keys, Named any }
type Options struct{ Note, Size, Token any }
type Element struct{ Name, Note any }

var Mixed = sdk.ResourceBinding{WireType: "fake_mixed", Fields: sdk.FieldMap{
	"Name": {WireName: "name"}, "Zone": {WireName: "zone"}, "Labels": {WireName: "labels"}, "Keys": {WireName: "keys"},
	"Options": {WireName: "options", Kind: "object", Fields: sdk.FieldMap{"Note": {WireName: "note"}, "Size": {WireName: "size"}, "Token": {WireName: "token"}}},
	"Named": {WireName: "named", Kind: "list", Fields: sdk.FieldMap{"Name": {WireName: "name"}, "Note": {WireName: "note"}}},
}}
`,
		program: `package main

import sdk "github.com/ubiquex/ubx-sdk-go/runtime"

func main() {
	sdk.Main(sdk.Stack("payments", func() {
		sdk.Intent(sdk.IntentInfo{Summary: "from a program"})
		sdk.Resource(Mixed, "b", Config{CONFIG})
	}))
}
`,
		first:  `Name: "b", Zone: "z9", Labels: map[string]any{"l": "1"}, Options: Options{Note: "on", Size: 7, Token: "t"}, Keys: map[string]any{"mine": "1", "too": "2"}, Named: []Element{{Name: "x"}, {Name: "y", Note: "ny"}}`,
		second: `Name: "b", Options: Options{Note: "new"}, Keys: map[string]any{"mine": nil, "too": "2"}, Named: []Element{{Name: "y", Note: "ny"}, {Name: "x"}}`,
		third:  `Name: "b", Zone: (*string)(nil), Options: Options{Note: "new", Size: (*int)(nil)}, Keys: map[string]any{"too": "2"}, Named: []Element{{Name: "y", Note: "ny"}, {Name: "x"}}`,
	},
	"Python": {
		require: requireWasmtime, entry: "main.py", bindings: "bindings.py",
		declares: `import dataclasses
from typing import Any

import ubx_sdk as sdk


@dataclasses.dataclass
class Options:
    note: Any = None
    size: Any = None
    token: Any = None


@dataclasses.dataclass
class Element:
    name: Any = None
    note: Any = None


@dataclasses.dataclass
class Config:
    name: Any = None
    zone: Any = None
    labels: Any = None
    options: Any = None
    keys: Any = None
    named: Any = None


def leaves(*names):
    return {n: sdk.FieldSpec(wire_name=n) for n in names}


Mixed = sdk.ResourceBinding(wire_type="fake_mixed", fields={
    **leaves("name", "zone", "labels", "keys"),
    "options": sdk.FieldSpec(wire_name="options", kind="object", fields=leaves("note", "size", "token")),
    "named": sdk.FieldSpec(wire_name="named", kind="list", fields=leaves("name", "note")),
})
`,
		program: `import ubx_sdk as sdk
from bindings import Config, Element, Mixed, Options


def describe():
    sdk.intent("from a program")
    sdk.resource(Mixed, "b", Config(CONFIG))


if __name__ == "__main__":
    sdk.run("payments", describe)
`,
		first:  `name="b", zone="z9", labels={"l": "1"}, options=Options(note="on", size=7, token="t"), keys={"mine": "1", "too": "2"}, named=[Element(name="x"), Element(name="y", note="ny")]`,
		second: `name="b", options=Options(note="new"), keys={"mine": None, "too": "2"}, named=[Element(name="y", note="ny"), Element(name="x")]`,
	},
}

// TestLeftOut_Programs: a program follows the same rule as a change that is written
// out, but that it keeps all that it leaves out at the top of a resource.
func TestLeftOut_Programs(t *testing.T) {
	for lang, prog := range leftOutPrograms {
		t.Run(lang, func(t *testing.T) {
			prog.require(t)
			dir, ledgerDir, stateDir := t.TempDir(), t.TempDir(), t.TempDir()
			env := []string{"FAKEPROVIDER_MODE=cloud-v6", "FAKEPROVIDER_STATE_DIR=" + stateDir}
			writeFile(t, filepath.Join(dir, prog.bindings), prog.declares)
			if lang == "Go" {
				writeFile(t, filepath.Join(dir, "go.mod"), "module left-out\n\ngo 1.23\n\nrequire github.com/ubiquex/ubx-sdk-go v0.0.0\n\nreplace github.com/ubiquex/ubx-sdk-go => "+sdkGoModuleRoot(t)+"\n")
			}
			withSettings(t, ledgerDir, "payments")
			planned := filepath.Join(ledgerDir, "resolved.json")
			// plan is what the program with config makes, and ship has it applied.
			plan := func(config string) *core.Proposal {
				t.Helper()
				entry := filepath.Join(dir, prog.entry)
				writeFile(t, entry, strings.Replace(prog.program, "CONFIG", config, 1))
				if out, err := runUbx(t, env, "resolve", "--from-code", entry, "--ledger", ledgerDir, "--out", planned, "--timeout", "120s"); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				raw, err := os.ReadFile(planned)
				if err != nil {
					t.Fatal(err)
				}
				var p core.Proposal
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Fatal(err)
				}
				return &p
			}
			ship := func() {
				t.Helper()
				out, err := runUbx(t, env, "accept", planned, "--ledger", ledgerDir)
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				if out, err := runUbx(t, env, "ship", mustExtractID(t, out), "--ledger", ledgerDir); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
			unchanged := func(config string) {
				t.Helper()
				if p := plan(config); len(p.Delta.Creates)+len(p.Delta.Modifies) > 0 {
					t.Errorf("planned again: %s", jsonOf(t, p.Delta))
				}
			}
			held := func(path string) string {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(stateDir, "fake_mixed-b.json"))
				if err != nil {
					t.Fatal(err)
				}
				var has obj
				if err := json.Unmarshal(raw, &has); err != nil {
					t.Fatal(err)
				}
				return at(t, has, path)
			}

			plan(prog.first)
			ship()
			unchanged(prog.first)

			p := plan(prog.second)
			if len(p.Delta.Modifies) != 1 {
				t.Fatalf("%s", jsonOf(t, p.Delta))
			}
			mod := p.Delta.Modifies[0]
			changes(t, mod, map[string]string{"options.note": `"new"`, "options.token": "", "keys.mine": "", "named": string(mod.After["named"])})
			render, err := core.RenderProposal(p)
			if err != nil {
				t.Fatal(err)
			}
			saysAll(t, "the page", string(render), []string{core.WhyLeftOutKept + ":\n      labels\n      options.size\n      zone\n"})
			ship()
			sentNull(t, stateDir, "options.token")
			if got := held("options") + held("keys") + held("zone") + held("labels") + held("named.0.made"); got != `{"arn":"arn-b","note":"new","size":7}{"too":"2"}"z9"{"l":"1"}"of-y"` {
				t.Errorf("the provider has %s", got)
			}
			unchanged(prog.second)
			// It says so where nothing changes too.
			if render, err = core.RenderProposal(plan(prog.second)); err != nil {
				t.Fatal(err)
			}
			saysAll(t, "the page", string(render), []string{core.WhyLeftOutKept + ":\n    payments.fake_mixed.b: labels\n    payments.fake_mixed.b: options.size\n    payments.fake_mixed.b: zone\n"})

			if prog.third == "" {
				return
			}
			if p = plan(prog.third); len(p.Delta.Modifies) != 1 {
				t.Fatalf("%s", jsonOf(t, p.Delta))
			}
			changes(t, p.Delta.Modifies[0], map[string]string{"options.size": "", "zone": ""})
			ship()
			sentNull(t, stateDir, "options.size", "zone")
			if got := held("options") + held("zone"); got != `{"arn":"arn-b","note":"new","size":3}"z1"` {
				t.Errorf("the provider has %s", got)
			}
			unchanged(prog.third)
		})
	}
}
