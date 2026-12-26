package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// readsSent is the states that the provider's reads were sent, oldest first,
// with only what has a value in them.
func readsSent(t *testing.T) (sent []map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "reads.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var s map[string]any
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatal(err)
		}
		for k, v := range s {
			if l, ok := v.([]any); v == nil || ok && len(l) == 0 {
				delete(s, k)
			}
		}
		sent = append(sent, s)
	}
	return sent
}

// recordedPassword is the fingerprint that b's state has, and the names of
// the references beside it.
func recordedPassword(t *testing.T, h *changeHarness) (state, refs string) {
	t.Helper()
	addr, _ := core.ParseAddress(vaultAddr)
	raw, _, err := core.Open(h.root).FoldState(addr)
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]json.RawMessage
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	held, err := core.Open(h.root).SecretReferences(addr)
	if err != nil {
		t.Fatal(err)
	}
	return string(s["password"]), strings.Join(strings.Fields(string(held["password"])), "")
}

// TestScan_WhatTheProviderDoesNotReturnIsNotDrift: what the API never
// returns is not drift, and what somebody removed is.
func TestScan_WhatTheProviderDoesNotReturnIsNotDrift(t *testing.T) {
	for name, c := range map[string]struct {
		config     map[string]any
		unreturned string
		remove     string
		drift      bool
	}{
		"a password it doesn't return":                {map[string]any{"password": ref("db_password")}, "password", "", false},
		"an ordinary attribute it doesn't return":     {map[string]any{"skip_snapshot": true}, "skip_snapshot", "", false},
		"an ordinary attribute that somebody removed": {map[string]any{"note": "hello"}, "", "note", true},
	} {
		t.Run(name, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", c.config)))
			t.Setenv("FAKEPROVIDER_UNRETURNED", c.unreturned)
			if c.remove != "" {
				setInAPI(t, c.remove, nil)
			}
			if got := scanned(t, h); (got.Status == scanDrifted) != c.drift || got.Status == scanUnreadable {
				b, _ := json.Marshal(got)
				t.Errorf("%s", b)
			}
		})
	}
}

