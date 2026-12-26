package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-345: what a plan says is there now has to be what the ledger says.
// The executor finds the resource by the plan's lookup, so a plan file
// edited by hand could show one resource and change another.

// twoWidgets is a payments stack with two applied widgets, each with a tag
// no refusal may print.
func twoWidgets(t *testing.T) *applyGate {
	t.Helper()
	g := newApplyGate(t)
	hash := g.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "two widgets"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "mine", "op": "create", "config": map[string]any{"name": "mine", "tags": map[string]any{"token": "hunter2"}}},
			map[string]any{"type": "fake_widget", "name": "other", "op": "create", "config": map[string]any{"name": "other", "tags": map[string]any{"token": "hunter3"}}},
		},
	})
	if out := g.apply(t, hash); out.Outcome != "applied" {
		t.Fatalf("fixture: %+v", out)
	}
	return g
}

// recordedAt is what the ledger holds for a payments widget.
type recordedAt struct {
	state, lookup json.RawMessage
	hash          string
	attrs         map[string]json.RawMessage
}

func recordedWidget(t *testing.T, root, name string) recordedAt {
	t.Helper()
	l, addr := core.Open(root), paymentsAddr("fake_widget", name)
	state, found, err := l.FoldState(addr)
	if err != nil || !found {
		t.Fatalf("%s: found %v, %v", addr, found, err)
	}
	r := recordedAt{state: state}
	if r.lookup, _, err = l.LastLookup(addr); err != nil {
		t.Fatal(err)
	}
	if r.hash, err = core.ObservedHash(state); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(state, &r.attrs); err != nil {
		t.Fatal(err)
	}
	return r
}

