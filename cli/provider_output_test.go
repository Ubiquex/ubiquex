package cli

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// UBI-378: a provider process has ubx's environment, with the values of the
// declared secrets in it, and can put one into anything it says.

const (
	saidVar   = "UBX_TEST_PROVIDER_SAYS"
	saidValue = `Made-up "db" <&> 7/8+é`
	// saidRest is what the provider says around it.
	saidBefore = "login failed for user app with password "
	saidAfter  = " at db.internal"
)

// outputStack is a stack that declares a secret and holds one adopted
// widget, and a revert. table is that its provider is in a table, and so comes
// out of a pool.
type outputStack struct {
	*changeHarness
	other           *changeHarness // another server, which gets things ready
	table           bool
	revert          string // a proposal
	files           string // a directory
	intent, tfstate string // files in it
}

const outputSecrets = "\n[secrets]\ndb_password = { env = \"" + saidVar + "\" }\n"

func newOutputStack(t *testing.T, table bool) *outputStack {
	t.Helper()
	root, addr, _ := buildFixtureLedger(t)
	provides := "[provider]\npath = \"" + fakeProviderBinary + "\"\n"
	if table {
		mirror := t.TempDir()
		writeMirrorProvider(t, mirror, "fake", "widget", "0.1.0")
		t.Setenv("UBX_PROVIDER_MIRROR", mirror)
		provides = "[thirdparty_providers]\n\"fake/widget\" = \"0.1.0\"\n"
	}
	writeConfig(t, root, "stack = \"payments\"\n\n"+provides+outputSecrets)
	withConfigSearchDir(t, root)
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	t.Setenv(saidVar, saidValue)
	t.Setenv("FAKEPROVIDER_SAYS_VAR", saidVar)
	s := &outputStack{table: table, files: t.TempDir(), changeHarness: newChangeHarnessFor(t, root, addr), other: newChangeHarnessFor(t, root, addr)}

	drift := filepath.Join(s.files, "revert.json")
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "owner=somebody")
	s.run(t, "scan", "--type", "fake_widget", "--name", "mcp-fixture", "--no-attribution", "--propose", "revert", "--out", drift)
	s.run(t, "accept", drift)
	s.revert = ledgerHead(t, root)
	s.run(t, "ship", s.revert)
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "")
	s.intent = s.tagging(t, "dev")
	s.tfstate = writeState(t, `{"mode": "managed", "type": "fake_widget", "name": "api", "instances": [{"attributes": {"id": "api"}}]}`)
	return s
}

// run is a command that works, or finds drift.
func (s *outputStack) run(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runUbx(t, nil, append(args, "--ledger-dir", s.root)...)
	if err != nil && exitCode(err) != 1 {
		t.Fatalf("ubx %v: %v\n%s", args, err, out)
	}
	return out
}

// tagging is the file of an intent that tags the widget with env.
func (s *outputStack) tagging(t *testing.T, env string) string {
	file := filepath.Join(s.files, env+".json")
	writeFile(t, file, `{"schema_version":1,"kind":"ubx:intent/v1","stack":"payments","intent":{"summary":"tag it"},"resources":[`+
		`{"type":"fake_widget","name":"mcp-fixture","op":"modify","config":{"name":"mcp-fixture","tags":{"env":"`+env+`"}}}]}`)
	return file
}

// used is one way to use a command or a tool.
type used struct {
	args []string
	tool obj
	do   func(*testing.T) string // instead of either

	// before gets ready for it, with a provider that works, and returns what
	// goes at the end of args, or in tool as the hash of the plan.
	before func(*testing.T) string

	// startsNone is that it runs no provider at all.
	startsNone bool
	// remembers is that the server may have the schema already.
	remembers bool
	// passesOver is that it goes on without what it could not read, and says
	// nothing about it.
	passesOver bool
}

