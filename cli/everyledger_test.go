package cli

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-384. Every command says where its ledger is in one way, and works on one in
// a directory and on one in a remote store.

// remoteWithLogin is remoteAddress as somebody gives it to a command.
const remoteWithLogin = "mem://usr1name:pw2word@acme-ledger/payments/?region=eu-west-1&session_token=sek3ret"

func hasNoLogin(t *testing.T, what, text string) {
	t.Helper()
	for _, part := range []string{"usr1name", "pw2word", "sek3ret"} {
		if strings.Contains(text, part) {
			t.Errorf("%s has %q in it:\n%s", what, part, text)
		}
	}
}

// leaves is every command that does something, by its path without ubx.
func leaves(cmd *cobra.Command) map[string]*cobra.Command {
	found := map[string]*cobra.Command{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Runnable() {
			found[strings.TrimPrefix(c.CommandPath(), "ubx ")] = c
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(cmd)
	return found
}

// TestCommands_NameALedgerInOneWay: the flags are the same everywhere, and each
// command that has one is tried below.
func TestCommands_NameALedgerInOneWay(t *testing.T) {
	var with []string
	for name, cmd := range leaves(NewRootCmd()) {
		for _, gone := range []string{"stack", "ledger-dir", "ledger-dir-target"} {
			if cmd.Flags().Lookup(gone) != nil {
				t.Errorf("ubx %s has --%s", name, gone)
			}
		}
		if f := cmd.Flags().Lookup("ledger"); f != nil {
			with = append(with, name)
			if f.Usage != ledgerFlagUsage && name != "init" { // where it is to be
				t.Errorf("ubx %s says of --ledger: %s", name, f.Usage)
			}
		}
	}
	slices.Sort(with)
	want := slices.Sorted(maps.Keys(triedCommands))
	if !slices.Equal(with, want) {
		t.Errorf("--ledger is on %q\nand tried on    %q", with, want)
	}
}

// triedCommands is what TestCommands_WhereTheLedgerIs does with each command, on
// a stack with one resource whose note was changed by hand. exit is its code.
var triedCommands = map[string]struct {
	args func(t *testing.T, s *recordedStack) []string
	exit int
	says string
	only string // "remote" if it works on nothing else
}{
	"accept": {args: func(t *testing.T, s *recordedStack) []string {
		return []string{"accept", s.plan(s.planned(t, vaultAs("c", "create", obj{"note": "one"})))}
	}, says: "accepted "},
	"init": {args: func(t *testing.T, s *recordedStack) []string {
		return []string{"init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0"}
	}, exit: 2, says: `has the settings of stack "payments" already`},
	"plan": {args: func(t *testing.T, s *recordedStack) []string {
		return []string{"plan", intentOf(t, "payments", vaultAs("c", "create", obj{"note": "one"}))}
	}, says: "+1 ~0 -0"},
	"providers check": {args: func(t *testing.T, s *recordedStack) []string {
		s.published.has(map[string][]string{"acme/widgets": {"1.5.0", "1.4.0"}})
		return []string{"providers", "check"}
	}, exit: 1, says: "acme/widgets: 1.4.0 -> 1.5.0"},
	"render": {args: func(t *testing.T, s *recordedStack) []string {
		setInAPI(t, "note", "one")
		return []string{"render", "--sync-overrides"}
	}, says: "drift"},
	"resolve": {args: func(t *testing.T, s *recordedStack) []string {
		return []string{"resolve", intentOf(t, "payments", vaultAs("c", "create", obj{"note": "one"}))}
	}, says: `"stack": "payments"`},
	"revert-plan": {args: func(t *testing.T, s *recordedStack) []string {
		file := filepath.Join(t.TempDir(), "revert.json")
		s.run(t, "scan", "--type", "fake_vault", "--name", "b", "--propose", "revert", "--no-attribution", "--out", file)
		return []string{"revert-plan", mustExtractID(t, s.ok(t, "accept", file))}
	}, says: "--- plan ---"},
	"scan": {args: func(t *testing.T, s *recordedStack) []string {
		return []string{"scan", "--no-attribution"}
	}, exit: 1, says: "by hand"},
	"ship": {args: func(t *testing.T, s *recordedStack) []string {
		hash := s.planned(t, vaultAs("c", "create", obj{"note": "one"}))
		s.ok(t, "accept", s.plan(hash))
		return []string{"ship", hash}
	}, says: "payments.fake_vault.c"},
	"stats":    {args: func(t *testing.T, s *recordedStack) []string { return []string{"stats"} }, says: "2 proposal(s) total"},
	"store gc": {args: func(t *testing.T, s *recordedStack) []string { return []string{"store", "gc"} }, says: "orphan", only: "remote"},
	"verify":   {args: func(t *testing.T, s *recordedStack) []string { return []string{"verify"} }, says: "chain: intact"},
}

// TestCommands_WhereTheLedgerIs: in a directory or a remote store, said by the
// flag or the variable, and for a directory also by where the command runs. No
// login is in the output.
func TestCommands_WhereTheLedgerIs(t *testing.T) {
	stack := func(t *testing.T, remote bool) *recordedStack {
		s := newRecordedStack(t)
		if remote {
			s.inARemoteStore(t)
			s.at = remoteWithLogin
		}
		s.approve(t, core.StackSettings{Providers: []core.SettingsProvider{
			{Kind: core.ProviderTerraform, Source: "acme/widgets", Version: "1.4.0"}, {Kind: core.ProviderUbx, Name: "vault", Source: "ubiquex/vault", Version: "1.4.0"}}})
		s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
		setInAPI(t, "note", "by hand")
		return s
	}
	for name, c := range triedCommands {
		for _, where := range []string{"directory", "remote"} {
			for _, how := range []string{"flag", "variable", "working directory"} {
				if where == "remote" && how == "working directory" || c.only != "" && c.only != where {
					continue
				}
				t.Run(name+", "+where+", "+how, func(t *testing.T) {
					s := stack(t, where == "remote")
					args := c.args(t, s)
					t.Setenv(ledgerVariable, "")
					switch how {
					case "flag":
						t.Setenv(ledgerVariable, t.TempDir()) // the flag wins
						args = append(args, "--ledger", s.at)
					case "variable":
						t.Setenv(ledgerVariable, s.at)
					}
					t.Chdir(s.root)
					out, err := runUbx(t, nil, args...)
					said := out + errText(err)
					if exitCode(err) != c.exit || !strings.Contains(said, c.says) {
						t.Errorf("ended with %d, want %d and %q:\n%s", exitCode(err), c.exit, c.says, said)
					}
					hasNoLogin(t, "the output", said)
					chain, err := s.ledger().Chain()
					if err != nil {
						t.Fatal(err)
					}
					hasNoLogin(t, "the ledger", asJSON(t, chain))
					if left := snapshot(t, s.root); where == "remote" && len(left) > 0 {
						t.Errorf("a stack in a remote store has files here: %q", slices.Sorted(maps.Keys(left)))
					}
				})
			}
		}
	}
}

// TestPromote_WhereTheLedgersAre: each of the two in a directory or in a store,
// and each stack goes by its own settings.
func TestPromote_WhereTheLedgersAre(t *testing.T) {
	requireDeno(t)
	program, err := filepath.Abs("testdata/sdk_resolve/create_widget.ts")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"none", "from", "to"} {
		for _, how := range []string{"flag", "variable"} {
			t.Run(remote+", "+how, func(t *testing.T) {
				s := newRecordedStack(t)
				source, target := s, s
				local := *s
				local.root = t.TempDir()
				local.at, local.ledger = local.root, func() *core.Ledger { return core.Open(local.root) }
				switch remote {
				case "none":
					source = &local
				case "from":
					target = &local
					s.inARemoteStore(t)
					s.at = remoteWithLogin
				case "to":
					source = &local
					s.inARemoteStore(t)
					s.at = remoteWithLogin
				}
				source.approve(t, s.settings("1.4.0", "1.4.0", nil))
				target.approve(t, s.settings("1.5.0", "1.4.0", nil))
				head, err := source.ledger().Head()
				if err != nil {
					t.Fatal(err)
				}
				p := stackChange("payments", head, "a")
				p.Intent.Sources = []core.IntentSource{{Kind: "document", Ref: program, ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(raw))}}
				id := record(t, source.ledger(), p)

				file := filepath.Join(t.TempDir(), "plan.json")
				args := []string{"promote", id, "--to", target.at, "--out", file}
				if how == "flag" {
					args = append(args, "--from", source.at)
				} else {
					t.Setenv(ledgerVariable, source.at)
				}
				s.started(t)
				out, err := runUbx(t, nil, args...)
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if got := s.started(t); got != "vault/1.4.0 widgets/1.5.0" {
					t.Errorf("it started %s, and the target has 1.5.0", got)
				}
				hasNoLogin(t, "the output", out)
				planned, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				hasNoLogin(t, "the plan", string(planned))
				target.ok(t, "accept", file)
			})
		}
	}
}