// planFor is an honest plan of verb for mine, or that creates new, as ubx
// makes it.
func (g *applyGate) planFor(t *testing.T, verb string) *core.Proposal {
	t.Helper()
	var hash string
	switch verb {
	case "modify":
		hash = g.plan(t, map[string]any{
			"intent": map[string]any{"summary": "rename mine"},
			"resources": []any{map[string]any{"type": "fake_widget", "name": "mine", "op": "modify",
				"config": map[string]any{"name": "renamed", "tags": map[string]any{"token": "hunter2"}}}},
		}).ProposalHash
	case "create":
		hash = g.plan(t, map[string]any{
			"intent":    map[string]any{"summary": "a new widget"},
			"resources": []any{map[string]any{"type": "fake_widget", "name": "new", "op": "create", "config": map[string]any{"name": "new"}}},
		}).ProposalHash
	case "destroy":
		hash = g.plan(t, destroyIntent("payments.fake_widget.mine")).ProposalHash
	case "revert":
		t.Setenv("FAKEPROVIDER_EXTRA_TAG", "token=hunter4")
		out, err := runUbx(t, nil, "scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "mine",
			"--ledger-dir", g.root, "--no-attribution", "--propose", "revert")
		requireExitCode(t, err, 1, out)
		if hash, _, err = resolvePlanHash(g.root, mustExtractShipHash(t, out)); err != nil {
			t.Fatal(err)
		}
	}
	p, err := readPlanFile(g.root, hash)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// secondInput puts a second input about the same resource in p, that
// agrees with nothing, before or after the honest one.
func secondInput(first bool) func(*core.Proposal, recordedAt) {
	return func(p *core.Proposal, other recordedAt) {
		honest := p.Resolution.Inputs
		in := honest[0]
		in.Lookup, in.ObservedHash = other.lookup, other.hash
		if first {
			p.Resolution.Inputs = append([]core.ResolutionInput{in}, honest...)
		} else {
			p.Resolution.Inputs = append(honest, in)
		}
	}
}

type edited struct {
	verb, name string
	edit       func(p *core.Proposal, other recordedAt)
	says       []string
	target     string // payments.fake_widget.mine if empty
}

func setLookup(p *core.Proposal, o recordedAt) { p.Resolution.Inputs[0].Lookup = o.lookup }
func setHash(p *core.Proposal, o recordedAt)   { p.Resolution.Inputs[0].ObservedHash = o.hash }

// editedPlans is every way to edit what a plan says is there now, or to
// create over it.
var editedPlans = []edited{
	{"modify", "lookup", setLookup, []string{"its lookup differs"}, ""},
	{"modify", "hash", setHash, []string{"its observed_hash differs"}, ""},
	{"modify", "before", func(p *core.Proposal, o recordedAt) { p.Delta.Modifies[0].Before["name"] = o.attrs["name"] }, []string{"its before values differ at name"}, ""},
	{"modify", "no before", func(p *core.Proposal, _ recordedAt) { p.Delta.Modifies[0].Before = nil }, []string{"its before values differ at name"}, ""},
	{"modify", "all of them", func(p *core.Proposal, o recordedAt) {
		setLookup(p, o)
		setHash(p, o)
		p.Delta.Modifies[0].Before["name"] = o.attrs["name"]
	}, []string{"its lookup differs", "its observed_hash differs", "its before values differ at name"}, ""},
	{"modify", "a second input first", secondInput(true), []string{"its lookup differs", "its observed_hash differs"}, ""},
	{"modify", "a second input last", secondInput(false), []string{"its lookup differs", "its observed_hash differs"}, ""},
	{"modify", "not live", func(p *core.Proposal, _ recordedAt) {
		p.Delta.Modifies[0].Target.Name = "nothing"
		p.Resolution.Inputs[0].Resource = "payments.fake_widget.nothing"
	}, []string{"the ledger holds no live resource there"}, "payments.fake_widget.nothing"},

	{"destroy", "lookup", setLookup, []string{"its lookup differs"}, ""},
	{"destroy", "hash", setHash, []string{"its observed_hash differs"}, ""},
	{"destroy", "state", func(p *core.Proposal, o recordedAt) { p.Delta.Destroys[0].State = o.state }, []string{"its state differs at id, name, tags.token"}, ""},
	{"destroy", "all of them", func(p *core.Proposal, o recordedAt) {
		setLookup(p, o)
		setHash(p, o)
		p.Delta.Destroys[0].State = o.state
	}, []string{"its lookup differs", "its observed_hash differs", "its state differs at id, name, tags.token"}, ""},
	{"destroy", "a second input first", secondInput(true), []string{"its lookup differs", "its observed_hash differs"}, ""},
	{"destroy", "a second input last", secondInput(false), []string{"its lookup differs", "its observed_hash differs"}, ""},
	{"destroy", "not live", func(p *core.Proposal, _ recordedAt) {
		p.Delta.Destroys[0].Address.Name = "nothing"
		p.Resolution.Inputs[0].Resource = "payments.fake_widget.nothing"
	}, []string{"the ledger holds no live resource there"}, "payments.fake_widget.nothing"},

	{"revert", "lookup", setLookup, []string{"its lookup differs"}, ""},
	{"revert", "after", func(p *core.Proposal, o recordedAt) {
		p.Delta.Modifies[0].After["tags.token"] = json.RawMessage(`"hunter3"`)
	}, []string{"its after values differ at tags.token"}, ""},
	{"revert", "a second input first", secondInput(true), []string{"its lookup differs", "its observed_hash differs"}, ""},

	// No verb makes these (UBI-346).
	{"create", "at a live address", func(p *core.Proposal, _ recordedAt) { editCreate(p, "name", "mine") },
		[]string{"it creates the resource, and the ledger already holds a live one there"}, ""},
	{"create", "carrying state", func(p *core.Proposal, o recordedAt) { editCreate(p, "state", o.state) },
		[]string{"it creates the resource and states what it is, which only an adoption does"}, "payments.fake_widget.new"},
}

// editCreate sets key in p's first create.
func editCreate(p *core.Proposal, key string, value any) {
	var node map[string]any
	if err := json.Unmarshal(p.Delta.Creates[0], &node); err != nil {
		panic(err)
	}
	node[key] = value
	raw, err := json.Marshal(node)
	if err != nil {
		panic(err)
	}
	p.Delta.Creates[0] = raw
}

// eachEdited runs f on every edited plan, saved as a pending one.
func eachEdited(t *testing.T, f func(t *testing.T, g *applyGate, p *core.Proposal, says []string)) {
	for _, c := range editedPlans {
		t.Run(c.verb+", "+c.name, func(t *testing.T) {
			g := twoWidgets(t)
			p := g.planFor(t, c.verb)
			c.edit(p, recordedWidget(t, g.root, "other"))
			target := "payments.fake_widget.mine"
			if c.target != "" {
				target = c.target
			}
			again := "Plan the change again"
			if c.verb == "revert" {
				again = "on the resource again, without --lookup"
			}
			g.resetLaunches(t)
			provider := snapshot(t, os.Getenv("FAKEPROVIDER_STATE_DIR"))
			f(t, g, p, append([]string{target, again}, c.says...))
			if got := changed(provider, snapshot(t, os.Getenv("FAKEPROVIDER_STATE_DIR"))); len(got) != 0 {
				t.Errorf("a refused plan changed %v at the provider", got)
			}
			if n := g.launches(t); n != 0 {
				t.Errorf("a refused plan started the provider %d time(s)", n)
			}
		})
	}
}

func saysAll(t *testing.T, what, got string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s does not say %q:\n%s", what, want, got)
		}
	}
	if strings.Contains(got, "hunter") {
		t.Errorf("%s prints a recorded value:\n%s", what, got)
	}
}

