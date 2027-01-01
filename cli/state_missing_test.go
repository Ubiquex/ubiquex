package cli

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/provider"
)

// UBI-414, ADR 0022: a change that a provider made is in the ledger, also if what
// the provider answered can't be.

const secretPin = "7341.25"

var hashes = regexp.MustCompile("[0-9a-f]{12,}")

// hasPin is whether text has the pin in clear. A hash can have its digits by chance.
func hasPin(text string) bool { return strings.Contains(hashes.ReplaceAllString(text, ""), "7341") }

// created creates b, which the provider answers with reading, and gives back what
// apply says of it.
func (h *changeHarness) created(t *testing.T, reading, config string, more ...any) applyJSON {
	t.Helper()
	t.Setenv("FAKEPROVIDER_READING_AFTER", reading)
	p := h.plan(t, change("add b", append([]any{gaugeOf("create", config)}, more...)...))
	h.approve(t, p.ApprovalURL)
	return h.apply(t, p.ProposalHash)
}

func entryOf(t *testing.T, out applyJSON, addr string) *core.ResourceApply {
	t.Helper()
	for _, ra := range out.ApplyRecord.Resources {
		if ra.Address.String() == addr {
			return ra
		}
	}
	t.Fatalf("no entry for %s: %+v", addr, out.ApplyRecord)
	return nil
}

func gaugeThere(name string) bool {
	_, err := os.Stat(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), name+".msgpack"))
	return err == nil
}

func (h *changeHarness) kept(t *testing.T) {
	t.Helper()
	var p planJSON
	callToolJSON(t, h.session, "plan", reconcileArgs(gaugeAddr, core.ReconcileKeep), &p)
	h.approve(t, p.ApprovalURL)
}

func TestApply_ACreateWithAnAnswerThatCantBeRecorded(t *testing.T) {
	for reading, why := range map[string]string{
		"NaN":                    `the attribute "reading"`,
		"Inf":                    `the attribute "reading"`,
		"unknown":                `the attribute "reading"`,
		"1e999999999":            `the attribute "reading": a number can have 160 digits`,
		strings.Repeat("7", 400): `the attribute "reading": a number can have 160 digits`,
		"null":                   "the provider gave no state back",
	} {
		t.Run(reading[:min(len(reading), 12)], func(t *testing.T) {
			h := gaugeStack(t)
			t.Setenv("FAKEPROVIDER_PIN", secretPin)
			out := h.created(t, reading, `"level":0.5`)
			ra := entryOf(t, out, gaugeAddr)
			if st, _ := ra.LastState(); out.Outcome != outcomeApplied || st != core.ResourceApplied || len(ra.ProviderResult) > 0 {
				t.Errorf("the entry has %+v", ra)
			}
			if !strings.HasPrefix(ra.StateMissing, why) || strings.Count(ra.StateMissing, "the attribute") > 1 || strings.Contains(ra.StateMissing, "777") {
				t.Errorf("it says %q, not %q", ra.StateMissing, why)
			}
			if !strings.Contains(string(ra.Lookup), `"b"`) {
				t.Errorf("it is found by %s", ra.Lookup)
			}
			if !strings.Contains(out.Note, ra.StateMissing) || !strings.Contains(out.Note, "action keep") {
				t.Errorf("the note says %q", out.Note)
			}
			if raw, _ := json.Marshal(h.why(t, obj{"stack": "payments", "subject": out.ApplyRecord.Proposal})); strings.Count(string(raw), `"state_missing":`) != 2 {
				t.Errorf("why doesn't say it, or doesn't explain it: %s", raw)
			}
			var st stateJSON
			callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": gaugeAddr}, &st)
			if st.StateMissing != ra.StateMissing {
				t.Errorf("state says %q", st.StateMissing)
			}

			// A scan has what is there, and says why it calls it drifted.
			scan := toolTextContent(t, h.scan(t, nil))
			if !strings.Contains(scan, `"state_missing"`) || !strings.Contains(scan, `"reading","after":1.5`) || strings.Contains(scan, `"attribution"`) {
				t.Errorf("a scan says %s", scan)
			}
			look, _ := runUbx(t, nil, "scan", "--ledger", h.root)
			if !strings.Contains(look, "state not recorded:") || strings.Contains(look, "revert") {
				t.Errorf("ubx scan says %s", look)
			}
			if text := h.reconcileError(t, gaugeAddr, core.ReconcileUndo); !strings.Contains(text, "doesn't have the state") || !strings.Contains(text, "action keep") {
				t.Errorf("an undo says %s", text)
			}
			if text := callToolError(t, h.session, "plan", planArgs("payments", change("more", gaugeOf("modify", `"level":0.75`)))); !strings.Contains(text, "Scan it and record") {
				t.Errorf("a modify says %s", text)
			}

			if text := h.restoreError(t, out.ApplyRecord.Proposal); !strings.Contains(text, "what to put back is not known") {
				t.Errorf("a restore says %s", text)
			}

			// Once it is recorded it is like any other.
			h.kept(t)
			if text := h.restoreError(t, out.ApplyRecord.Proposal); !strings.Contains(text, "Restore to a proposal after the one that recorded it") {
				t.Errorf("a restore to before that says %s", text)
			}
			want := numbersIn(t, `{"id":"gauge-b","name":"b","level":0.5,"reading":1.5,"low":null,"tiny":null,"huge":null,"steps":null,"open":null,"token":null}`)
			got := stateOf(t, h, gaugeAddr)
			if pin, _ := json.Marshal(got["pin"]); !strings.Contains(string(pin), "sha256") {
				t.Errorf("the pin is %s", pin)
			}
			delete(got, "pin")
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the state has %v", got)
			}
			h.hasNoDrift(t)
			t.Setenv("FAKEPROVIDER_READING_AFTER", "1.5")
			h.applied(t, gaugeOf("modify", `"level":0.75`))
			h.hasNoDrift(t)
			if all := everyFile(t, h.root); hasPin(all) {
				t.Error("the ledger has the pin in clear")
			}
			if text, err := runUbx(t, nil, "verify", "--ledger", h.root); err != nil {
				t.Errorf("verify: %v\n%s", err, text)
			}
		})
	}
}