// TestCommands_OnALedgerWithoutSettings: it can have entries, from before there
// were any, or nothing at all. What needs settings is refused, before it downloads
// or starts a provider, and says how to propose them. What only reads the ledger
// works, and so does what gives it settings.
func TestCommands_OnALedgerWithoutSettings(t *testing.T) {
	change := func(s *recordedStack, t *testing.T) string {
		head, err := s.ledger().Head()
		if err != nil {
			t.Fatal(err)
		}
		return jsonFile(t, stackChange("payments", head, "b"))
	}
	tfstate := filepath.Join(t.TempDir(), "x.tfstate")
	writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[{"mode":"managed","type":"fake_widget","name":"api","instances":[{"attributes":{"id":"api"}}]}]}`)
	const works = "works"
	for name, c := range map[string]struct {
		args  func(t *testing.T, s *recordedStack, id string) []string
		says  string // works, or the refusal if it is another one
		empty string // the same on a ledger with nothing in it, if that differs
	}{
		"accept": {args: func(t *testing.T, s *recordedStack, _ string) []string { return []string{"accept", change(s, t)} }},
		"init": {args: func(t *testing.T, s *recordedStack, _ string) []string {
			return []string{"init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0", "--out", filepath.Join(t.TempDir(), "p.json")}
		}, says: works},
		"plan": {args: func(t *testing.T, _ *recordedStack, _ string) []string {
			return []string{"plan", intentOf(t, "payments", widgetAs("create", "a", "prod"))}
		}},
		"providers check": {args: func(*testing.T, *recordedStack, string) []string { return []string{"providers", "check"} }},
		"render":          {args: func(*testing.T, *recordedStack, string) []string { return []string{"render", "--sync-overrides"} }},
		"resolve": {args: func(t *testing.T, _ *recordedStack, _ string) []string {
			return []string{"resolve", intentOf(t, "payments", widgetAs("create", "a", "prod"))}
		}},
		"revert-plan": {args: func(_ *testing.T, _ *recordedStack, id string) []string { return []string{"revert-plan", id} }, says: "not drift_revert", empty: "there is no ledger at"},
		"scan":        {args: func(*testing.T, *recordedStack, string) []string { return []string{"scan"} }},
		"scan of one": {args: func(*testing.T, *recordedStack, string) []string {
			return []string{"scan", "--type", "fake_widget", "--name", "a", "--propose", "adopt", "--lookup", `{"id":"a"}`}
		}},
		"scan --all": {args: func(*testing.T, *recordedStack, string) []string {
			return []string{"scan", "--all", "--tfstate", tfstate}
		}},
		"ship":   {args: func(_ *testing.T, _ *recordedStack, id string) []string { return []string{"ship", id, "--yes"} }, empty: "no accepted proposal"},
		"stats":  {args: func(*testing.T, *recordedStack, string) []string { return []string{"stats"} }, says: works, empty: "there is no ledger at"},
		"verify": {args: func(*testing.T, *recordedStack, string) []string { return []string{"verify"} }, says: works, empty: "there is no ledger at"},
	} {
		for where, begin := range initPlaces(t) {
			for _, empty := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, empty=%t", name, where, empty), func(t *testing.T) {
					s, id := begin(t), nobodysID
					if !empty {
						id = record(t, s.ledger(), stackChange("payments", "", "a"))
					}
					before := s.entries(t)
					out, err := s.run(t, c.args(t, s, id)...)
					want := c.says
					if empty && c.empty != "" {
						want = c.empty
					}
					switch {
					case want == works:
						if err != nil {
							t.Errorf("%v\n%s", err, out)
						}
					case exitCode(err) != 2:
						t.Errorf("ended with %d: %v\n%s", exitCode(err), err, out)
					case want == "":
						saysAll(t, "the refusal", errText(err), []string{"the ledger at " + s.at + " has no settings", "ubx init --ledger " + s.at, "ubx mcp --serve " + s.at})
					default:
						saysAll(t, "the refusal", errText(err), []string{want})
					}
					if got := s.started(t); got != "" {
						t.Errorf("it started %s", got)
					}
					if got := s.published.wasAsked(); len(got) > 0 && name != "init" {
						t.Errorf("it asked for %q", got)
					}
					if got := s.entries(t); !slices.Equal(got, before) {
						t.Errorf("the ledger has %q, and had %q", got, before)
					}
				})
			}
		}
	}
}

// entries is the ids in the ledger.
func (s *recordedStack) entries(t *testing.T) (ids []string) {
	t.Helper()
	chain, err := s.ledger().Chain()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range chain {
		ids = append(ids, p.ID)
	}
	return ids
}

// TestMCP_OneOfEach: a server with a stack in a directory and one in a remote
// store works on both, and each can read the other. Its plans and pages have no
// login.
func TestMCP_OneOfEach(t *testing.T) {
	s := newRecordedStack(t)
	web := t.TempDir()
	s.inARemoteStore(t)
	s.at = remoteWithLogin
	for stack, l := range map[string]*core.Ledger{"payments": s.ledger(), "web": core.Open(web)} {
		p, err := l.ProposeSettings(stack, core.StackSettings{Providers: []core.SettingsProvider{{Kind: core.ProviderTerraform, Source: "acme/widgets", Version: "1.4.0"}}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := core.Accept(l, p); err != nil {
			t.Fatal(err)
		}
	}
	h := newChangeHarnessForRoots(t, s.at, web)
	var said strings.Builder
	places := map[string]string{}
	for _, e := range h.stacks(t) {
		places[e.Name] = e.Ledger
	}
	if want := map[string]string{"payments": "mem://acme-ledger/payments/?region=eu-west-1", "web": web}; !maps.Equal(places, want) {
		t.Fatalf("%q, want %q", places, want)
	}
	apply := func(stack string, resource obj) {
		t.Helper()
		var p planJSON
		callToolJSON(t, h.session, "plan", planArgs(stack, obj{"resources": []any{resource}}), &p)
		_, body := getPage(t, p.ApprovalURL)
		h.approveAll(t, p)
		var out applyJSON
		callToolJSON(t, h.session, "apply", obj{"stack": stack, "proposal_hash": p.ProposalHash}, &out)
		if out.Outcome != "applied" {
			t.Fatalf("%+v", out)
		}
		said.WriteString(asJSON(t, p) + body + asJSON(t, out))
	}
	apply("payments", widgetAs("create", "one", "prod"))
	apply("web", widgetAs("create", "one", "prod"))
	for stack, other := range map[string]string{"payments": "web", "web": "payments"} {
		apply(stack, obj{"type": "fake_widget", "name": "two", "op": "create", "config": obj{"name": obj{"$cross": obj{"ledger_dir": places[other], "to": other + ".fake_widget.one.name"}}}})
	}
	for tool, args := range map[string]obj{"stacks": {}, "history": {"stack": "payments"}, "state": {"stack": "payments"}, "scan": {"stack": "payments"}, "why": {"stack": "payments", "subject": "payments.fake_widget.two"}} {
		said.WriteString(toolTextContent(t, callTool(t, h.session, tool, args)))
	}
	hasNoLogin(t, "what the server said", said.String())
	chain, err := s.ledger().Chain()
	if err != nil {
		t.Fatal(err)
	}
	hasNoLogin(t, "the ledger", asJSON(t, chain))
}

// TestShip_AHandMadePlanOnALedgerWithoutSettings: ship accepts a plan before it
// applies it, so it says first that there are no settings.
func TestShip_AHandMadePlanOnALedgerWithoutSettings(t *testing.T) {
	s := newRecordedStack(t)
	first := record(t, s.ledger(), stackChange("payments", "", "a"))
	p := stackChange("payments", first, "b")
	hash, err := core.Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writePlanFile(inDir(s.root), hash, []byte(asJSON(t, p))); err != nil {
		t.Fatal(err)
	}
	out, err := s.run(t, "ship", hash, "--yes")
	if exitCode(err) != 2 {
		t.Errorf("%v\n%s", err, out)
	}
	saysAll(t, "ship", errText(err), []string{"nothing was accepted or applied", "has no settings"})
	if got := s.entries(t); !slices.Equal(got, []string{first}) {
		t.Errorf("the ledger has %q", got)
	}
}

// TestScan_ProposeForAWholeStackInAStore is refused before anything is read: it
// would have nowhere to keep its plans.
func TestScan_ProposeForAWholeStackInAStore(t *testing.T) {
	s := newRecordedStack(t)
	s.inARemoteStore(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	setInAPI(t, "note", "by hand")
	s.started(t)
	out, err := s.run(t, "scan", "--propose", "adopt")
	if exitCode(err) != 2 || !strings.Contains(errText(err), "has no directory for them") || s.started(t) != "" {
		t.Errorf("%v\n%s", err, out)
	}
	file := filepath.Join(t.TempDir(), "adopt.json")
	s.run(t, "scan", "--propose", "adopt", "--type", "fake_vault", "--name", "b", "--no-attribution", "--out", file)
	s.ok(t, "accept", file)
}

// TestConfig_AnAddressInTheFile: the table is ignored, with a warning that says
// what took its place, and the login in it is not shown.
func TestConfig_AnAddressInTheFile(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, "stack = \"payments\"\n[ledger]\nstore = \"s3://usr1name:pw2word@acme-ledger/?session_token=sek3ret\"\n")
	withConfigSearchDir(t, dir)
	out, err := runUbx(t, nil, "config")
	if err != nil {
		t.Fatal(err)
	}
	saysAll(t, "ubx config", out, []string{"payments", "--ledger or " + ledgerVariable})
	hasNoLogin(t, "ubx config", out)
}
