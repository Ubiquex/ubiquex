package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// testdata/ledger_v2_dotted was written by the ubx before UBI-357, with the
// fake provider and without a change by hand, and api has what the provider
// then held. A create made one resource for each case, with "x.y" as a key of
// the map keyed in most of them, and a modify of each followed. ubx recorded
// all of those as applied. Last, one more is approved and not applied, and
// .ubx/plans has two that nobody approved.

const (
	oldChanged = "dead599a8a8ee01cfe0f3c6bcf5f53c87035c7b45fcee1f7655652389082777a"
	oldRemoved = "a0e2ab58271ed769998194a8332509a2ab5cb14250263277deb895819a70be90"
	oldAdded   = "96609bb149de9248c131fad7330e5b5a1933c5bf58b618cb71d9a531d80114ce"
	oldBeside  = "edac653cee481474304aa4f4fdeb046baf1cc27604d1cf810cb6a99251a37b1e"
	oldSecret  = "2a9d7bc7f838a54d1917d77aaa84f73f279d40ab79160cb781e250dac945976b"
	oldWaiting = "7a34d6b7037f760fb3d5be85bc6a7f38aeb43d7edb03fc5cf59550bf727e67da"
	oldDraft   = "2c6538977460dbd6ca6aee2469aa288d4a96a3be450792cadb9ef1f0fc9c7d69"
	oldNoDot   = "4cc7121136bd328f09393cbd0e3b2975aa013489db57d6b4982034dae5696e38"
)

// oldStack is a served copy of that ledger, with its provider.
func oldStack(t *testing.T) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	from := filepath.Join("testdata", "ledger_v2_dotted")
	for path, content := range snapshot(t, from) {
		to := filepath.Join(h.root, path)
		if in, ok := strings.CutPrefix(path, "api"+string(filepath.Separator)); ok {
			to = filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), in)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, to, content)
	}
	withConfigSearchDir(t, h.root)
	return newChangeHarnessFor(t, h.root, vaultAddr)
}

func oldAddr(name string) string { return "payments.fake_vault." + name }

// keyedOf is the map keyed that the provider has, and that the ledger has.
func keyedOf(t *testing.T, h *changeHarness, name string) (api, ledger string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "vault-"+name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var out stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": oldAddr(name)}, &out)
	keyed := func(raw []byte) string {
		var m obj
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return asHeld(t, m["keyed"])
	}
	return keyed(raw), keyed(out.State)
}

func scannedOld(t *testing.T, h *changeHarness, name string) scanServedResource {
	t.Helper()
	var out scanServedJSON
	callToolJSON(t, h.session, "scan", obj{"stack": "payments", "address": oldAddr(name)}, &out)
	return out.Resources[0]
}

// TestOldLedger_WhatItSays: where the recorded state settles which key was
// meant, the state has the change there and a scan shows that the provider
// does not. Where it does not, the state says so. No file changes, and all of
// it still verifies.
func TestOldLedger_WhatItSays(t *testing.T) {
	h := oldStack(t)
	before := snapshot(t, h.root)
	unsettled := `{"$unsettled":{"path":"keyed.x.y","proposal":"` + oldBeside + `"}}`
	for name, c := range map[string]struct {
		api, ledger, status string
		diff                []string
	}{
		"changed": {`{"k":{"label":"k"},"x":{},"x.y":{"label":"a"}}`, `{"k":{"label":"k"},"x.y":{"label":"b"}}`, scanDrifted, []string{"keyed.x", `keyed["x.y"].label`}},
		"removed": {`{"k":{"label":"k"},"x.y":{"label":"a"}}`, `{"k":{"label":"k"}}`, scanDrifted, []string{`keyed["x.y"]`}},
		"added":   {`{"k":{"label":"k"},"x":{}}`, `{"k":{"label":"k"},"x.y":{"label":"b"}}`, scanDrifted, []string{"keyed.x", `keyed["x.y"]`}},
		"beside":  {`{"x":{"label":"x"}}`, `{"x":{"label":"x","y":` + unsettled + `},"x.y":` + unsettled + `}`, scanDrifted, []string{"keyed.x.y", `keyed["x.y"]`}},
		"plain":   {`{"k":{"label":"b"}}`, `{"k":{"label":"b"}}`, scanClean, nil},
		"waiting": {`{"x.y":{"label":"a"}}`, `{"x.y":{"label":"a"}}`, scanClean, nil},
	} {
		api, ledger := keyedOf(t, h, name)
		if api != c.api || ledger != c.ledger {
			t.Errorf("%s: the provider has %s, want %s\nthe ledger has %s, want %s", name, api, c.api, ledger, c.ledger)
		}
		got := scannedOld(t, h, name)
		var paths []string
		for _, d := range got.Diff {
			paths = append(paths, d.Path)
		}
		if got.Status != c.status || !reflect.DeepEqual(paths, c.diff) {
			t.Errorf("%s: scan says %s at %q, want %s at %q", name, got.Status, paths, c.status, c.diff)
		}
	}
	// The apply record has a secret's path the old way. It is still known.
	if got := scannedOld(t, h, "secret"); got.Status != scanClean {
		t.Errorf("secret: %+v", got)
	}
	refs, err := core.Open(h.root).SecretReferences(core.Address{Stack: "payments", Type: "fake_vault", Name: "secret"})
	if err != nil || !strings.Contains(string(refs[`keyed["x.y"].token`]), `"db_password"`) || len(refs) != 1 {
		t.Errorf("the secret behind it: %s, %v", refs, err)
	}

	// why has it too, and names the change that it is because of.
	var why whyServedJSON
	callToolJSON(t, h.session, "why", obj{"stack": "payments", "subject": oldAddr("beside"), "attribute": `keyed["x.y"]`}, &why)
	if len(why.Attributes) != 1 || !strings.Contains(string(why.Attributes[0].Value), "$unsettled") || why.Records[*why.Attributes[0].SetBy].Proposal != oldBeside {
		t.Errorf("why: %+v", why.Attributes)
	}
	for name, says := range map[string]string{"changed": `keyed["x.y"].label:`, "beside": `keyed["x.y"]:`} {
		if text := ubx(t, "blame", oldAddr(name), "--ledger-dir", h.root); !strings.Contains(text, says) {
			t.Errorf("ubx blame does not have %s:\n%s", says, text)
		}
	}

	verify := ubx(t, "verify", "--ledger-dir", h.root)
	saysAll(t, "ubx verify", verify, []string{"8 proposal(s) checked", "chain: intact", "acceptance: 8 re-derived", "wrong place: 4 change(s)"})
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("reading it changed %q", got)
	}
}