// TestPlanThatDisagrees_IsNotOfferedOrAccepted: the page, why, `ubx ship`
// and `ubx accept` all refuse it, and nothing reaches the ledger.
func TestPlanThatDisagrees_IsNotOfferedOrAccepted(t *testing.T) {
	eachEdited(t, func(t *testing.T, g *applyGate, p *core.Proposal, says []string) {
		hash, head := g.pending(t, p), ledgerHead(t, g.root)

		status, body := getPage(t, g.page.URL()+"/approve/payments/"+hash)
		if status == http.StatusOK || strings.Contains(body, "rendered_hash") {
			t.Errorf("the page offers it: status %d", status)
		}
		saysAll(t, "the page", body, says)
		w := g.why(t, map[string]any{"subject": hash})
		if w.Verdict != verdictUnapproved || w.ApprovalURL != "" {
			t.Errorf("why says %s, %q", w.Verdict, w.ApprovalURL)
		}
		saysAll(t, "why", w.VerdictWhy, says)

		for what, args := range map[string][]string{
			"ubx ship":   {"ship", hash, "--yes", "--confirm-destroys", "--provider", filepath.Join(filepath.Dir(g.launchLog), "provider"), "--ledger-dir", g.root},
			"ubx accept": {"accept", planFilePath(g.root, hash), "--confirm-destroys", "--ledger-dir", g.root},
		} {
			_, err := runUbx(t, nil, args...)
			if exitCode(err) != 1 {
				t.Errorf("%s: exit code %d, want 1: %v", what, exitCode(err), err)
			}
			saysAll(t, what, errText(err), says)
		}
		if got := ledgerHead(t, g.root); got != head {
			t.Errorf("the ledger moved from %s to %s", head, got)
		}
	})
}

// TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger: one that is already
// accepted, by an ubx that did not check, is not applied.
func TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger(t *testing.T) {
	eachEdited(t, func(t *testing.T, g *applyGate, p *core.Proposal, says []string) {
		accepted, err := core.Accept(core.Open(g.root), p)
		if err != nil {
			t.Fatal(err)
		}
		saysAll(t, "apply", g.refused(t, accepted.ID, says...), nil)
		_, err = runUbx(t, nil, "ship", accepted.ID, "--provider", filepath.Join(filepath.Dir(g.launchLog), "provider"), "--ledger-dir", g.root)
		if exitCode(err) != 1 {
			t.Errorf("ubx ship: exit code %d, want 1: %v", exitCode(err), err)
		}
		saysAll(t, "ubx ship", errText(err), says)
	})
}

// TestMCPApply_AppliesAPlanThatAgrees: the same plans, not edited.
func TestMCPApply_AppliesAPlanThatAgrees(t *testing.T) {
	for _, verb := range []string{"create", "modify", "destroy", "revert"} {
		t.Run(verb, func(t *testing.T) {
			g := twoWidgets(t)
			p := g.planFor(t, verb)
			if verb == "revert" {
				// What a scan read is not the ledger's to check.
				p.Delta.Modifies[0].Before["tags.token"] = json.RawMessage(`"something else"`)
			}
			hash := g.pending(t, p)
			pageURL := g.page.URL() + "/approve/payments/" + hash
			_, body := getPage(t, pageURL)
			rh, token, _ := formOf(t, body)
			if status, b := postApproval(t, pageURL, url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}, nil); status != http.StatusSeeOther {
				t.Fatalf("approval POST status %d:\n%s", status, b)
			}
			if out := g.apply(t, hash); out.Outcome != "applied" {
				t.Errorf("outcome %q: %+v", out.Outcome, out.ApplyRecord)
			}
		})
	}
}

// TestMCPApply_ResumesWhatWentThrough: a change whose first part was
// applied is applied again to finish it. By then the ledger holds what the
// first part did, which is not held against the plan.
func TestMCPApply_ResumesWhatWentThrough(t *testing.T) {
	g := twoWidgets(t)
	hash := g.planApproved(t, map[string]any{
		"intent": map[string]any{"summary": "rename mine, then add another"},
		"resources": []any{
			map[string]any{"type": "fake_widget", "name": "mine", "op": "modify", "config": map[string]any{"name": "renamed", "tags": map[string]any{"token": "hunter2"}}},
			map[string]any{"type": "fake_widget", "name": "last", "op": "create", "config": map[string]any{"name": "last"}, "depends_on": []any{"payments.fake_widget.mine"}},
		},
		"destroys": []any{"payments.fake_widget.other"},
	})
	// The provider cannot create last while something is in its way.
	unblock := blockCreate(t, "last")
	if out := g.apply(t, hash); out.Outcome != "partially_applied" {
		t.Fatalf("fixture: outcome %q, want partially_applied: %+v", out.Outcome, out.ApplyRecord)
	}
	if got := recordedWidget(t, g.root, "mine"); string(got.attrs["name"]) != `"renamed"` {
		t.Fatalf("fixture: mine is %s", got.state)
	}
	unblock()
	// Nothing in the ledger is held against it. What is left is a question
	// for a person, which `ubx ship` takes the answer to.
	if msg := callToolError(t, g.session, "apply", map[string]any{"stack": "payments", "proposal_hash": hash}); !strings.Contains(msg, "payments.fake_widget.last may exist") {
		t.Errorf("apply: %s", msg)
	}
	ubx(t, "ship", hash, "--confirm-create-again", "payments.fake_widget.last", "--provider", g.providerPath(), "--ledger-dir", g.root)
	if out := g.apply(t, hash); out.Outcome != "already_applied" {
		t.Errorf("outcome %q", out.Outcome)
	}
}

// mirrored is a stack in dir whose one provider is fake/widget at version.
func mirrored(t *testing.T, dir, version string) {
	t.Helper()
	writeMirrorProvider(t, os.Getenv("UBX_PROVIDER_MIRROR"), "fake", "widget", version)
	writeConfig(t, dir, "stack = \"payments\"\n\n[thirdparty_providers]\n\"fake/widget\" = \""+version+"\"\n")
}