// It can be destroyed as it is, and after a scan recorded it.
func TestApply_DestroyWhatHasNoRecordedState(t *testing.T) {
	for _, first := range []string{"as it is", "recorded"} {
		t.Run(first, func(t *testing.T) {
			h := gaugeStack(t)
			h.created(t, "NaN", `"level":0.5`)
			if first == "recorded" {
				h.kept(t)
			}
			p := h.plan(t, obj{"intent": obj{"summary": "drop b"}, "destroys": []string{gaugeAddr}})
			_, page := getPage(t, p.ApprovalURL)
			if says := strings.Contains(html.UnescapeString(page), "The ledger has no more than this of it"); says != (first == "as it is") {
				t.Errorf("the page says that the state is missing: %v", says)
			}
			// An entry that says otherwise than the ledger is refused, because it
			// says how much is compared.
			other := h.waiting(t, "payments", p.ProposalHash)
			if other.Delta.Destroys[0].StateMissing += "x"; first == "as it is" {
				other.Delta.Destroys[0].StateMissing = ""
			}
			if err := core.Open(h.root).VerifyPlan(other, inCall(t, h.served.byName["payments"]).providers()); !errors.Is(err, core.ErrDisagreesWithLedger) || !strings.Contains(err.Error(), "a missing state") {
				t.Errorf("an edited entry: %v", err)
			}
			h.approveAll(t, p)
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied || gaugeThere("b") {
				t.Fatalf("%s, still there: %v, %+v", out.Outcome, gaugeThere("b"), out.ApplyRecord.Resources[0])
			}
			if text := callToolError(t, h.session, "state", obj{"stack": "payments", "address": gaugeAddr}); !strings.Contains(text, "holds no live resource") {
				t.Errorf("state says %s", text)
			}
			if text, err := runUbx(t, nil, "verify", "--ledger", h.root); err != nil {
				t.Errorf("verify: %v\n%s", err, text)
			}
			// It can be made again, and then the ledger has all of it.
			t.Setenv("FAKEPROVIDER_READING_AFTER", "1.5")
			h.applied(t, gaugeOf("create", `"level":0.5`))
			h.hasNoDrift(t)
		})
	}
}