// TestOldLedger_WrongPlace: ubx verify lists each change that went to another
// attribute than it was meant for, or may have, and nothing else. why says so
// of the change itself.
func TestOldLedger_WrongPlace(t *testing.T) {
	h := oldStack(t)
	want := []wrongPlaceJSON{
		{Proposal: oldChanged, Address: oldAddr("changed"), Path: "keyed.x.y.label", MeantFor: []string{`keyed["x.y"].label`}, WentTo: "keyed.x.y.label"},
		{Proposal: oldRemoved, Address: oldAddr("removed"), Path: "keyed.x.y", MeantFor: []string{`keyed["x.y"]`}, WentTo: "keyed.x.y"},
		{Proposal: oldAdded, Address: oldAddr("added"), Path: "keyed.x.y", MeantFor: []string{`keyed["x.y"]`}, WentTo: "keyed.x.y"},
		{Proposal: oldBeside, Address: oldAddr("beside"), Path: "keyed.x.y", MeantFor: []string{"keyed.x.y", `keyed["x.y"]`}, WentTo: "keyed.x.y"},
	}
	check := func(what string, got, want []wrongPlaceJSON) {
		t.Helper()
		for i := range got {
			if got[i].AppliedAt == "" || got[i].Detail == "" {
				t.Errorf("%s: %+v", what, got[i])
			}
			got[i].AppliedAt, got[i].Detail = "", ""
		}
		if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%+v, want\n%+v", what, got, want)
		}
	}
	var verified verifyJSON
	if err := json.Unmarshal([]byte(ubx(t, "verify", "--json", "--ledger-dir", h.root)), &verified); err != nil {
		t.Fatal(err)
	}
	check("ubx verify", verified.WrongPlace, want)

	for _, w := range append(want, wrongPlaceJSON{Proposal: oldSecret, Address: oldAddr("secret")}) {
		var only []wrongPlaceJSON
		if w.Path != "" {
			only = []wrongPlaceJSON{w}
		}
		for _, subject := range []string{w.Proposal, w.Address} {
			var why whyServedJSON
			callToolJSON(t, h.session, "why", obj{"stack": "payments", "subject": subject}, &why)
			check("why "+subject, why.Records[0].WrongPlace, only)
			if text := ubx(t, "why", subject, "--ledger-dir", h.root); strings.Contains(text, "wrong place: 1 change(s)") != (len(only) == 1) {
				t.Errorf("ubx why %s: %s", subject, text)
			}
		}
	}
}

// TestOldLedger_ApprovedThen: a change that was approved under the older ubx
// goes to the key it was approved for. The approver saw a path that can be read
// two ways, and the recorded state settles which it is.
func TestOldLedger_ApprovedThen(t *testing.T) {
	h := oldStack(t)
	if out := h.apply(t, oldWaiting); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	if api, ledger := keyedOf(t, h, "waiting"); api != `{"x.y":{"label":"b"}}` || ledger != api {
		t.Errorf("the provider has %s, the ledger %s", api, ledger)
	}
	if got := scannedOld(t, h, "waiting"); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
	if verify := ubx(t, "verify", "--ledger-dir", h.root); !strings.Contains(verify, "wrong place: 4 change(s)") {
		t.Errorf("it counts as misplaced: %s", verify)
	}
}