func version(t *testing.T, dir string) string {
	t.Helper()
	cfg, err := loadConfigFromDir(dir, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.ThirdpartyProviders["fake/widget"]
}

func ubx(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runUbx(t, nil, args...)
	if err != nil {
		t.Fatalf("ubx %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// intentDoc is an intent on payments.fake_widget.a.
func intentDoc(op, name, env string) string {
	return fmt.Sprintf(`{"schema_version":1,"kind":"ubx:intent/v1","stack":"payments","intent":{"summary":"%s a"},
		"resources":[{"type":"fake_widget","name":"a","op":"%s","config":{"name":"%s","tags":{"env":"%s"}}}]}`, op, op, name, env)
}

// TestEverythingThatMakesAPlan_MakesOneThatAgrees runs every command that
// makes a plan on a resource with each kind of history, and applies the
// result.
func TestEverythingThatMakesAPlan_MakesOneThatAgrees(t *testing.T) {
	ship := func(t *testing.T, dir, planned string) string {
		t.Helper()
		hash := mustExtractPlanHash(t, dir, planned)
		ubx(t, "ship", hash, "--yes", "--confirm-destroys", "--ledger-dir", dir)
		return hash
	}
	change := func(t *testing.T, dir, doc string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "intent.json")
		writeFile(t, path, doc)
		return ship(t, dir, ubx(t, "plan", path, "--ledger-dir", dir))
	}
	scanFor := func(t *testing.T, dir, propose string) string {
		t.Helper()
		out, err := runUbx(t, nil, "scan", "--type", "fake_widget", "--name", "a", "--stack", "payments", "--ledger-dir", dir, "--no-attribution", "--propose", propose)
		requireExitCode(t, err, 1, out)
		return mustExtractShipHash(t, out)
	}

	histories := map[string]func(t *testing.T, dir string){
		"a rename": func(t *testing.T, dir string) { change(t, dir, intentDoc("modify", "a-renamed", "prod")) },
		"an adopted drift": func(t *testing.T, dir string) {
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "by=hand")
			ubx(t, "accept", scanFor(t, dir, "adopt"), "--ledger-dir", dir)
		},
		"a recreate": func(t *testing.T, dir string) {
			ship(t, dir, ubx(t, "terminate", "payments.fake_widget.a", "--ledger-dir", dir))
			change(t, dir, intentDoc("create", "a-again", "prod"))
		},
		"a provider version bump": func(t *testing.T, dir string) { mirrored(t, dir, "0.2.0") },
	}
	producers := map[string]func(t *testing.T, dir, first string){
		"plan": func(t *testing.T, dir, _ string) {
			h := newChangeHarnessForRoots(t, dir)
			if out := h.apply(t, h.planApproved(t, map[string]any{"intent": map[string]any{"summary": "retag"},
				"resources": []any{map[string]any{"type": "fake_widget", "name": "a", "op": "modify", "config": map[string]any{"name": "a-planned"}}}})); out.Outcome != "applied" {
				t.Errorf("outcome %q: %+v", out.Outcome, out.ApplyRecord)
			}
		},
		"ubx plan": func(t *testing.T, dir, _ string) { change(t, dir, intentDoc("modify", "a-planned", "test")) },
		"ubx terminate": func(t *testing.T, dir, _ string) {
			ship(t, dir, ubx(t, "terminate", "payments.fake_widget.a", "--ledger-dir", dir))
		},
		"ubx restore": func(t *testing.T, dir, first string) {
			change(t, dir, intentDoc("modify", "a-planned", "test"))
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "") // the change took it away
			ship(t, dir, ubx(t, "restore", first, "--ledger-dir", dir))
		},
		"ubx promote": func(t *testing.T, dir, _ string) {
			requireHermeticSandbox(t)
			staging, program := t.TempDir(), filepath.Join(t.TempDir(), "main.go")
			mirrored(t, staging, "0.2.0")
			writeFile(t, filepath.Join(filepath.Dir(program), "go.mod"), "module a\n\ngo 1.22\n")
			writeFile(t, program, "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(`"+intentDoc("create", "a-promoted", "test")+"`) }\n")
			// Staging has its own widgets at the provider.
			t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
			withConfigSearchDir(t, staging)
			from := ship(t, staging, ubx(t, "plan", "--from-code", program, "--ledger-dir", staging))
			t.Setenv("FAKEPROVIDER_STATE_DIR", fakeProviderStateDirFor(t))
			promoted := ubx(t, "promote", from, "--ledger-dir", staging, "--to", dir)
			withConfigSearchDir(t, dir)
			ship(t, dir, promoted)
		},
		"ubx scan, adopt": func(t *testing.T, dir, _ string) {
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "env=drifted")
			ubx(t, "accept", scanFor(t, dir, "adopt"), "--ledger-dir", dir)
		},
		"ubx scan, revert": func(t *testing.T, dir, _ string) {
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "env=drifted")
			// A revert names no provider, and ubx ship does not look one up
			// in the stack's provider table.
			ubx(t, "ship", scanFor(t, dir, "revert"), "--source", "fake/widget", "--provider-version", version(t, dir), "--yes", "--ledger-dir", dir)
		},
	}
	for after, history := range histories {
		for producer, produce := range producers {
			t.Run(producer+" after "+after, func(t *testing.T) {
				t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
				t.Setenv("FAKEPROVIDER_STATE_DIR", fakeProviderStateDirFor(t))
				t.Setenv("UBX_PROVIDER_MIRROR", t.TempDir())
				dir := t.TempDir()
				withConfigSearchDir(t, dir)
				mirrored(t, dir, "0.1.0")
				first := change(t, dir, intentDoc("create", "a", "prod"))
				history(t, dir)
				produce(t, dir, first)
			})
		}
	}
}