// commandUses is every command there is, by its path, each with the ways to
// use it that differ in how a provider is started. A new command fails
// TestProviderOutput_HoldsNoSecret until it is here.
func commandUses(t *testing.T, s *outputStack, says string) map[string][]used {
	t.Helper()
	ledger := []string{"--ledger-dir", s.root}
	one := []string{"--type", "fake_widget", "--name", "mcp-fixture"}
	run := func(args ...string) used { return used{args: slices.Concat(args, ledger)} }
	none := func(args ...string) []used { return []used{{args: args, startsNone: true}} }
	reverify := []string{"--reverify-with", fakeProviderBinary, "--resource-type", "fake_widget", "--resource-name", "mcp-fixture"}
	if s.table {
		reverify = append([]string{"--reverify-source", "fake/widget", "--reverify-provider-version", "0.1.0"}, reverify[2:]...)
	}
	plan := func(env string) func(t *testing.T) string {
		return func(t *testing.T) string {
			return mustExtractPlanHash(t, s.root, s.run(t, "plan", s.tagging(t, env)))
		}
	}
	return map[string][]used{
		"version":         none("version"),
		"config":          none("config"),
		"init":            none("init", "--dir", t.TempDir(), "--stack", "x", "--provider", fakeProviderBinary),
		"verify":          none(append([]string{"verify"}, ledger...)...),
		"stats":           none(append([]string{"stats"}, ledger...)...),
		"revert-plan":     none(append([]string{"revert-plan", s.revert}, ledger...)...),
		"providers check": none("providers", "check"),
		"store gc":        none("store", "gc", "--stack", "payments"),
		"sdk init-repo":   none("sdk", "init-repo", "--out", t.TempDir(), "--short-name", "x", "--provider-display", "X", "--source-note", "X."),
		// What it serves is toolUses.
		"mcp": nil,

		"plan":    {run("plan", s.intent)},
		"resolve": {run("resolve", s.intent)},
		"accept":  {{args: slices.Concat([]string{"accept"}, reverify, ledger), before: plan("accepted")}},
		"ship":    {{args: slices.Concat([]string{"ship", "--yes"}, ledger), before: plan("shipped")}, {args: slices.Concat([]string{"ship", "--yes"}, ledger), before: s.planReconcile}},
		"render":  {{args: slices.Concat([]string{"render", "--stack", "payments", "--sync-overrides"}, ledger), passesOver: s.table || says != "start"}},
		"promote": {{do: func(t *testing.T) string { return s.promote(t) }}},
		"scan": {
			run("scan"),
			run("scan", "--json"),
			run(append([]string{"scan"}, one...)...),
			run("scan", "--propose", "both", "--no-attribution"),
			run(append([]string{"scan", "--propose", "both", "--no-attribution"}, one...)...),
			run("scan", "--type", "fake_widget", "--name", "another", "--lookup", `{"name":"another"}`),
			run("scan", "--all", "--tfstate", s.tfstate),
			run("scan", "--discover", "--tag", "env=prod", "--no-attribution"),
		},
		"sdk gen": {{do: func(t *testing.T) string { return s.sdkGen(t) }}},
	}
}

// toolUses is the same for the tools of `ubx mcp`, and for the page where a
// change is approved.
func toolUses(s *outputStack) map[string][]used {
	page := ""
	none := func(args obj) used { return used{tool: args, startsNone: true} }
	return map[string][]used{
		"stacks":  {none(obj{})},
		"state":   {none(obj{"stack": "payments", "address": s.addr})},
		"why":     {none(obj{"stack": "payments", "subject": s.addr}), none(obj{"stack": "payments", "subject": s.revert})},
		"history": {none(obj{"stack": "payments"})},
		"schema":  {{tool: obj{"stack": "payments"}, remembers: true}, {tool: obj{"stack": "payments", "type": "fake_widget"}, remembers: true}},
		"plan":    {{tool: planArgs("payments", createWidget("c"))}, {tool: reconcileArgs(s.addr, "undo")}},
		"scan":    {{tool: obj{"stack": "payments"}}, {tool: obj{"stack": "payments", "address": s.addr}}, {tool: obj{"stack": "payments", "type": "fake_widget", "name": "another", "lookup": `{"name":"another"}`}}},
		"apply": {{tool: obj{"stack": "payments"}, before: func(t *testing.T) string {
			return s.other.planApproved(t, change("tag it", map[string]any{"type": "fake_widget", "name": "mcp-fixture", "op": "modify",
				"config": map[string]any{"name": "mcp-fixture", "tags": map[string]any{"env": "applied"}}}))
		}}},
		"the approval page": {{before: func(t *testing.T) string {
			page = s.other.pageOf(s.planReconcile(t))
			return ""
		}, do: func(t *testing.T) string {
			_, body := getPage(t, page)
			rh, token, _ := formOf(t, body)
			_, answer := postApproval(t, page, url.Values{"rendered_hash": {rh}, "token": {token}}, nil)
			_, after := getPage(t, page)
			return answer + after
		}}},
	}
}