// TestOldLedger_Drafts: a plan of an older ubx that nobody approved yet has to
// be made again if a path in it would be shown as something else. Any other
// still ships.
func TestOldLedger_Drafts(t *testing.T) {
	h := oldStack(t)
	before := snapshot(t, h.root)
	out, err := runUbx(t, nil, "ship", oldDraft, "--yes", "--ledger-dir", h.root)
	if err == nil {
		t.Fatalf("it shipped: %s", out)
	}
	saysAll(t, "ubx ship", out+errText(err), []string{"an older ubx planned it", `what it calls keyed.x.y.label is keyed["x.y"].label`})
	for path := range snapshot(t, h.root) {
		if _, had := before[path]; !had && strings.HasPrefix(path, "ledger") {
			t.Errorf("it left %s", path)
		}
	}
	ubx(t, "ship", oldNoDot, "--yes", "--ledger-dir", h.root)
	if got := scannedOld(t, h, "draft"); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
}

// scanOld has ubx scan propose to adopt or to revert, and gives the proposal.
func scanOld(t *testing.T, h *changeHarness, name, propose string) (*core.Proposal, string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "p.json")
	out, err := runUbx(t, nil, "scan", "--type", "fake_vault", "--name", name, "--stack", "payments", "--ledger-dir", h.root, "--no-attribution", "--propose", propose, "--out", file)
	raw, rerr := os.ReadFile(file)
	if rerr != nil {
		return nil, out, err
	}
	var p core.Proposal
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return &p, out, nil
}

// TestOldLedger_Settled: a scan's findings can be adopted, which makes the
// ledger say what is there, or reverted, which makes the change that was meant.
func TestOldLedger_Settled(t *testing.T) {
	for _, name := range []string{"changed", "removed", "added"} {
		for _, propose := range []string{"adopt", "revert"} {
			t.Run(name+", "+propose, func(t *testing.T) {
				h := oldStack(t)
				held, meant := keyedOf(t, h, name)
				p, out, err := scanOld(t, h, name, propose)
				if p == nil {
					t.Fatalf("%s %v", out, err)
				}
				id := accepted(t, h, p)
				want := held
				if propose == "revert" {
					ubx(t, "ship", id, "--provider", fakeProviderBinary, "--yes", "--ledger-dir", h.root)
					want = meant
				}
				if api, ledger := keyedOf(t, h, name); api != want || ledger != want {
					t.Errorf("the provider has %s, the ledger %s, want %s", api, ledger, want)
				}
				if got := scannedOld(t, h, name); got.Status != scanClean {
					t.Errorf("scan: %+v", got)
				}
			})
		}
	}
}

// TestOldLedger_Unsettled: what the ledger does not say is not used for
// anything, until somebody adopts what is there.
func TestOldLedger_Unsettled(t *testing.T) {
	h := oldStack(t)
	const says = "the ledger does not say what is there"
	if p, out, err := scanOld(t, h, "beside", "revert"); p != nil || !strings.Contains(out+errText(err), says) {
		t.Errorf("a revert: %s %v", out, err)
	}
	for _, path := range []string{`keyed["x.y"].label`, `keyed["x.y"]`, "keyed.x", "keyed"} {
		msg := callToolError(t, h.session, "plan", obj{"stack": "payments", "intent": change("read it",
			obj{"type": "fake_vault", "name": "reader", "op": "create", "config": obj{"name": "vault-reader", "note": obj{"$ref": obj{"to": oldAddr("beside") + "." + path}}}})})
		if !strings.Contains(msg, says) {
			t.Errorf("a $ref to %s: %s", path, msg)
		}
	}
	// The rest of it is ordinary, and a change of it has to wait: it is
	// drifted.
	id := h.planApproved(t, change("a note", obj{"type": "fake_vault", "name": "beside", "op": "modify", "config": obj{"name": "vault-beside", "note": "n"}}))
	if out := h.apply(t, id); out.Outcome == outcomeApplied {
		t.Errorf("it was applied: %+v", out)
	}

	p, out, err := scanOld(t, h, "beside", "adopt")
	if p == nil {
		t.Fatalf("%s %v", out, err)
	}
	accepted(t, h, p)
	if api, ledger := keyedOf(t, h, "beside"); api != ledger || api != `{"x":{"label":"x"}}` {
		t.Errorf("the provider has %s, the ledger %s", api, ledger)
	}
	if got := scannedOld(t, h, "beside"); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
	if verify := ubx(t, "verify", "--ledger-dir", h.root); !strings.Contains(verify, "chain: intact") || !strings.Contains(verify, "wrong place: 4") {
		t.Errorf("%s", verify)
	}
}