// TestPlan_ProviderSourceIsTheLedgers: the same lookup finds another
// object through another provider. A plan can only name another one than
// the ledger recorded once the stack no longer declares that one.
func TestPlan_ProviderSourceIsTheLedgers(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", fakeProviderStateDirFor(t))
	t.Setenv("UBX_PROVIDER_MIRROR", t.TempDir())
	dir := t.TempDir()
	withConfigSearchDir(t, dir)
	mirrored(t, dir, "0.1.0")
	writeMirrorProvider(t, os.Getenv("UBX_PROVIDER_MIRROR"), "other", "gadget", "0.1.0")
	declare := func(sources ...string) {
		cfg := "stack = \"payments\"\n\n[thirdparty_providers]\n"
		for _, s := range sources {
			cfg += "\"" + s + "\" = \"0.1.0\"\n"
		}
		writeConfig(t, dir, cfg)
	}
	path := filepath.Join(t.TempDir(), "intent.json")
	planned := func(op, name, source string) (string, error) {
		doc := intentDoc(op, name, "prod")
		if source != "" {
			doc = strings.Replace(doc, `"op":`, `"provider":{"source":"`+source+`"},"op":`, 1)
		}
		writeFile(t, path, doc)
		return runUbx(t, nil, "plan", path, "--ledger-dir", dir)
	}
	out, err := planned("create", "a", "")
	if err != nil {
		t.Fatal(err)
	}
	ubx(t, "ship", mustExtractPlanHash(t, dir, out), "--yes", "--ledger-dir", dir)

	declare("fake/widget", "other/gadget")
	if _, err := planned("modify", "a2", "other/gadget"); !strings.Contains(errText(err), `last applied with "fake/widget", and this would use "other/gadget"`) {
		t.Errorf("ubx plan through the other provider: %v", err)
	}
	out, err = planned("modify", "a2", "fake/widget")
	if err != nil {
		t.Fatal(err)
	}
	modify, err := readPlanFile(dir, mustExtractPlanHash(t, dir, out))
	if err != nil {
		t.Fatal(err)
	}
	declare("fake/widget")
	destroy, err := readPlanFile(dir, mustExtractPlanHash(t, dir, ubx(t, "terminate", "payments.fake_widget.a", "--ledger-dir", dir)))
	if err != nil {
		t.Fatal(err)
	}

	declare("fake/widget", "other/gadget")
	h := newChangeHarnessForRoots(t, dir)
	refused := func(what string, p *core.Proposal, says string) {
		t.Helper()
		hash := h.pending(t, p)
		if status, body := getPage(t, h.page.URL()+"/approve/payments/"+hash); status == http.StatusOK || !strings.Contains(body, says) {
			t.Errorf("%s: the page: status %d\n%s", what, status, body)
		}
		for _, args := range [][]string{{"ship", hash, "--yes", "--confirm-destroys"}, {"accept", planFilePath(dir, hash), "--confirm-destroys"}} {
			if _, err := runUbx(t, nil, append(args, "--ledger-dir", dir)...); exitCode(err) != 1 || !strings.Contains(errText(err), says) {
				t.Errorf("%s: ubx %s: %v", what, args[0], err)
			}
		}
	}
	for name, provider := range map[string]*core.ProviderRef{"its provider source differs": {Source: "other/gadget", Version: "0.1.0"}, "it names no provider": nil} {
		modify.Delta.Modifies[0].Provider, destroy.Delta.Destroys[0].Provider = provider, provider
		refused("modify", modify, name)
		refused("destroy", destroy, name)
	}

	// Accepted by an ubx that did not check. apply asks before the pool.
	modify.Delta.Modifies[0].Provider = &core.ProviderRef{Source: "other/gadget", Version: "0.1.0"}
	accepted, err := core.Accept(core.Open(dir), modify)
	if err != nil {
		t.Fatal(err)
	}
	if msg := callToolError(t, h.session, "apply", map[string]any{"stack": "payments", "proposal_hash": accepted.ID}); !strings.Contains(msg, "its provider source differs") {
		t.Errorf("apply: %s", msg)
	}

	// The stack moves to the other provider.
	declare("other/gadget")
	hash := mustExtractPlanHash(t, dir, ubx(t, "terminate", "payments.fake_widget.a", "--ledger-dir", dir))
	ubx(t, "ship", hash, "--yes", "--confirm-destroys", "--ledger-dir", dir)
}