// TestSecrets_UnreturnedPassword_WholeLife: a resource whose password the
// provider never returns is created, scanned clean, modified, given another
// secret and destroyed. Every scan says that the password is not known, the
// ledger keeps its fingerprint and reference, and no read is sent either.
func TestSecrets_UnreturnedPassword_WholeLife(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password,skip_snapshot")
	clean := func(when, reference string) string {
		t.Helper()
		got := scanned(t, h)
		if got.Status != scanClean || !reflect.DeepEqual(got.NotKnown, []string{"password"}) {
			b, _ := json.Marshal(got)
			t.Fatalf("%s: %s", when, b)
		}
		fp, refs := recordedPassword(t, h)
		if !strings.Contains(fp, core.RedactedMarkerKey) || refs != `{"$secret":{"name":"`+reference+`"}}` {
			t.Fatalf("%s, the ledger has %s from %s", when, fp, refs)
		}
		for _, args := range [][]string{
			{"status", "--drift", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments"},
			{"scan", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments"},
			{"scan", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments", "--type", "fake_vault", "--name", "b"},
		} {
			out, err := runUbx(t, nil, args...)
			if err != nil || !strings.Contains(out, "not known: "+vaultAddr+": password -- the provider returns no value there") {
				t.Errorf("%s, ubx %v: %v\n%s", when, args[:2], err, out)
			}
			out, err = runUbx(t, nil, append(args, "--json")...)
			if args[0] == "scan" && len(args) == 7 {
				continue // --json is for one resource
			}
			if err != nil || !strings.Contains(strings.Join(strings.Fields(out), ""), `"not_known":["password"]`) {
				t.Errorf("%s, ubx %v --json: %v\n%s", when, args[:2], err, out)
			}
		}
		return fp
	}

	vaultApplied(t, h, change("add b", vault("create", map[string]any{"password": ref("db_password"), "skip_snapshot": true, "note": "one"})))
	first := clean("created", "db_password")

	vaultApplied(t, h, change("the note", vault("modify", map[string]any{"password": ref("db_password"), "skip_snapshot": true, "note": "two"})))
	if fp := clean("modified", "db_password"); fp != first {
		t.Errorf("the fingerprint is %s, was %s", fp, first)
	}
	if held := inAPI(t); held["note"] != "two" || held["password"] != pwValue {
		t.Errorf("the provider holds %v", held)
	}

	vaultApplied(t, h, change("another password", vault("modify", map[string]any{"password": ref("other"), "skip_snapshot": true, "note": "two"})))
	if fp := clean("given another secret", "other"); fp == first {
		t.Error("the fingerprint is still the first one's")
	}
	if held := inAPI(t); held["password"] != otherValue {
		t.Error("the provider does not hold the other one")
	}

	vaultApplied(t, h, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{vaultAddr}})
	if _, err := os.Stat(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json")); !os.IsNotExist(err) {
		t.Errorf("it is still there: %v", err)
	}

	var full bool
	for _, sent := range readsSent(t) {
		if s := fmt.Sprint(sent); sent["password"] != nil || strings.Contains(s, "redacted") || strings.Contains(s, "ade-up") {
			t.Fatalf("a read was sent %v", sent)
		}
		full = full || sent["note"] == "two" && sent["skip_snapshot"] == true
	}
	if !full {
		t.Errorf("no read was sent the recorded state: %v", readsSent(t))
	}
}

// TestSecrets_UnreturnedPassword_AdoptedDrift: other drift, once adopted,
// takes neither the password's fingerprint nor its reference.
func TestSecrets_UnreturnedPassword_AdoptedDrift(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "password")
	vaultApplied(t, h, change("add b", vault("create", map[string]any{"password": ref("db_password"), "note": "one"})))
	was, _ := recordedPassword(t, h)
	setInAPI(t, "note", "somebody's")
	got := scanned(t, h)
	if b, _ := json.Marshal(got); got.Status != scanDrifted || len(got.Diff) != 1 || got.Diff[0].Path != "note" || !reflect.DeepEqual(got.NotKnown, []string{"password"}) {
		t.Fatalf("%s", b)
	}
	out := filepath.Join(t.TempDir(), "adopt.json")
	if msg, err := runUbx(t, nil, "scan", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments", "--type", "fake_vault", "--name", "b", "--out", out); exitCode(err) != 1 {
		t.Fatalf("%v\n%s", err, msg)
	}
	var p core.Proposal
	raw, _ := os.ReadFile(out)
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if _, err := core.Accept(core.Open(h.root), &p); err != nil {
		t.Fatal(err)
	}
	if now, refs := recordedPassword(t, h); now != was || !strings.Contains(refs, "db_password") {
		t.Errorf("the ledger has %s from %s, had %s", now, refs, was)
	}
	if got := scanned(t, h); got.Status != scanClean {
		t.Errorf("%+v", got)
	}
}

// TestScan_AdoptionSendsTheLookupAlone: the ledger holds nothing of a
// resource it does not know, or has destroyed.
func TestScan_AdoptionSendsTheLookupAlone(t *testing.T) {
	h := vaultStack(t)
	writeFile(t, filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-b.json"), `{"id":"vault-vault-b","name":"vault-b","note":"by hand"}`)
	var out scanServedJSON
	callToolJSON(t, h.session, "scan", map[string]any{"stack": "payments", "type": "fake_vault", "name": "b", "lookup": `{"name":"vault-b"}`}, &out)
	if r := out.Resources[0]; r.Status != scanUnmanaged || !strings.Contains(string(r.State), "by hand") || len(r.NotKnown) > 0 {
		t.Errorf("%+v", r)
	}
	if sent := readsSent(t); len(sent) != 1 || !reflect.DeepEqual(sent[0], map[string]any{"name": "vault-b"}) {
		t.Errorf("the read was sent %v", sent)
	}
}

// TestApply_AnEchoSettlesNothing: a modify has an unknown result, and the
// provider only repeats the changed attribute as each read was sent it. The
// modify is not recorded as applied, nor as not applied, whether it was
// made or not.
func TestApply_AnEchoSettlesNothing(t *testing.T) {
	for _, mode := range []string{"fail", "apply-then-fail"} {
		for _, echo := range []struct{ key, value string }{{"FAKEPROVIDER_ECHO", "1"}, {"FAKEPROVIDER_UNRETURNED", "skip_snapshot"}} {
			t.Run(mode+", "+echo.key, func(t *testing.T) {
				h := vaultStack(t)
				t.Setenv(echo.key, echo.value)
				vaultApplied(t, h, change("add b", vault("create", map[string]any{"note": "one", "skip_snapshot": true})))
				id := h.planApproved(t, change("snapshot", vault("modify", map[string]any{"note": "one", "skip_snapshot": false})))
				t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
				h.apply(t, id)
				first := lastApply(t, h.root, id)
				t.Setenv("FAKEPROVIDER_APPLY_MODE", "")
				h.apply(t, id)
				second := lastApply(t, h.root, id)
				b, _ := json.Marshal([]any{first, second})
				if s, _ := first.LastState(); s != core.ResourceStillUnknown {
					t.Errorf("the first attempt: %s", b)
				}
				if s, _ := second.LastState(); s != core.ResourceFailed || second.Reconciliation[len(second.Reconciliation)-1].Outcome != executor.OutcomeNotShown || !strings.Contains(string(b), "gives no value back for skip_snapshot") {
					t.Errorf("the second attempt: %s", b)
				}
				if out := h.apply(t, id); out.Outcome != outcomeApplied || inAPI(t)["skip_snapshot"] != false {
					t.Errorf("again: %+v", out.ApplyRecord)
				}
			})
		}
	}
}

// TestApply_WhatTheProviderKnowsSettlesIt: beside an attribute that is only
// repeated, one that the provider does know says whether the modify was made.
func TestApply_WhatTheProviderKnowsSettlesIt(t *testing.T) {
	for mode, want := range map[string]core.ResourceState{"fail": core.ResourceFailed, "apply-then-fail": core.ResourceApplied} {
		t.Run(mode, func(t *testing.T) {
			h := vaultStack(t)
			t.Setenv("FAKEPROVIDER_UNRETURNED", "skip_snapshot")
			vaultApplied(t, h, change("add b", vault("create", map[string]any{"note": "one", "skip_snapshot": true})))
			id := h.planApproved(t, change("both", vault("modify", map[string]any{"note": "two", "skip_snapshot": false})))
			t.Setenv("FAKEPROVIDER_APPLY_MODE", mode)
			h.apply(t, id)
			ra := lastApply(t, h.root, id)
			if s, _ := ra.LastState(); s != want {
				b, _ := json.Marshal(ra)
				t.Errorf("%s, want %s: %s", s, want, b)
			}
		})
	}
}

// TestApply_AnEchoDoesNotMakeAGoneResourcePresent: a destroy went through
// while the provider said it failed. A provider that answers with the state it
// is sent would say that the resource is there.
func TestApply_AnEchoDoesNotMakeAGoneResourcePresent(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_ECHO", "1")
	vaultApplied(t, h, change("add b", vault("create", map[string]any{"note": "one", "skip_snapshot": true})))
	id := h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "remove b"}, "destroys": []any{vaultAddr}})
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "apply-then-fail")
	out := h.apply(t, id)
	ra := lastApply(t, h.root, id)
	if s, _ := ra.LastState(); s != core.ResourceApplied || ra.Reconciliation[len(ra.Reconciliation)-1].Outcome != executor.OutcomeDestroyed {
		b, _ := json.Marshal(out)
		t.Errorf("%s", b)
	}
}

