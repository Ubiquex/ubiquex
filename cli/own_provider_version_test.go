package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-381. A plan has the version of each provider that it needs, also of
// ubx's own, and is applied with that or not at all. The providers here are
// acquired as real ones are, from mirrors, so nothing below is swapped out.

// pinnedKinds are the two ways that a stack pins a provider with a version.
var pinnedKinds = map[string]struct {
	name   string // in the ledger
	schema string // core.ProviderRef.Schema
}{
	core.ProviderUbx:       {"vault", "ubiquex/vault"},
	core.ProviderTerraform: {"ubiquex/vault", ""},
}

// pinnedStack is a stack with the fake vault provider pinned to 1.4.0 in one
// of those ways. 1.5.0 is there too, and so is acme's.
type pinnedStack struct {
	*changeHarness
	kind, log string
}

const pinnedProgram = "1.3.0"

func newPinnedStack(t *testing.T, kind string) *pinnedStack {
	t.Helper()
	noCloudCredentials(t)
	schemas, programs, providers := t.TempDir(), t.TempDir(), t.TempDir()
	s := &pinnedStack{log: filepath.Join(t.TempDir(), "started"), kind: kind}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	put := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program := func(says string) string {
		return "#!/bin/sh\necho " + says + " >> '" + s.log + "'\nexec '" + fakeProviderBinary + "' \"$@\"\n"
	}
	for _, source := range []string{"ubiquex", "acme"} {
		for _, version := range []string{"1.4.0", "1.5.0"} {
			at := filepath.Join(source, "vault", version)
			put(filepath.Join(schemas, at, "manifest.json"), `{"provider":"vault","version":"`+version+`","schema_format":3,"generated_by_binary_version":"`+pinnedProgram+`"}`)
			put(filepath.Join(providers, at, platform, "provider"), program(at))
		}
	}
	put(filepath.Join(programs, pinnedProgram, platform, "ubx-provider-dynamic"), program("${UBX_SNAPSHOT_PATH#"+schemas+"/}"))
	t.Setenv("UBX_SCHEMA_MIRROR", schemas)
	t.Setenv("UBX_DYNAMIC_PROVIDER_MIRROR", programs)
	t.Setenv("UBX_PROVIDER_DYNAMIC_EXACT", "1")
	t.Setenv("UBX_PROVIDER_DYNAMIC_REPO", "")
	t.Setenv("UBX_PROVIDER_MIRROR", providers)
	t.Setenv("FAKEPROVIDER_MODE", "vault-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	root := t.TempDir()
	s.changeHarness = &changeHarness{root: root}
	s.pin(t, "ubiquex", "1.4.0")
	return s
}

// pin changes what the stack pins, and starts the server again.
func (s *pinnedStack) pin(t *testing.T, source, version string) {
	t.Helper()
	p := core.SettingsProvider{Kind: s.kind, Source: source + "/vault", Version: version}
	if s.kind == core.ProviderUbx {
		p.Name = "vault"
	}
	l := core.Open(s.root)
	if now, _, err := l.Settings("payments"); err != nil {
		t.Fatal(err)
	} else if now == nil || !reflect.DeepEqual(now.Providers, []core.SettingsProvider{p}) {
		recordSettings(t, l, "payments", with(p))
	}
	s.changeHarness = newChangeHarnessFor(t, s.root, vaultAddr)
	s.started(t)
}

// started is which schemas or providers were started since it was last asked.
func (s *pinnedStack) started(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(s.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_ = os.Remove(s.log)
	lines := strings.Fields(string(raw))
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), " ")
}