// planReconcile is the hash of a plan to keep a tag that somebody else has set.
func (s *outputStack) planReconcile(t *testing.T) string {
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "owner=somebody")
	var p planJSON
	callToolJSON(t, s.other.session, "plan", reconcileArgs(s.addr, "keep"), &p)
	return p.ProposalHash
}

// promote is `ubx promote` into the stack.
func (s *outputStack) promote(t *testing.T) string {
	program, err := filepath.Abs("testdata/sdk_resolve/secret_widget.ts")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	id := appendAcceptedProposal(t, source, "payments", []core.IntentSource{{Kind: "document", Ref: program, ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}}).ID
	out, err := runUbx(t, nil, "promote", id, "--ledger-dir", source, "--to", s.root)
	return out + errText(err)
}

// sdkGen is `ubx sdk gen` for a provider of each kind: from a registry,
// ubx's own, and a group of those.
func (s *outputStack) sdkGen(t *testing.T) string {
	mirror, said := t.TempDir(), ""
	writeMirrorProvider(t, mirror, "fake", "widget", "0.1.0")
	t.Setenv("UBX_PROVIDER_MIRROR", mirror)
	for _, declares := range []string{
		"[thirdparty_providers]\n\"fake/widget\" = \"0.1.0\"\n",
		"[dynamic_providers.one]\nschema_source = \"openapi\"\n",
		"[dynamic_providers.one]\nschema_source = \"openapi\"\n\n[dynamic_provider_groups.both]\nmembers = [\"one\"]\n",
	} {
		dir := t.TempDir()
		writeConfig(t, dir, declares+outputSecrets)
		withConfigSearchDir(t, dir)
		args := []string{"sdk", "gen", "--lang", "go", "--out", filepath.Join(dir, "out"), "--dynamic-provider-bin", fakeProviderBinary}
		if strings.Contains(declares, "both") {
			args = append(args, "--only", "both")
		}
		out, err := runUbx(t, nil, args...)
		said += out + errText(err) + "\n"
		for path, content := range snapshot(t, dir) {
			if path != filepath.Join(".ubx", "config") {
				said += content + "\n"
			}
		}
	}
	withConfigSearchDir(t, s.root)
	return said
}

// runnable are the commands that do something, by path.
func runnable(cmd *cobra.Command, path string, found map[string]bool) {
	for _, c := range cmd.Commands() {
		at := strings.TrimSpace(path + " " + c.Name())
		if c.Runnable() {
			found[at] = true
		}
		runnable(c, at, found)
	}
}