// TestSecrets_RevertMadeBefore: a revert that an older ubx made has the hash
// of a read that sent the lookup alone, so what the provider does not return
// was missing from it. It is refused, and says to look and plan again. One
// made now is applied.
func TestSecrets_RevertMadeBefore(t *testing.T) {
	for _, older := range []bool{true, false} {
		t.Run(fmt.Sprint(older), func(t *testing.T) {
			h := vaultStack(t)
			t.Setenv("FAKEPROVIDER_UNRETURNED", "password,skip_snapshot")
			vaultApplied(t, h, change("add b", vault("create", map[string]any{"password": ref("db_password"), "skip_snapshot": true, "note": "one"})))
			setInAPI(t, "note", "somebody's")
			out := filepath.Join(t.TempDir(), "revert.json")
			if msg, err := runUbx(t, nil, "scan", "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--stack", "payments", "--type", "fake_vault", "--name", "b", "--propose", "revert", "--out", out); exitCode(err) != 1 {
				t.Fatalf("%v\n%s", err, msg)
			}
			raw, _ := os.ReadFile(out)
			var p core.Proposal
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatalf("%v: %s", err, raw)
			}
			if older {
				hash, err := core.ObservedHash(json.RawMessage(`{"id":"vault-vault-b","name":"vault-b","note":"somebody's","password":null,"skip_snapshot":null}`))
				if err != nil {
					t.Fatal(err)
				}
				p.Resolution.Inputs[0].ObservedHash, p.ID = hash, ""
				p.Delta.Modifies[0].Before["skip_snapshot"], p.Delta.Modifies[0].After["skip_snapshot"] = json.RawMessage("null"), json.RawMessage("true")
			}
			withConfigSearchDir(t, h.root)
			msg, err := runUbx(t, nil, "ship", savePlan(t, h.root, &p), "--provider", fakeProviderBinary, "--ledger-dir", h.root, "--yes")
			if older {
				if err == nil || inAPI(t)["note"] != "somebody's" {
					t.Errorf("applied: %s", msg)
				}
				saysAll(t, "the refusal", fmt.Sprint(msg, err), []string{"changed again since this was planned", "Plan it again"})
				return
			}
			if err != nil || inAPI(t)["note"] != "one" || inAPI(t)["password"] != pwValue {
				t.Errorf("%v\n%s", err, msg)
			}
			if got := scanned(t, h); got.Status != scanClean {
				t.Errorf("%+v", got)
			}
			if fp, refs := recordedPassword(t, h); !strings.Contains(fp, core.RedactedMarkerKey) || refs == "" {
				t.Errorf("the ledger has %s from %s", fp, refs)
			}
		})
	}
}

// TestScan_AnUnreturnedChangeIsNotSeen: somebody changes an ordinary
// attribute that the provider does not return. The scan is clean, and state
// has what ubx sent. Nothing can tell, so both descriptions say so.
func TestScan_AnUnreturnedChangeIsNotSeen(t *testing.T) {
	h := vaultStack(t)
	t.Setenv("FAKEPROVIDER_UNRETURNED", "skip_snapshot")
	vaultApplied(t, h, change("add b", vault("create", map[string]any{"skip_snapshot": true})))
	setInAPI(t, "skip_snapshot", false)
	if got := scanned(t, h); got.Status != scanClean || len(got.NotKnown) > 0 {
		t.Errorf("%+v", got)
	}
	var out stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": vaultAddr}, &out)
	if !strings.Contains(string(out.State), `"skip_snapshot":true`) {
		t.Errorf("%s", out.State)
	}
}