func (s *pinnedStack) recorded(t *testing.T, id string) *core.Proposal {
	t.Helper()
	p, err := core.Open(s.root).Read(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func providerIn(t *testing.T, raw json.RawMessage) *core.ProviderRef {
	t.Helper()
	var node struct{ Provider *core.ProviderRef }
	if err := json.Unmarshal(raw, &node); err != nil {
		t.Fatal(err)
	}
	return node.Provider
}

func noted(text string) obj { return vault("modify", obj{"note": text}) }

// TestPlan_RecordsThePinnedVersion: whatever makes a plan records which version
// of which provider it was made with, state shows it, and the record of an
// apply has the program that ran.
func TestPlan_RecordsThePinnedVersion(t *testing.T) {
	for kind, k := range pinnedKinds {
		t.Run(kind, func(t *testing.T) {
			s := newPinnedStack(t, kind)
			want := core.ProviderRef{Source: k.name, Version: "1.4.0", Schema: k.schema}
			is := func(what string, got *core.ProviderRef) {
				t.Helper()
				if got == nil || *got != want {
					t.Errorf("%s records %+v, want %+v", what, got, want)
				}
			}
			program := func(rec *core.ApplyRecord) {
				t.Helper()
				ran, ok := rec.ProviderPrograms[k.name]
				if own := kind == core.ProviderUbx; ok != own || own && (ran.Program != "ubx-provider-dynamic" || ran.Version != pinnedProgram || !strings.Contains(ran.Note, "UBX_DYNAMIC_PROVIDER_MIRROR")) {
					t.Errorf("the apply record has %+v", rec.ProviderPrograms)
				}
			}

			created := s.planApproved(t, change("add b", vault("create", obj{"note": "one"})))
			is("a create", providerIn(t, s.recorded(t, created).Delta.Creates[0]))
			out := s.apply(t, created)
			program(out.ApplyRecord)
			attempts, err := core.Open(s.root).ApplyAttempts(created)
			if err != nil || len(attempts) != 1 {
				t.Fatalf("%v, %v", attempts, err)
			}
			program(attempts[0])
			var state stateJSON
			callToolJSON(t, s.session, "state", obj{"stack": "payments", "address": vaultAddr}, &state)
			is("state", state.Provider)

			modified := vaultApplied(t, s.changeHarness, change("two", noted("two")))
			is("a modify", s.recorded(t, modified).Delta.Modifies[0].Provider)
			restored := s.restored(t, created).ProposalHash
			is("a restore", s.recorded(t, restored).Delta.Modifies[0].Provider)

			setInAPI(t, "note", "by hand")
			undo := s.reconcile(t, core.ReconcileUndo)
			s.approveAll(t, undo)
			p := s.recorded(t, undo.ProposalHash)
			is("an undo", p.ReadWith(paymentsAddr("fake_vault", "b")))
			if p.Delta.Modifies[0].Provider != nil {
				t.Error("an undo has a provider on its modify, which says that it restates the declaration")
			}
			if out := s.apply(t, undo.ProposalHash); out.Outcome != outcomeApplied {
				t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
			} else {
				program(out.ApplyRecord)
			}
			setInAPI(t, "note", "by hand")
			keep := s.reconcile(t, core.ReconcileKeep)
			s.approveAll(t, keep)
			is("a keep", s.recorded(t, keep.ProposalHash).ReadWith(paymentsAddr("fake_vault", "b")))

			// What another stack made, found by this one.
			settings, _, err := core.Open(s.root).Settings("payments")
			if err != nil {
				t.Fatal(err)
			}
			configured := settings.Providers
			lookup := `{"id":"vault-vault-b"}`
			tfstate := filepath.Join(t.TempDir(), "terraform.tfstate")
			writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[{"mode":"managed","type":"fake_vault","name":"b","provider":"provider[\"registry.terraform.io/ubiquex/vault\"]","instances":[{"schema_version":0,"attributes":`+lookup+`}]}]}`)
			for how, args := range map[string][]string{
				"one":     {"--type", "fake_vault", "--name", "b", "--lookup", lookup},
				"tfstate": {"--all", "--tfstate", tfstate},
			} {
				dir := stackIn(t, "payments", func(s *core.StackSettings) { s.Providers = configured })
				if how == "tfstate" {
					args = append(args, "--out-dir", filepath.Join(dir, ".ubx", "plans"))
				}
				out, err := runUbx(t, nil, append([]string{"scan", "--ledger", dir}, args...)...)
				plans, _ := filepath.Glob(filepath.Join(dir, ".ubx", "plans", "*.json"))
				if exitCode(err) > 1 || len(plans) != 1 {
					t.Fatalf("%s: %v, %d plans\n%s", how, err, len(plans), out)
				}
				raw, err := os.ReadFile(plans[0])
				if err != nil {
					t.Fatal(err)
				}
				adoption, err := core.DecodeProposal(raw)
				if err != nil {
					t.Fatal(err)
				}
				is("an adoption, "+how, adoption.ReadWith(paymentsAddr("fake_vault", "b")))
			}

			destroy := change("remove b")
			destroy["destroys"] = []any{vaultAddr}
			destroyed := s.planApproved(t, destroy)
			is("a destroy", s.recorded(t, destroyed).Delta.Destroys[0].Provider)
			if out := s.apply(t, destroyed); out.Outcome != outcomeApplied {
				t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			ubx(t, "verify", "--ledger", s.root)
		})
	}
}

// TestApply_RefusesAnotherVersion: the stack pins something else than when the
// plan was made. The apply tool, ubx accept and ubx ship say the same for every
// kind of provider, before one is started, and nothing is sent. With the old
// pin back the plan is applied.
func TestApply_RefusesAnotherVersion(t *testing.T) {
	type pin struct{ source, version string }
	for kind, k := range pinnedKinds {
		now := []pin{{"ubiquex", "1.5.0"}}
		if kind == core.ProviderUbx {
			// The ledger has the name vault for both.
			now = append(now, pin{"acme", "1.4.0"})
		}
		for _, now := range now {
			t.Run(kind+", "+now.source+" "+now.version, func(t *testing.T) {
				s := newPinnedStack(t, kind)
				vaultApplied(t, s.changeHarness, change("add b", vault("create", obj{"note": "one"})))
				setInAPI(t, "note", "by hand")
				for name, plan := range map[string]func() string{
					"a modify": func() string { return s.plan(t, change("two", noted("two"))).ProposalHash },
					"a create": func() string { return s.plan(t, change("add c", vaultAs("c", "create", obj{}))).ProposalHash },
					"a destroy": func() string {
						destroy := change("remove b")
						destroy["destroys"] = []any{vaultAddr}
						return s.plan(t, destroy).ProposalHash
					},
					"an undo": func() string { return s.reconcile(t, core.ReconcileUndo).ProposalHash },
				} {
					s.pin(t, "ubiquex", "1.4.0")
					hash := plan()
					api := asHeld(t, inAPI(t))
					refused := func(by, msg string) {
						t.Helper()
						for _, want := range []string{core.ErrOtherProviderVersion.Error(), `provider "` + k.name + `"`, "1.4.0 then", now.version + " now", "Plan the change again", "or pin"} {
							if !strings.Contains(msg, want) {
								t.Errorf("%s, %s does not say %q: %s", name, by, want, msg)
							}
						}
						if started := s.started(t); started != "" {
							t.Errorf("%s, %s started %s", name, by, started)
						}
						if held := asHeld(t, inAPI(t)); held != api {
							t.Errorf("%s, %s: the provider has %s, and had %s", name, by, held, api)
						}
					}
					s.pin(t, now.source, now.version)
					hash = asIfPlannedNow(t, s.root, hash)
					before := snapshot(t, s.root)
					for by, args := range map[string][]string{
						"ubx ship":   {"ship", hash, "--yes", "--confirm-destroys"},
						"ubx accept": {"accept", planFilePath(s.root, hash), "--confirm-destroys"},
					} {
						out, err := runUbx(t, nil, append(args, "--ledger", s.root)...)
						if exitCode(err) != 1 {
							t.Errorf("%s, %s ended with %d", name, by, exitCode(err))
						}
						refused(by, out+errText(err))
					}
					if got := changed(before, snapshot(t, s.root)); len(got) > 0 {
						t.Errorf("%s: a refused command left %v", name, got)
					}
				}

				// Approved before the pin changed.
				setInAPI(t, "note", "one")
				s.pin(t, "ubiquex", "1.4.0")
				hash := s.planApproved(t, change("two", noted("two")))
				s.pin(t, now.source, now.version)
				api := asHeld(t, inAPI(t))
				msg := s.applyError(t, hash)
				out, err := runUbx(t, nil, "ship", hash, "--ledger", s.root)
				if exitCode(err) != 1 {
					t.Errorf("ubx ship of an approved change ended with %d", exitCode(err))
				}
				for by, msg := range map[string]string{"apply": msg, "ubx ship": out + errText(err)} {
					if !strings.Contains(msg, core.ErrOtherProviderVersion.Error()) || !strings.Contains(msg, "not applied") && !strings.Contains(msg, "nothing was applied") {
						t.Errorf("%s of an approved change: %s", by, msg)
					}
				}
				if started, held := s.started(t), asHeld(t, inAPI(t)); started != "" || held != api {
					t.Errorf("started %q, and the provider has %s", started, held)
				}
				if attempts, err := core.Open(s.root).ApplyAttempts(hash); err != nil || len(attempts) != 0 {
					t.Errorf("an attempt was recorded: %v, %v", attempts, err)
				}

				// It can't be applied any more, so a new plan does not mention it.
				if out := s.plan(t, change("three", noted("three"))); len(out.UnappliedChanges) != 0 {
					t.Errorf("a new plan names %+v", out.UnappliedChanges)
				}
				intent, err := json.Marshal(obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": obj{"summary": "three"}, "resources": []any{noted("three")}})
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(t.TempDir(), "three.json")
				writeFile(t, file, string(intent))
				if out := ubx(t, "plan", file, "--ledger", s.root); strings.Contains(out, hash[:12]) {
					t.Errorf("ubx plan names it: %s", out)
				}

				s.pin(t, "ubiquex", "1.4.0")
				if out := s.apply(t, hash); out.Outcome != outcomeApplied {
					t.Fatalf("with the old pin: %s: %+v", out.Outcome, out.ApplyRecord)
				}
				// What went through is not held against the plan.
				s.pin(t, now.source, now.version)
				if out := s.apply(t, hash); out.Outcome != "already_applied" {
					t.Errorf("once more: %s", out.Outcome)
				}
			})
		}
	}
}

// asIfPlannedNow is a plan of the stack in root that the ledger has not moved
// past, so that nothing but its content is wrong. It returns its new hash.
func asIfPlannedNow(t *testing.T, root, hash string) string {
	t.Helper()
	p, err := readPlanFile(inDir(root), hash)
	if err != nil {
		t.Fatal(err)
	}
	p.Parent = ledgerHead(t, root)
	return savePlan(t, root, p)
}

// TestScan_AfterAnotherPin: a change of the version hides no resource, from the
// scan tool, `ubx scan`, `ubx scan --propose` or `ubx render`, and each reads
// with the version that is pinned now. The proposal has that version. Another
// schema source under the same name is another provider, and is refused.
func TestScan_AfterAnotherPin(t *testing.T) {
	for kind, k := range pinnedKinds {
		t.Run(kind, func(t *testing.T) {
			s := newPinnedStack(t, kind)
			vaultApplied(t, s.changeHarness, change("add b", vault("create", obj{"note": "one"})))
			setInAPI(t, "note", "by hand")
			scan := func(want int, more ...string) string {
				t.Helper()
				out, err := runUbx(t, nil, append([]string{"scan", "--ledger", s.root}, more...)...)
				if exitCode(err) != want {
					t.Errorf("scan %v ended with %d, want %d: %v\n%s", more, exitCode(err), want, err, out)
				}
				return out + errText(err)
			}
			says := readThroughNote("1.5.0", "1.4.0")
			if out := scan(1, "--propose", "adopt"); strings.Contains(out, "read through version") {
				t.Errorf("nothing changed: %s", out)
			}

			s.pin(t, "ubiquex", "1.5.0")
			if got := scanned(t, s.changeHarness); got.Status != scanDrifted || got.RecordedVersion != "1.4.0" || got.ReadVersion != "1.5.0" {
				t.Errorf("the scan tool: %+v", got)
			}
			if out := scan(1); !strings.Contains(out, says) {
				t.Errorf("a look: %s", out)
			}
			writeFile(t, filepath.Join(s.root, "main.go"), goSDKMarkerFile)
			if out := ubx(t, "render", "--sync-overrides", "--ledger", s.root); !strings.Contains(out, "by hand") {
				t.Errorf("ubx render: %s", out)
			}
			for _, propose := range []string{"revert", "adopt"} {
				s.started(t)
				out := scan(1, "--propose", propose)
				if !strings.Contains(out, says) || !strings.Contains(out, "1 proposal(s) saved") || s.started(t) != "ubiquex/vault/1.5.0" {
					t.Errorf("--propose %s: %s", propose, out)
				}
				raw, err := os.ReadFile(planFilePath(s.root, mustFullHash(t, s.root, mustExtractShipHash(t, out))))
				if err != nil {
					t.Fatal(err)
				}
				p, err := core.DecodeProposal(raw)
				if err != nil {
					t.Fatal(err)
				}
				if got := p.ReadWith(paymentsAddr("fake_vault", "b")); got == nil || *got != (core.ProviderRef{Source: k.name, Version: "1.5.0", Schema: k.schema}) {
					t.Errorf("--propose %s records %+v", propose, got)
				}
				if propose == "adopt" {
					ubx(t, "ship", mustExtractShipHash(t, out), "--yes", "--ledger", s.root)
				}
			}
			if got := recordedState(t, s.changeHarness, vaultAddr); got["note"] != "by hand" {
				t.Errorf("adopted: %v", got)
			}

			if kind == core.ProviderUbx {
				s.pin(t, "acme", "1.4.0")
				for by, msg := range map[string]string{"a look": scan(2), "--propose": scan(2, "--propose", "adopt"), "the tool": scanned(t, s.changeHarness).Reason} {
					if !strings.Contains(msg, "the ledger recorded ubiquex/vault as provider vault") || !strings.Contains(msg, "has acme/vault") {
						t.Errorf("%s, another source: %s", by, msg)
					}
				}
				if started := s.started(t); started != "" {
					t.Errorf("another source was started: %s", started)
				}
			}
		})
	}
}

func mustFullHash(t *testing.T, root, short string) string {
	t.Helper()
	full, _, err := resolvePlanHash(inDir(root), short)
	if err != nil {
		t.Fatal(err)
	}
	return full
}

// testdata/ledger_unversioned was written by the ubx before UBI-381 with
// ubiquex/vault 1.4.0 of ubx's own providers, and says "version": "" for it. a
// and b were created in one change, a was changed, and a change to b is
// approved and not applied. api has what the provider then held.
const (
	unversionedCreated = "92bd44c19b2bb5fa2d5076e1bea3f3947a2a5f449968819f5e1a9c5c228f3bbd"
	unversionedWaiting = "bf2ce5875be36c5e1828e55910827dd8b5f387f2edfa5b556ddb7b61f4b56adb"
)

// TestLedgerWithoutVersions: an empty version means that it was not recorded.
// Nothing is refused over it, whatever the stack pins now.
func TestLedgerWithoutVersions(t *testing.T) {
	for _, version := range []string{"1.4.0", "1.5.0"} {
		t.Run(version, func(t *testing.T) {
			s := newPinnedStack(t, core.ProviderUbx)
			for path, content := range snapshot(t, filepath.Join("testdata", "ledger_unversioned")) {
				to := filepath.Join(s.root, path)
				if in, ok := strings.CutPrefix(path, "api"+string(filepath.Separator)); ok {
					to = filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), in)
				}
				if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, to, content)
			}
			s.pin(t, "ubiquex", version)
			h, addrA := s.changeHarness, "payments.fake_vault.a"
			if out := ubx(t, "verify", "--ledger", h.root); !strings.Contains(out, "4 proposal(s) checked") {
				t.Fatal(out)
			}

			provider := func(addr string) core.ProviderRef {
				t.Helper()
				var out stateJSON
				callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": addr}, &out)
				if out.Provider == nil {
					t.Fatalf("state of %s has no provider", addr)
				}
				return *out.Provider
			}
			if got := provider(addrA); got != (core.ProviderRef{Source: "vault"}) {
				t.Errorf("state: %+v", got)
			}
			clean := func(when string) {
				t.Helper()
				out, text := scanCall(t, h.session, nil)
				if out.Summary.Clean != 2 || strings.Contains(text, "_version") {
					t.Errorf("%s, scan: %s", when, text)
				}
				ubx(t, "scan", "--propose", "adopt", "--ledger", h.root)
			}
			clean("as it was")
			if out := h.apply(t, unversionedWaiting); out.Outcome != outcomeApplied || inAPI(t)["note"] != "two" {
				t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			clean("applied")
			h.restored(t, unversionedCreated)
			if a, b := recordedState(t, h, addrA)["note"], inAPI(t)["note"]; a != "one" || b != "one" {
				t.Errorf("restored: a has %v and b %v", a, b)
			}
			if got := provider(addrA); got != (core.ProviderRef{Source: "vault", Version: version, Schema: "ubiquex/vault"}) {
				t.Errorf("state after a restore: %+v", got)
			}
			destroy := change("remove a")
			destroy["destroys"] = []any{addrA}
			vaultApplied(t, h, destroy)
			ubx(t, "verify", "--ledger", h.root)
		})
	}
}

// TestNewerProposalFile: a proposal from a newer ubx is not recorded without
// what this one would leave out. The commands say to upgrade.
func TestNewerProposalFile(t *testing.T) {
	h := vaultStack(t)
	hash := h.plan(t, change("add b", vault("create", obj{"note": "one"}))).ProposalHash
	path := planFilePath(h.root, hash)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, strings.Replace(string(raw), `"blast_radius": {`, `"blast_radius": {"replaces": 1,`, 1))
	before := snapshot(t, h.root)
	for _, args := range [][]string{{"accept", path}, {"accept", hash}, {"ship", hash, "--yes"}} {
		out, err := runUbx(t, nil, append(args, "--ledger", h.root)...)
		msg := out + errText(err)
		for _, want := range []string{"newer ubx", `"replaces"`, "Upgrade ubx"} {
			if err == nil || !strings.Contains(msg, want) {
				t.Errorf("ubx %v does not say %q: %s", args[:1], want, msg)
			}
		}
		if strings.Contains(msg, "no accepted proposal") {
			t.Errorf("ubx %v did not find the file: %s", args[:1], msg)
		}
	}
	if got := changed(before, snapshot(t, h.root)); len(got) > 0 {
		t.Errorf("a refused proposal left %v", got)
	}
}

// TestNewerProposal: a proposal in the ledger that a newer ubx recorded is not
// taken for one that somebody changed either.
func TestNewerProposal(t *testing.T) {
	h := vaultStack(t)
	hash := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	raw, err := os.ReadFile(filepath.Join(h.root, "ledger", "proposals", hash+".prop.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The id is one that this ubx does not come to, because it is made with the
	// field.
	made, id := hash, strings.Repeat("a1", 32)
	rewrite := func(with string) {
		t.Helper()
		changed := strings.Replace(string(raw), `"blast_radius": {`, with, 1)
		if changed == string(raw) {
			t.Fatalf("no blast_radius in %s", raw)
		}
		writeFile(t, filepath.Join(h.root, "ledger", "proposals", id+".prop.json"), strings.ReplaceAll(changed, made, id))
	}
	rewrite(`"blast_radius": {"replaces": 1,`)
	writeFile(t, filepath.Join(h.root, ".ubx", "ledger.lock"), id+"\n")
	hash = id
	for _, args := range [][]string{{"verify"}, {"verify", "--json"}, {"ship", hash, "--yes"}} {
		out, err := runUbx(t, nil, append(args, "--ledger", h.root)...)
		msg := out + errText(err)
		saysAll(t, strings.Join(args, " "), msg, []string{"newer ubx", `"replaces"`, "This does not mean that somebody changed the ledger", "Upgrade ubx"})
		if exitCode(err) != 2 || strings.Contains(msg, "BROKEN") || strings.Contains(msg, "mismatch") {
			t.Errorf("ubx %v: %v\n%s", args, err, msg)
		}
	}
	saysAll(t, "why", callToolError(t, h.session, "why", map[string]any{"stack": "payments", "subject": hash}), []string{"newer ubx", `"replaces"`, "Upgrade ubx"})

	// Without a field that it does not know, somebody did change the entry.
	rewrite(`"blast_radius" : {`)
	if out, err := runUbx(t, nil, "verify", "--ledger", h.root); exitCode(err) != 1 || !strings.Contains(out, "BROKEN") {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestNewerApplyRecord: an apply record from a newer ubx is not taken for one
// that somebody changed. ubx verify can't check the ledger then, and says so.
func TestNewerApplyRecord(t *testing.T) {
	h := vaultStack(t)
	hash := vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
	path := filepath.Join(h.root, "ledger", "applies", hash+".attempt-1.apply.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, strings.Replace(string(raw), `"attempt": 1`, `"later": 1, "attempt": 1`, 1))
	for _, args := range [][]string{{"verify"}, {"verify", "--json"}, {"ship", hash, "--yes"}} {
		out, err := runUbx(t, nil, append(args, "--ledger", h.root)...)
		msg := out + errText(err)
		saysAll(t, strings.Join(args[:1], " "), msg, []string{"newer ubx", `"later"`, "Upgrade ubx"})
		if exitCode(err) != 2 || strings.Contains(msg, "BROKEN") || strings.Contains(msg, "mismatch") {
			t.Errorf("ubx %v: %v\n%s", args, err, msg)
		}
	}
}

func TestCheckoutNote(t *testing.T) {
	const repo = "/home/someone/ubx-provider-dynamic"
	for want, note := range map[string]string{
		"at commit abc":                    checkoutNote(dynamicProviderProvenance{RepoPath: repo, Commit: "abc"}, nil),
		"abc with changes that are not":    checkoutNote(dynamicProviderProvenance{RepoPath: repo, Commit: "abc", Dirty: true}, nil),
		"a commit that git could not tell": checkoutNote(dynamicProviderProvenance{}, errors.New(repo+" is not a repository")),
	} {
		if !strings.Contains(note, want) || !strings.Contains(note, "local checkout") || strings.Contains(note, repo) {
			t.Errorf("%q, want %q", note, want)
		}
	}
}

// TestApply_FromACheckout: the record says so, and says of which commit.
func TestApply_FromACheckout(t *testing.T) {
	s := newPinnedStack(t, core.ProviderUbx)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "cmd", "ubx-provider-dynamic"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/checkout\n\ngo 1.21\n")
	writeFile(t, filepath.Join(repo, "cmd", "ubx-provider-dynamic", "main.go"), `package main

import (
	"os"
	"syscall"
)

func main() { panic(syscall.Exec("`+fakeProviderBinary+`", os.Args, os.Environ())) }
`)
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "commit.gpgsign=false", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "x")
	commit, err := runDynamicProviderGit(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// One process has one checkout. These tests are one process.
	forget := func() {
		dynamicProviderBinaryOnce, dynamicProviderBinaryPath, dynamicProviderBinaryErr = sync.Once{}, "", nil
		dynamicProviderProvenanceOnce, dynamicProviderProvenanceErr = sync.Once{}, nil
	}
	forget()
	t.Cleanup(forget)
	t.Setenv("UBX_PROVIDER_DYNAMIC_REPO", repo)

	hash := s.planApproved(t, change("add b", vault("create", obj{"note": "one"})))
	out := s.apply(t, hash)
	if ran := out.ApplyRecord.ProviderPrograms["vault"]; ran.Program != "ubx-provider-dynamic" || ran.Version != "" || ran.Note != checkoutNote(dynamicProviderProvenance{Commit: commit}, nil) {
		t.Errorf("the record has %+v, and the checkout is at %s", ran, commit)
	}
}