// What the entry does have is compared: another one at the same lookup is not
// destroyed.
func TestApply_WhatIsKnownOfItHasToMatch(t *testing.T) {
	h := gaugeStack(t)
	h.created(t, "NaN", `"level":0.5`)
	p := h.plan(t, obj{"intent": obj{"summary": "drop b"}, "destroys": []string{gaugeAddr}})
	h.approveAll(t, p)
	// Its name is what it is found by, so this is another one.
	t.Setenv("FAKEPROVIDER_ID", "gauge-other")
	if out := h.apply(t, p.ProposalHash); out.Outcome == outcomeApplied || !gaugeThere("b") {
		t.Errorf("%s: %+v", out.Outcome, out.ApplyRecord.Resources[0])
	}
}

// What refers to it by what is known goes on. What needs the rest stops, says
// why, and can be planned again once the state is recorded.
func TestApply_DependsOnWhatHasNoRecordedState(t *testing.T) {
	of := func(name, from string) obj {
		return obj{"type": "fake_gauge", "name": name, "op": "create", "config": obj{"name": name, "open": obj{"from": obj{"$ref": obj{"to": gaugeAddr + "." + from}}}}}
	}
	h := gaugeStack(t)
	out := h.created(t, "NaN", `"level":0.5`, of("by-id", "id"), of("by-reading", "reading"))
	if out.Outcome != outcomePartly || !gaugeThere("by-id") || gaugeThere("by-reading") {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	ra := entryOf(t, out, "payments.fake_gauge.by-reading")
	if len(ra.Errors) != 1 || !strings.Contains(ra.Errors[0].Message, "Scan it and record what is there first. Then plan again what needs it") {
		t.Errorf("%+v", ra.Errors)
	}
	if text := callToolError(t, h.session, "plan", planArgs("payments", change("another", of("later", "reading")))); !strings.Contains(text, "Scan it and record") {
		t.Errorf("a plan that needs it says %s", text)
	}
	h.kept(t)
	t.Setenv("FAKEPROVIDER_READING_AFTER", "1.5")
	if h.applied(t, of("by-reading", "reading")); !gaugeThere("by-reading") {
		t.Error("it isn't there")
	}
}

// A modify leaves what the ledger had, and the next scan names what changed. Only the
// provider can set that one.
func TestApply_AModifyWithAnAnswerThatCantBeRecorded(t *testing.T) {
	h := gaugeStack(t)
	t.Setenv("FAKEPROVIDER_PIN", secretPin)
	h.applied(t, gaugeOf("create", `"level":0.5`))
	t.Setenv("FAKEPROVIDER_READING_AFTER", "NaN")
	hash := h.planFor(t, gaugeOf("modify", `"level":0.75`))
	out := h.apply(t, hash)
	if ra := entryOf(t, out, gaugeAddr); out.Outcome != outcomeApplied || !strings.Contains(ra.StateMissing, `the attribute "reading"`) || !strings.Contains(string(ra.Lookup), `"b"`) {
		t.Errorf("%+v", ra)
	}
	if got := stateOf(t, h, gaugeAddr)["level"]; got != json.Number("0.75") {
		t.Errorf("level is %v", got)
	}
	h.hasNoDrift(t)
	t.Setenv("FAKEPROVIDER_READING", "2.5")
	if text := toolTextContent(t, h.scan(t, nil)); !strings.Contains(text, `"status":"clean","server_set":["reading"]`) || strings.Contains(text, "state_missing") {
		t.Errorf("a scan says %s", text)
	}
}

// The secrets of the stack are looked for in all that is recorded, so without
// them the provider isn't asked.
func TestApply_NothingIsSentIfTheAnswerCantBeRedacted(t *testing.T) {
	gaugeEnv(t)
	root := t.TempDir()
	withSettings(t, root, "payments", secrets("db_password"))
	parts, broken := ubxParts(), &ownSecrets{}
	parts.Secrets = broken
	h := newChangeHarnessWith(t, parts, root)
	hash := h.planFor(t, gaugeOf("create", `"level":0.5`))
	broken.err = errors.New("the store is down")
	if text := h.applyError(t, hash); !strings.Contains(text, "nothing was applied") || gaugeThere("b") {
		t.Errorf("it is there: %v, apply says %s", gaugeThere("b"), text)
	}

}

// What was sent from a secret is known without the answer, and only as a
// fingerprint, also where it comes back in what can be read.
func TestApply_ASecretInAnAnswerThatCantBeRecorded(t *testing.T) {
	gaugeEnv(t)
	root := t.TempDir()
	withSettings(t, root, "payments", secrets("db_password"))
	t.Setenv(pwVar, pwValue)
	h := newChangeHarnessFor(t, root, gaugeAddr)
	out := h.created(t, "NaN", `"token":{"$secret":{"name":"db_password"}}`)
	if out.Outcome != outcomeApplied || entryOf(t, out, gaugeAddr).StateMissing == "" {
		t.Fatalf("%+v", out.ApplyRecord)
	}
	for _, when := range []string{"before a scan", "after it"} {
		if raw, _ := json.Marshal(stateOf(t, h, gaugeAddr)["token"]); !strings.Contains(string(raw), "sha256") {
			t.Errorf("%s token is %s", when, raw)
		}
		if when == "before a scan" {
			h.kept(t)
		}
		h.hasNoDrift(t)
	}
	h.applied(t, gaugeOf("modify", `"level":0.75,"token":{"$secret":{"name":"db_password"}}`))
	if all := everyFile(t, h.root); strings.Contains(all, pwValue) || strings.Contains(all, "Made-up") {
		t.Error("the ledger has the secret in clear")
	}
}

// The same from the command line, with a program that nobody touches.
func TestShip_SaysThatTheStateIsNotRecorded(t *testing.T) {
	gaugeEnv(t)
	root := t.TempDir()
	withSettings(t, root, "payments")
	intent := filepath.Join(t.TempDir(), "intent.json")
	raw, err := json.Marshal(obj{"kind": "ubx:intent/v1", "schema_version": 1, "stack": "payments", "intent": obj{"summary": "add b"}, "resources": []any{gaugeOf("create", `"level":0.5`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(intent, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := runUbx(t, nil, "plan", intent, "--ledger", root)
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, text)
	}
	t.Setenv("FAKEPROVIDER_READING_AFTER", "NaN")
	text, err = runUbx(t, nil, "ship", mustExtractPlanHash(t, root, text), "--ledger", root, "--yes")
	if err != nil || !strings.Contains(text, gaugeAddr+" was changed, and its state is not recorded") || !strings.Contains(text, "Scan it to record that.") || strings.Contains(text, "may exist") {
		t.Errorf("ship: %v\n%s", err, text)
	}
	for _, args := range [][]string{{"scan", "--propose", "both"}, {"scan", "--type", "fake_gauge", "--name", "b", "--propose", "both"}} {
		text, _ = runUbx(t, nil, append(args, "--ledger", root)...)
		if !strings.Contains(text, "the ledger never had its state") || !strings.Contains(text, "no revert was proposed") || strings.Contains(text, "drift_revert") {
			t.Errorf("%v: %s", args, text)
		}
	}
	_, hash, _ := strings.Cut(text, "next: ubx ship ")
	hash, _, _ = strings.Cut(hash, "\n")
	if text, err := runUbx(t, nil, "ship", strings.TrimSpace(hash), "--ledger", root, "--yes"); err != nil {
		t.Errorf("recording it: %v\n%s", err, text)
	}
	if text, err := runUbx(t, nil, "scan", "--ledger", root); err != nil || !strings.Contains(text, "no drift") {
		t.Errorf("a scan after that: %v\n%s", err, text)
	}
}

// garbled makes every change and answers it with what can't be redacted.
type garbled struct{ quotingProvider }

func (garbled) ApplyResourceChange(context.Context, *provider.Schema, string, json.RawMessage, json.RawMessage, json.RawMessage, []byte) (json.RawMessage, error) {
	return json.RawMessage(`{"id":"i","secret":"hunter2","name":`), nil
}

func TestApplier_AnAnswerThatCantBeRedacted(t *testing.T) {
	schemas, _ := quotingProvider{}.Schema(t.Context())
	state, lookup, err := newApplier(garbled{}, []byte("salt"), "", noSecrets()).ApplyResourceChange(t.Context(), schemas.Resources["fake_widget"], "fake_widget",
		json.RawMessage("null"), json.RawMessage(`{"id":"i","name":"b","secret":"hunter2"}`), nil)
	var unrecorded *executor.UnrecordedError
	if !errors.As(err, &unrecorded) || len(state) > 0 || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("%s, %v", state, err)
	}
	if !core.SameLookup(lookup, json.RawMessage(`{"id":"i","name":"b"}`)) {
		t.Errorf("it is found by %s", lookup)
	}
}