// TestProviderOutput_HoldsNoSecret goes through every command and every tool
// with a provider that repeats the value of a declared secret: while it fails
// to start, as the error of a read, as a diagnostic of one, and as a warning.
// The value is in no answer, in no output and in no file. The rest of what the
// provider said is there.
func TestProviderOutput_HoldsNoSecret(t *testing.T) {
	_, noDeno := exec.LookPath("deno")
	noCloudCredentials(t)

	commands := map[string]bool{}
	runnable(NewRootCmd(), "", commands)

	for _, table := range []bool{false, true} {
		for _, says := range []string{"start", "read", "read-diagnostic", "read-warning"} {
			t.Run(fmt.Sprintf("%s, table %v", says, table), func(t *testing.T) {
				withDiscoveryTaggingAPI(t, &fakeCLITaggingAPI{pages: [][]types.ResourceTagMapping{{cliMapping("arn:aws:sqs:us-east-1:1:q1", nil)}}})
				s := newOutputStack(t, table)
				byCommand, byTool := commandUses(t, s, says), toolUses(s)
				if got, want := slices.Sorted(maps.Keys(byCommand)), slices.Sorted(maps.Keys(commands)); !slices.Equal(got, want) {
					t.Fatalf("the commands are %q, and this test covers %q", want, got)
				}
				tools, err := s.session.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				served := []string{"the approval page"}
				for _, tool := range tools.Tools {
					served = append(served, tool.Name)
				}
				if got := slices.Sorted(maps.Keys(byTool)); !slices.Equal(got, slices.Sorted(slices.Values(served))) {
					t.Fatalf("the server offers %q, and this test covers %q", served, got)
				}

				t.Setenv("UBX_REGISTRY_VERSIONS_API_BASE", "http://127.0.0.1:0/unreachable")
				runs := filepath.Join(t.TempDir(), "runs")
				t.Setenv("FAKEPROVIDER_RUNS", runs)
				check := func(name string, u used) {
					t.Helper()
					if u.before != nil {
						t.Setenv("FAKEPROVIDER_SAYS", "")
						if made := u.before(t); u.tool != nil {
							u.tool["proposal_hash"] = made
						} else if u.do == nil {
							u.args = append(u.args, made)
						}
					}
					t.Setenv("FAKEPROVIDER_SAYS", says)
					os.Remove(runs)
					text := ""
					printed := captured(t, func() {
						switch {
						case u.do != nil:
							text = u.do(t)
						case u.args != nil:
							out, err := runUbx(t, nil, u.args...)
							text = out + errText(err)
						default:
							text = toolTextContent(t, callTool(t, s.session, name, u.tool))
						}
					})
					text += printed
					files := snapshot(t, s.root)
					files["what it says"] = text
					for in, content := range files {
						for _, form := range valueForms(saidValue) {
							if strings.Contains(content, form) {
								t.Errorf("%s %v%v: the value is in %s, as %s:\n%s", name, u.args, u.tool, in, form, content)
							}
						}
					}
					started, err := os.ReadFile(runs)
					if err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
					if u.startsNone != (len(started) == 0) && !(u.remembers && says != "start") {
						t.Errorf("%s %v%v ran a provider: %q\n%s", name, u.args, u.tool, started, text)
					}
					tells := !u.startsNone && !u.passesOver && (says == "start" || strings.HasPrefix(says, "read") && says != "read-warning" && s.reads(name, u))
					if tells && !strings.Contains(text, saidBefore+provider.SecretMark+saidAfter) {
						t.Errorf("%s %v%v doesn't say what the provider said:\n%s", name, u.args, u.tool, text)
					}
				}
				for _, uses := range []map[string][]used{byTool, byCommand} {
					for _, name := range slices.Sorted(maps.Keys(uses)) {
						if name == "promote" && noDeno != nil {
							t.Log("no deno here, and promote runs a program that needs it")
							continue
						}
						for _, u := range uses[name] {
							check(name, u)
						}
					}
				}
			})
		}
	}
}

// reads is whether u asks the provider for a resource, and not only for its
// schema.
func (s *outputStack) reads(name string, u used) bool {
	switch name {
	case "schema", "resolve", "promote", "sdk gen":
		return false
	case "plan":
		return u.tool["reconcile"] != nil
	case "scan":
		// The provider doesn't have the type of what is discovered.
		return !slices.Contains(u.args, "--discover")
	}
	return true
}

// TestProviderOutput_OfAGenerator: `ubx sdk gen` also runs ubx's own provider
// as a plain program, twice, and goes on without what it can't get. It says
// why. It also repeats what that provider notes about its schema.
func TestProviderOutput_OfAGenerator(t *testing.T) {
	for says, times := range map[string]int{
		"dump": 4, // two for a provider alone, and two for a group of it
		"note": 2,
	} {
		t.Run(says, func(t *testing.T) {
			s := newOutputStack(t, false)
			t.Setenv("FAKEPROVIDER_SAYS", says)
			said, printed := "", ""
			printed = captured(t, func() { said = s.sdkGen(t) })
			said += printed
			if n := strings.Count(said, saidBefore+provider.SecretMark+saidAfter); n < times {
				t.Errorf("says it %d times:\n%s", n, said)
			}
			for _, form := range valueForms(saidValue) {
				if strings.Contains(said, form) {
					t.Errorf("has the value, as %s:\n%s", form, said)
				}
			}
		})
	}
}

// TestProviderOutput_OfAnotherSecret: a change that uses no secret, or another
// one, is applied by a provider that has them all in its environment. What it
// says and what it returns are recorded without them.
func TestProviderOutput_OfAnotherSecret(t *testing.T) {
	for _, says := range []string{"plan", "apply", "returned"} {
		t.Run("says it in "+says, func(t *testing.T) {
			s := newOutputStack(t, false)
			id := s.planApproved(t, createWidget("c"))
			t.Setenv("FAKEPROVIDER_SAYS", says)
			text := toolTextContent(t, callTool(t, s.session, "apply", obj{"stack": "payments", "proposal_hash": id}))
			text += toolTextContent(t, callTool(t, s.session, "why", obj{"stack": "payments", "subject": id}))
			text += toolTextContent(t, callTool(t, s.session, "state", obj{"stack": "payments"}))
			for in, content := range snapshot(t, s.root) {
				if in != filepath.Join(".ubx", "config") {
					text += content
				}
			}
			for _, form := range valueForms(saidValue) {
				if strings.Contains(text, form) {
					t.Errorf("has the value, as %s:\n%s", form, text)
				}
			}
			if says == "returned" && !strings.Contains(text, "$redacted") {
				t.Errorf("what it returned is not a fingerprint:\n%s", text)
			}
			if says == "apply" && !strings.Contains(text, saidBefore+provider.SecretMark+saidAfter) {
				t.Errorf("doesn't say what the provider said:\n%s", text)
			}
		})
	}
}

