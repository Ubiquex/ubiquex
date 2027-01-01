package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-384. `ubx init` proposes the first settings of a stack, as the plan tool
// does, and a person approves them in the terminal.

// initPlaces are the two places that a new stack's ledger can be in, both empty.
func initPlaces(t *testing.T) map[string]func(t *testing.T) *recordedStack {
	t.Helper()
	return map[string]func(t *testing.T) *recordedStack{
		"a directory": newRecordedStack,
		"a remote store": func(t *testing.T) *recordedStack {
			s := newRecordedStack(t)
			s.inARemoteStore(t)
			return s
		},
	}
}

func settingsIn(t *testing.T, s *recordedStack) *core.StackSettings {
	t.Helper()
	got, err := s.ledger().Settings()
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return nil
	}
	return &got.Settings.After
}

var initArgs = []string{"init", "--name", "payments", "--provider", "ubiquex/vault", "--provider", "acme/widgets@1.4.0", "--set", "region=eu-west-1"}

// TestInit_InATerminal: it shows the settings, asks, and a stack begins. No program
// but ubx's own is downloaded or started before that, or by it.
func TestInit_InATerminal(t *testing.T) {
	for where, begin := range initPlaces(t) {
		t.Run(where, func(t *testing.T) {
			s := begin(t)
			s.published.has(map[string][]string{"ubiquex/ubx-schema-vault": {"1.5.0", "1.4.0"}, "acme/widgets": {"1.5.0", "1.4.0"}})
			out, err := runUbxTTY(t, "yes\n", nil, append(slices.Clone(initArgs), "--ledger", s.at)...)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			before, after, asked := strings.Cut(out, "Only 'yes' accepted:")
			if !asked {
				t.Fatalf("it did not ask:\n%s", out)
			}
			saysAll(t, "what it shows before it asks", before, []string{"payments", s.at, "ubiquex/ubx-schema-vault", "1.5.0", "1.4.0", "acme/widgets", "eu-west-1"})
			saysAll(t, "what it says after", after, []string{"accepted", settingsUsed, "ubx plan", orWithAnAgent})
			withTerminal(t, false)
			want := s.settings("1.4.0", "1.5.0", core.ProviderSettings{"region": "eu-west-1"}).Providers
			if got := settingsIn(t, s); got == nil || jsonOf(t, got.Providers) != jsonOf(t, want) {
				t.Errorf("the ledger has %+v", got)
			}
			if got := s.started(t); got != "vault/1.5.0" {
				t.Errorf("it started %q", got)
			}

			// The stack is there: a change goes through.
			s.applied(t, widgetAs("create", "a", "prod"))
			saysAll(t, "verify", s.ok(t, "verify"), []string{"chain: intact"})

			out, err = runUbxTTY(t, "yes\n", nil, append(slices.Clone(initArgs), "--ledger", s.at)...)
			if exitCode(err) != 2 {
				t.Fatalf("a second one: %v\n%s", err, out)
			}
			saysAll(t, "a second one", errText(err), []string{`has the settings of stack "payments" already`, "ubx mcp --serve " + s.at})
		})
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestInit_OnlyYesApproves: any other answer leaves nothing.
func TestInit_OnlyYesApproves(t *testing.T) {
	for where, begin := range initPlaces(t) {
		for _, answer := range []string{"", "\n", "y\n", "no\n", "YES\n", " yes\n"} {
			t.Run(where+" "+answer, func(t *testing.T) {
				s := begin(t)
				s.published.has(map[string][]string{"ubiquex/ubx-schema-vault": {"1.4.0"}, "acme/widgets": {"1.4.0"}})
				before := snapshot(t, s.root)
				out, err := runUbxTTY(t, answer, nil, append(slices.Clone(initArgs), "--ledger", s.at)...)
				if err != nil || !strings.Contains(out, "nothing was approved, and nothing was written") {
					t.Fatalf("%v\n%s", err, out)
				}
				if got := settingsIn(t, s); got != nil {
					t.Errorf("the ledger has %+v", got)
				}
				if got := changed(before, snapshot(t, s.root)); len(got) > 0 {
					t.Errorf("it wrote %v", got)
				}
			})
		}
	}
}

// TestInit_WithoutATerminal: nobody was asked, so nothing is approved, and it says
// how to approve it.
func TestInit_WithoutATerminal(t *testing.T) {
	for where, begin := range initPlaces(t) {
		t.Run(where, func(t *testing.T) {
			s := begin(t)
			s.published.has(map[string][]string{"ubiquex/ubx-schema-vault": {"1.4.0"}, "acme/widgets": {"1.4.0"}})
			file := filepath.Join(t.TempDir(), "settings.json")
			args := append(slices.Clone(initArgs), "--ledger", s.at)
			out, err := runUbx(t, nil, args...)
			if s.kept != nil {
				if exitCode(err) != 2 || !strings.Contains(errText(err), "--out <file>") {
					t.Fatalf("without --out: %v\n%s", err, out)
				}
				out, err = runUbx(t, nil, append(args, "--out", file)...)
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := settingsIn(t, s); got != nil {
				t.Fatalf("it approved %+v", got)
			}
			_, next, says := strings.Cut(out, "\n  ubx ")
			if !says || !strings.Contains(out, "Nothing is approved yet: this is not a terminal") {
				t.Fatal(out)
			}
			// What it says to run is run as it stands.
			if out, err := runUbx(t, nil, strings.Fields(strings.SplitN(next, "\n", 2)[0])...); err != nil {
				t.Fatalf("ubx %s: %v\n%s", next, err, out)
			}
			if got := settingsIn(t, s); got == nil || len(got.Providers) != 2 {
				t.Errorf("the ledger has %+v", got)
			}
			if got := s.started(t); got != "vault/1.5.0" {
				t.Errorf("it started %q", got)
			}
		})
	}
}

// TestInit_SameAsThePlanTool: what it proposes is what plan does with the same
// words.
func TestInit_SameAsThePlanTool(t *testing.T) {
	s := newRecordedStack(t)
	s.published.has(map[string][]string{"ubiquex/ubx-schema-vault": {"1.4.0"}, "acme/widgets": {"1.4.0"}})
	if out, err := s.run(t, initArgs...); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plans, err := listPlanFiles(inDir(s.root))
	if err != nil || len(plans) != 1 {
		t.Fatalf("%v, %v", plans, err)
	}

	h := newChangeHarnessForRoots(t, "payments="+t.TempDir())
	p := h.planSettings(t, obj{"providers": obj{"vault": obj{}, "acme/widgets": obj{"version": "1.4.0", "config": obj{"region": "eu-west-1"}}}})
	if got, want := jsonOf(t, plans[0].P.Settings), jsonOf(t, h.waiting(t, "payments", p.ProposalHash).Settings); got != want {
		t.Errorf("init proposes\n %s, and plan\n %s", got, want)
	}
}

// TestInit_Refuses what can't be the beginning of a stack, before anything is
// looked up, and leaves nothing.
func TestInit_Refuses(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-there")
	for name, c := range map[string]struct {
		args []string
		says []string
	}{
		"no name":                   {[]string{"--provider", "ubiquex/vault"}, []string{"--name is required"}},
		"a name that can't be one":  {[]string{"--name", "a.b", "--provider", "ubiquex/vault"}, []string{"--name"}},
		"no provider":               {[]string{"--name", "payments"}, []string{"--provider is required"}},
		"a provider without source": {[]string{"--name", "payments", "--provider", "@1.4.0"}, []string{`--provider "@1.4.0"`}},
		"an empty version":          {[]string{"--name", "payments", "--provider", "ubiquex/vault@"}, []string{"<source>@<version>"}},
		"a provider twice":          {[]string{"--name", "payments", "--provider", "ubiquex/vault", "--provider", "ubiquex/vault@1.4.0"}, []string{"names ubiquex/vault twice"}},
		"a region for ubx's own":    {[]string{"--name", "payments", "--provider", "ubiquex/vault", "--set", "region=eu-west-1"}, []string{"--set region", "none of the providers has a setting region"}},
		"a setting with no value":   {[]string{"--name", "payments", "--provider", "acme/a", "--set", "region"}, []string{"without a setting and a value", "region=eu-central-1"}},
		"a setting with nothing":    {[]string{"--name", "payments", "--provider", "acme/a", "--set", "region="}, []string{"--set region has no value"}},
		"a setting of nobody":       {[]string{"--name", "payments", "--provider", "acme/a", "--set", "b.region=eu-west-1"}, []string{`--provider names no "b"`, "acme/a"}},
		"a setting twice":           {[]string{"--name", "payments", "--provider", "acme/a", "--set", "region=a", "--set", "region=b"}, []string{"--set region is there twice"}},
		"a range":                   {[]string{"--name", "payments", "--provider", "acme/widgets@~> 1.4"}, []string{`no version "~> 1.4"`}},
		"a directory not there":     {[]string{"--name", "payments", "--provider", "ubiquex/vault", "--ledger", missing}, []string{missing, "does not exist"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRecordedStack(t)
			args := append([]string{"init"}, c.args...)
			if !slices.Contains(args, "--ledger") {
				args = append(args, "--ledger", s.root)
			}
			out, err := runUbxTTY(t, "yes\n", nil, args...)
			if exitCode(err) != 2 {
				t.Fatalf("%v\n%s", err, out)
			}
			saysAll(t, "the refusal", errText(err), c.says)
			if got := s.published.wasAsked(); len(got) > 0 && name != "a range" && name != "a region for ubx's own" {
				t.Errorf("it looked up %v", got)
			}
			if got := snapshot(t, s.root); len(got) > 0 {
				t.Errorf("it wrote %v", got)
			}
		})
	}
}

// TestInit_OnALedgerOfAnother stack, or on what is left of one.
func TestInit_OnALedgerOfAnother(t *testing.T) {
	s := newRecordedStack(t)
	recordSettings(t, core.Open(s.root), "payments")
	args := []string{"init", "--name", "somebody-elses", "--provider", "ubiquex/vault@1.4.0", "--ledger", s.root}
	_, err := runUbxTTY(t, "yes\n", nil, args...)
	if exitCode(err) != 2 || !strings.Contains(errText(err), `has the settings of stack "payments" already`) {
		t.Errorf("%v", err)
	}
	if err := os.Remove(filepath.Join(s.root, ".ubx", "ledger.lock")); err != nil {
		t.Fatal(err)
	}
	_, err = runUbxTTY(t, "yes\n", nil, args...)
	if exitCode(err) != 2 || !strings.Contains(errText(err), "there is no .ubx/ledger.lock") {
		t.Errorf("%v", err)
	}
}

// TestInit_WhereTheLedgerIs: the variable, or else the working directory, which
// can be empty.
func TestInit_WhereTheLedgerIs(t *testing.T) {
	args := []string{"init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0"}
	for name, set := range map[string]func(t *testing.T, s *recordedStack){
		"the variable":          func(t *testing.T, s *recordedStack) { t.Setenv(ledgerVariable, s.at) },
		"the working directory": func(t *testing.T, s *recordedStack) { t.Chdir(s.root) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newRecordedStack(t)
			set(t, s)
			if out, err := runUbxTTY(t, "yes\n", nil, args...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if settingsIn(t, s) == nil {
				t.Error("the ledger has no settings")
			}
		})
	}
}

// TestInit_NoLoginInTheOutput of a store that was given with one.
func TestInit_NoLoginInTheOutput(t *testing.T) {
	s := newRecordedStack(t)
	remoteStacks(t)
	file := filepath.Join(t.TempDir(), "settings.json")
	args := []string{"init", "--name", "payments", "--provider", "ubiquex/vault@1.4.0", "--ledger", paymentsOpened}
	out, err := runUbx(t, nil, append(args, "--out", file)...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	written, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	requireNoCredentials(t, "without a terminal", out+string(written))
	for range 2 { // the second is refused
		out, err = runUbxTTY(t, "yes\n", nil, args...)
		requireNoCredentials(t, "in a terminal", out+errText(err))
	}
	if exitCode(err) != 2 || s.started(t) != "vault/1.4.0" {
		t.Errorf("%v", err)
	}
}