// TestScan_RevertUsesTheRecordedLookup: a revert writes the recorded state
// to what the lookup finds, so another lookup makes no revert. It can
// still be adopted, which records it, and reverts are made with it then.
func TestScan_RevertUsesTheRecordedLookup(t *testing.T) {
	g := twoWidgets(t)
	scan := func(args ...string) (string, error) {
		return runUbx(t, nil, append([]string{"scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "mine",
			"--ledger-dir", g.root, "--no-attribution"}, args...)...)
	}
	for _, propose := range []string{"revert", "both"} {
		_, err := scan("--lookup", `{"name":"other"}`, "--propose", propose)
		if exitCode(err) != 2 || !strings.Contains(errText(err), "Scan without --lookup to revert") || strings.Contains(errText(err), "hunter") {
			t.Errorf("--propose %s: exit code %d: %v", propose, exitCode(err), err)
		}
	}
	out, err := scan("--lookup", `{"name":"other"}`, "--propose", "adopt")
	requireExitCode(t, err, 1, out)
	ubx(t, "accept", mustExtractShipHash(t, out), "--ledger-dir", g.root)
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "token=hunter4")
	out, err = scan("--propose", "revert")
	requireExitCode(t, err, 1, out)
	ubx(t, "ship", mustExtractShipHash(t, out), "--provider", fakeProviderBinary, "--yes", "--ledger-dir", g.root)
}