// TestProviderOutput_OfAScan: a value that the schema does not call sensitive
// and that holds a declared secret is a fingerprint in what a scan shows and
// in what is recorded from it, as it is after an apply. Read again it is the
// same. What the ledger has written out stays as it is, and is no drift.
func TestProviderOutput_OfAScan(t *testing.T) {
	const url = "db://app:" + saidValue + "@host"
	for _, table := range []bool{false, true} {
		t.Run(fmt.Sprintf("table %v", table), func(t *testing.T) {
			s := newOutputStack(t, table)
			noValue := func(what, text string) {
				t.Helper()
				for _, form := range valueForms(saidValue) {
					if strings.Contains(text, form) {
						t.Errorf("%s has the value, as %s:\n%s", what, form, text)
					}
				}
			}
			ask := func(tool string, args obj) string {
				t.Helper()
				args["stack"] = "payments"
				return toolTextContent(t, callTool(t, s.session, tool, args))
			}
			// For ubx render, which writes in the language of the stack's program.
			writeFile(t, filepath.Join(s.root, "stack.go"), goSDKMarkerFile)
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "url="+url)
			drift := map[string]string{
				"the scan tool":            ask("scan", obj{"address": s.addr}),
				"a resource it adopts":     ask("scan", obj{"type": "fake_widget", "name": "another", "lookup": `{"name":"another"}`}),
				"ubx scan":                 s.run(t, "scan"),
				"ubx scan --json":          s.run(t, "scan", "--json"),
				"ubx scan --propose":       s.run(t, "scan", "--propose", "both", "--no-attribution"),
				"ubx render":               s.run(t, "render", "--stack", "payments", "--sync-overrides"),
				"ubx scan --all --tfstate": s.run(t, "scan", "--all", "--tfstate", s.tfstate),
			}
			for what, text := range drift {
				noValue(what, text)
				if what != "ubx render" && what != "ubx scan --propose" && what != "ubx scan --all --tfstate" && !strings.Contains(text, "redacted") {
					t.Errorf("%s shows no fingerprint:\n%s", what, text)
				}
			}
			var p planJSON
			callToolJSON(t, s.session, "plan", reconcileArgs(s.addr, "keep"), &p)
			s.approve(t, p.ApprovalURL)
			noValue("state", ask("state", obj{"address": s.addr}))
			noValue("why", ask("why", obj{"subject": p.ProposalHash}))
			noValue("history", ask("history", obj{}))
			for in, content := range snapshot(t, s.root) {
				noValue(in, content)
			}
			if !strings.Contains(ask("state", obj{"address": s.addr}), "$redacted") {
				t.Error("the ledger has no fingerprint of it")
			}
			clean := func(when string) {
				t.Helper()
				var out scanServedJSON
				callToolJSON(t, s.session, "scan", obj{"stack": "payments", "address": s.addr}, &out)
				if out.Summary.Clean != 1 {
					t.Errorf("%s: %+v", when, out)
				}
			}
			clean("read again")
			t.Setenv(saidVar, "another value now")
			clean("read again when the secret has another value")

			// The ledger has this one written out, from before it was a secret's.
			t.Setenv("FAKEPROVIDER_EXTRA_TAG", "plain=db://written-out")
			callToolJSON(t, s.session, "plan", reconcileArgs(s.addr, "keep"), &p)
			s.approve(t, p.ApprovalURL)
			clean("written out")
			if !strings.Contains(ask("state", obj{"address": s.addr}), `db://written-out`) {
				t.Error("the ledger does not have it written out, so this test shows nothing")
			}
			t.Setenv(saidVar, "written-out")
			clean("written out, and now a secret's value")
		})
	}
}

// TestProviderOutput_SecretsThatCantBeRead: nothing of what a provider says
// or returns is passed on if the values can't be looked for in it.
func TestProviderOutput_SecretsThatCantBeRead(t *testing.T) {
	s := newOwnServer(t)
	p := s.plan(t, createWidget("b"))
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	later := s.plan(t, createWidget("c"))
	if err := s.channel.approve(later.ProposalHash); err != nil {
		t.Fatal(err)
	}
	made := madeAtProvider(t)
	t.Setenv(saidVar, saidValue)
	t.Setenv("FAKEPROVIDER_SAYS_VAR", saidVar)
	t.Setenv("FAKEPROVIDER_EXTRA_TAG", "note=returned")
	s.secrets.err = errors.New("the vault is down")
	for _, says := range []string{"start", "configure", "read", "read-diagnostic", ""} {
		t.Setenv("FAKEPROVIDER_SAYS", says)
		calls := map[string]obj{
			"scan":  {"stack": "payments", "address": widgetBAddr},
			"plan":  reconcileArgs(widgetBAddr, "keep"),
			"apply": {"stack": "payments", "proposal_hash": later.ProposalHash},
		}
		for tool, args := range calls {
			text := toolTextContent(t, callTool(t, s.session, tool, args))
			saysAll(t, tool+", "+says, text, []string{"the value of the secret db_password could not be read"})
			for _, not := range []string{"login failed", "db.internal", "note", "returned\"", "the vault is down"} {
				if strings.Contains(text, not) {
					t.Errorf("%s, %s repeats %q: %s", tool, says, not, text)
				}
			}
		}
	}
	if got := madeAtProvider(t); got != made {
		t.Errorf("the provider holds %q, and had %q", got, made)
	}
}

// TestProviderOutput_ASecretIsReadOnce: an apply knows the values before it
// starts a provider, and sends the ones that it knows.
func TestProviderOutput_ASecretIsReadOnce(t *testing.T) {
	s := newOwnServer(t)
	p := s.plan(t, change("add b", widget("create", "b", ref("db_password"))))
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	s.secrets.asked.Store(0)
	if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied || !strings.Contains(atProvider(t, "b"), vaultValue) {
		t.Fatalf("%+v", out)
	}
	if n := s.secrets.asked.Load(); n != 1 {
		t.Errorf("the source was asked %d times", n)
	}
}

// TestProviderOutput_OfAShortSecret: the message can still be read.
func TestProviderOutput_OfAShortSecret(t *testing.T) {
	s := newOutputStack(t, false)
	for value, want := range map[string]string{
		"a":    "login failed for user app with password " + provider.SecretMark + " at db.internal",
		"at":   "login failed for user app with password " + provider.SecretMark + " " + provider.SecretMark + " db.internal",
		"fail": "login " + provider.SecretMark + "ed for user app with password " + provider.SecretMark + " at db.internal",
	} {
		t.Setenv(saidVar, value)
		t.Setenv("FAKEPROVIDER_SAYS", "read")
		var out scanServedJSON
		callToolJSON(t, s.session, "scan", obj{"stack": "payments", "address": s.addr}, &out)
		if got := out.Resources[0].Reason; !strings.HasSuffix(got, want) {
			t.Errorf("%s: %s", value, got)
		}
	}
}

// TestProviderOutput_OnlyThroughTheCleaner keeps the next caller to it. A
// provider is run by provider.Launch and provider.Dump, which ask for the
// secrets to take out. So in this package nothing says that there are none, and
// a program is run in the places below, none of which is a provider.
func TestProviderOutput_OnlyThroughTheCleaner(t *testing.T) {
	runs := map[string]int{
		"dynamicprovider.go": 2, // go build, git
		"sdkinitrepo.go":     1, // go mod tidy
		"version.go":         2, // git
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			switch {
			case pkg == nil:
			case pkg.Name == "provider" && sel.Sel.Name == "NoSecrets":
				t.Errorf("%s: a stack's secrets are newStackSecrets, also if it declares none", f)
			case pkg.Name == "exec" && strings.HasPrefix(sel.Sel.Name, "Command"), pkg.Name == "os" && sel.Sel.Name == "StartProcess":
				found[f]++
			}
			return true
		})
	}
	if !maps.Equal(found, runs) {
		t.Errorf("programs are run in %v, and this test knows %v. If it is a provider, run it with provider.Launch or provider.Dump", found, runs)
	}
}
