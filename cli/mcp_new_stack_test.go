package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// UBI-383. A person starts ubx mcp on an empty directory, and the stack begins
// with the settings that they approve.

// hasNothing fails if there is anything in root.
func hasNothing(t *testing.T, when, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != root {
			t.Errorf("%s: there is %s", when, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (h *changeHarness) stacks(t *testing.T) []stackEntryJSON {
	t.Helper()
	var out stacksJSON
	callToolJSON(t, h.session, "stacks", obj{}, &out)
	return out.Stacks
}

const newStackWords = "is new: its ledger has nothing in it, and its settings come first"

// TestNewStack_FromAnEmptyDirectory is all of it with the tools and the page:
// no config file, and no command beside the server. A ledger in a remote store
// begins the same way.
func TestNewStack_FromAnEmptyDirectory(t *testing.T) {
	for name, c := range map[string]struct {
		settings   obj
		render     []string
		providers  string
		resource   func(op, value string) obj
		address    string
		configured []string
	}{
		"with one of ubx's own": {
			settings:  obj{"providers": obj{"vault": obj{}}, "secrets": obj{"add": []string{"db_password"}}},
			render:    []string{"+ vault 1.5.0", "github.com/ubiquex/ubx-schema-vault 1.5.0", `secrets = ["db_password"]`},
			providers: "vault 1.5.0",
			resource:  func(op, value string) obj { return vaultAs("main", op, obj{"note": value}) },
			address:   "payments.fake_vault.main",
		},
		"with one of Terraform's": {
			settings:   obj{"providers": obj{"acme/widgets": obj{"version": "1.4.0", "config": obj{"region": "eu-west-1"}}}},
			render:     []string{"+ acme/widgets 1.4.0", `region = "eu-west-1"`},
			providers:  "acme/widgets 1.4.0",
			resource:   func(op, value string) obj { return widgetAs(op, "main", value) },
			address:    "payments.fake_widget.main",
			configured: []string{`{"region":"eu-west-1"}`},
		},
	} {
		for where, begin := range initPlaces(t) {
			t.Run(name+", in "+where, func(t *testing.T) {
				s := begin(t)
				root, remote := s.root, s.kept != nil
				if remote {
					s.at, root = remoteWithLogin, ""
				}
				shown := placeFor(t, s.at).String()
				s.published.has(map[string][]string{"ubiquex/ubx-schema-vault": {"1.4.0", "1.5.0"}, "acme/widgets": {"1.4.0"}})
				h := s.served(t)

				stacks := h.stacks(t)
				if len(stacks) != 1 || !stacks[0].New || stacks[0].Name != "" || stacks[0].Root != root || stacks[0].Ledger != shown || stacks[0].Head != "" {
					t.Fatalf("%+v", stacks)
				}
				saysAll(t, "stacks", stacks[0].Next, []string{shown, newStackWords, "It has no name yet", `plan with {"stack": "<the name of the stack>"`})

				p := h.planSettings(t, c.settings)
				saysAll(t, "render", p.Render, append(c.render, "PROVIDERS THIS LETS IN (1)"))
				saysAll(t, "next", p.Next, []string{"starts a new stack, called payments, at " + shown, "Nothing is written to the stack's ledger", "call schema"})
				saysAll(t, "stacks while it waits", h.stacks(t)[0].Next, []string{"waits for approval, with the name payments: " + p.ProposalHash})
				_, body := getPage(t, p.ApprovalURL)
				saysAll(t, "the page", body, []string{"Approve a change to payments"})
				saysAll(t, "apply before", h.applyError(t, p.ProposalHash), []string{"nobody has approved this change yet"})
				hasNothing(t, "before the approval", s.root)
				if got := s.entries(t); len(got) > 0 {
					t.Errorf("before the approval the ledger has %q", got)
				}
				if got := s.started(t); got != "" {
					t.Errorf("%s was started", got)
				}

				h.approveAll(t, p)
				saysAll(t, "apply", h.apply(t, p.ProposalHash).Note, []string{"only records the settings", settingsUsed})
				if got := h.versions(t); got != c.providers {
					t.Errorf("schema answers from %s, want %s", got, c.providers)
				}
				first := h.applied(t, c.resource("create", "one"))
				second := h.applied(t, c.resource("modify", "two"))
				if got := toolTextContent(t, h.scan(t, nil)); !strings.Contains(got, `"clean"`) || strings.Contains(got, `"drifted":[{`) {
					t.Errorf("scan: %s", got)
				}
				var state stateJSON
				callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": c.address}, &state)
				if !strings.Contains(string(state.State), `"two"`) {
					t.Errorf("state: %s", state.State)
				}
				if got := h.settingsNow(t); got.ProposalID != p.ProposalHash {
					t.Errorf("%+v", got)
				}
				var history historyJSON
				callToolJSON(t, h.session, "history", obj{"stack": "payments"}, &history)
				var ids []string
				for _, e := range history.Entries {
					ids = append(ids, e.ID)
				}
				if !slices.Equal(ids, []string{second, first, p.ProposalHash}) {
					t.Errorf("history: %q", ids)
				}
				for _, subject := range []string{c.address, p.ProposalHash} {
					if got := h.why(t, obj{"subject": subject}); got.Verdict != "approved" {
						t.Errorf("why %s: %s %s", subject, got.Verdict, got.VerdictWhy)
					}
				}
				stacks = h.stacks(t)
				if len(stacks) != 1 || stacks[0].New || stacks[0].Next != "" || stacks[0].Name != "payments" || !slices.Equal(stacks[0].Resources, []string{c.address}) {
					t.Errorf("%+v", stacks)
				}
				for _, got := range s.configured(t) {
					if c.configured != nil && !slices.Contains(c.configured, got) {
						t.Errorf("configured with %s", got)
					}
				}
				if entries, _ := filepath.Glob(filepath.Join(s.root, ".ubx", "config*")); len(entries) > 0 {
					t.Errorf("there is a config file: %q", entries)
				}
				if out, err := s.run(t, "verify"); err != nil || strings.Contains(out, "usr1name") {
					t.Errorf("%v\n%s", err, out)
				}
				// A server that starts now has the name from the ledger.
				if again := newChangeHarnessForRoots(t, "payments="+s.at); !slices.Equal(again.served.names(), []string{"payments"}) {
					t.Errorf("%q", again.served.names())
				}
				if remote {
					hasNothing(t, "a stack in a remote store", s.root)
					hasNoLogin(t, "what it said", asJSON(t, []any{p, stacks, history, first, second})+body)
				}
			})
		}
	}
}

// TestNewStack_NothingElseWorksYet: every tool says the same words, and nothing
// is written or started.
func TestNewStack_NothingElseWorksYet(t *testing.T) {
	for name, named := range map[string]bool{"without a name": false, "with one": true} {
		t.Run(name, func(t *testing.T) {
			s := newRecordedStack(t)
			root := s.root
			if named {
				root = "payments=" + root
			}
			h := newChangeHarnessForRoots(t, root)
			next := h.stacks(t)[0].Next
			if got := h.stacks(t)[0]; !got.New || (got.Name == "payments") != named {
				t.Errorf("%+v", got)
			}
			hash := strings.Repeat("a", 64)
			for tool, args := range map[string]obj{
				"state": {}, "schema": {}, "history": {}, "scan": {}, "why": {"subject": hash}, "apply": {"proposal_hash": hash},
				"plan":              planArgs("payments", createWidgetB),
				"plan, a restore":   {"summary": "back", "restore": obj{"to": hash}},
				"plan, a reconcile": {"summary": "keep", "reconcile": obj{"address": "payments.fake_widget.b", "action": "keep"}},
			} {
				args["stack"] = "payments"
				kind, _, _ := strings.Cut(tool, ",")
				if got := callToolError(t, h.session, kind, args); got != next {
					t.Errorf("%s says\n%s\nand stacks\n%s", tool, got, next)
				}
			}
			saysAll(t, "without a stack", callToolError(t, h.session, "plan", obj{"summary": "s", "stack": "", "settings": obj{}}), []string{"stack"})
			saysAll(t, "with nothing in it", h.settingsRefused(t, obj{}), []string{"settings has nothing in it", "at least a provider"})
			hasNothing(t, "after all of them", s.root)
			if got := s.started(t); got != "" {
				t.Errorf("%s was started", got)
			}
			if named {
				saysAll(t, "another name", callToolError(t, h.session, "plan", settingsArgs("billing", obj{})), []string{`"billing" is not served here`, "payments"})
			}
		})
	}
}

var vaultOnly = obj{"providers": obj{"vault": obj{"version": "1.4.0"}}}

// TestNewStack_ItsName: the last plan says it, and only what is approved counts.
func TestNewStack_ItsName(t *testing.T) {
	s := newRecordedStack(t)
	h := s.served(t)
	for _, bad := range []string{"pay ments", "payments.eu", "../payments", "pаyments", "-payments", strings.Repeat("p", 64)} {
		saysAll(t, bad, callToolError(t, h.session, "plan", settingsArgs(bad, vaultOnly)), []string{"can't be the name of a stack"})
	}
	plan := func(name string) planJSON {
		t.Helper()
		var p planJSON
		callToolJSON(t, h.session, "plan", settingsArgs(name, vaultOnly), &p)
		return p
	}
	first := plan("paymnets")
	getPage(t, first.ApprovalURL)
	second := plan("payments")
	if !slices.Equal(second.DroppedPlans, []string{first.ProposalHash}) {
		t.Errorf("%q", second.DroppedPlans)
	}
	saysAll(t, "next", second.Next, []string{"gave the new stack another name, and can no longer be approved: " + first.ProposalHash})
	if status, body := getPage(t, first.ApprovalURL); status == http.StatusOK || strings.Contains(body, "<form") {
		t.Errorf("the first can still be approved: %d\n%s", status, body)
	}
	saysAll(t, "apply of the first", callToolError(t, h.session, "apply", obj{"stack": "paymnets", "proposal_hash": first.ProposalHash}), []string{newStackWords, second.ProposalHash})

	// Declined, it is as if nobody had planned it.
	h.decline(t, second, "not this version")
	saysAll(t, "apply", h.applyError(t, second.ProposalHash), []string{"declined", "not this version"})
	hasNothing(t, "after it was declined", s.root)
	saysAll(t, "schema", callToolError(t, h.session, "schema", obj{"stack": "payments"}), []string{newStackWords, "It has no name yet"})

	h.approveAll(t, plan("payments"))
	if got := h.served.names(); !slices.Equal(got, []string{"payments"}) {
		t.Errorf("%q", got)
	}
	saysAll(t, "another name now", callToolError(t, h.session, "plan", settingsArgs("billing", vaultOnly)), []string{`"billing" is not served here. Served stacks: payments`})
}

// TestNewStack_ApprovedInAnotherProcess, with another name than the plan has
// that waits here.
func TestNewStack_ApprovedInAnotherProcess(t *testing.T) {
	s := newRecordedStack(t)
	h := s.served(t)
	var p planJSON
	callToolJSON(t, h.session, "plan", settingsArgs("billing", vaultOnly), &p)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	if status, body := getPage(t, p.ApprovalURL); status == http.StatusOK || strings.Contains(body, "<form") {
		t.Errorf("%d\n%s", status, body)
	}
	if got := h.versions(t); got != "acme/widgets 1.4.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	saysAll(t, "the other", callToolError(t, h.session, "schema", obj{"stack": "billing"}), []string{`"billing" is not served here`})
}

// TestNewStack_TwoCallsAtOnce end in one stack, with the same name and with two.
func TestNewStack_TwoCallsAtOnce(t *testing.T) {
	for what, names := range map[string][]string{"one name": {"payments", "payments", "payments", "payments"}, "two": {"payments", "billing", "payments", "billing"}} {
		t.Run(what, func(t *testing.T) {
			s := newRecordedStack(t)
			h := s.served(t)
			plans := make([]*planJSON, len(names))
			var all sync.WaitGroup
			for i, name := range names {
				all.Go(func() {
					settings := obj{"providers": obj{"vault": obj{"version": "1.4.0"}}, "secrets": obj{"add": []string{"s" + string(rune('a'+i))}}}
					res := callTool(t, h.session, "plan", settingsArgs(name, settings))
					if !res.IsError {
						var p planJSON
						if json.Unmarshal([]byte(toolTextContent(t, res)), &p) == nil {
							plans[i] = &p
						}
					} else {
						t.Errorf("%s: %s", name, toolTextContent(t, res))
					}
				})
			}
			all.Wait()
			called := h.served.unnamed.called
			if called == nil {
				t.Fatal("no plan is kept")
			}
			waiting := called.waitingPlans(t)
			offered := 0
			for i, p := range plans {
				if p == nil {
					continue
				}
				status, body := getPage(t, p.ApprovalURL)
				if on := status == http.StatusOK; on != slices.Contains(waiting, p.ProposalHash) || on && names[i] != called.Name {
					t.Errorf("%s, %s: status %d, and %q wait for %s", names[i], p.ProposalHash, status, waiting, called.Name)
				} else if on {
					offered++
					// All at once.
					rh, token, _ := formOf(t, body)
					all.Go(func() {
						postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil)
					})
				}
			}
			all.Wait()
			if offered == 0 || what == "one name" && offered != len(names) {
				t.Errorf("%d are offered", offered)
			}
			chain, err := s.ledger().Chain()
			if err != nil || len(chain) != 1 || chain[0].Stack != called.Name {
				t.Errorf("%v %+v", err, chain)
			}
			if got := h.stacks(t); len(got) != 1 || got[0].New || got[0].Name != called.Name {
				t.Errorf("%+v", got)
			}
		})
	}
}

// slowPlans holds back the plans of one stack before they are kept.
type slowPlans struct {
	approval.Plans
	stack         string
	reached, held chan struct{}
}

func (p *slowPlans) Add(ctx context.Context, stack, hash string, data []byte) error {
	if stack == p.stack {
		close(p.reached)
		<-p.held
	}
	return p.Plans.Add(ctx, stack, hash, data)
}

// TestNewStack_AnotherNameWhileOneIsKept: the second waits for the first, and
// takes its place. A plan of the first that was kept later could not be
// approved, and nobody would drop it.
func TestNewStack_AnotherNameWhileOneIsKept(t *testing.T) {
	s := newRecordedStack(t)
	parts := ubxParts()
	slow := &slowPlans{Plans: parts.Plans, stack: "payments", reached: make(chan struct{}), held: make(chan struct{})}
	parts.Plans = slow
	h := newChangeHarnessWith(t, parts, s.root)
	var all sync.WaitGroup
	plan := func(name string) {
		if res := callTool(t, h.session, "plan", settingsArgs(name, vaultOnly)); res.IsError {
			t.Errorf("%s: %s", name, toolTextContent(t, res))
		}
	}
	all.Go(func() { plan("payments") })
	<-slow.reached
	all.Go(func() { plan("billing") })
	time.Sleep(200 * time.Millisecond) // longer than a plan needs
	close(slow.held)
	all.Wait()
	for stack, want := range map[string]int{"payments": 0, "billing": 1} {
		if got, err := parts.Plans.Waiting(context.Background(), stack); err != nil || len(got) != want {
			t.Errorf("%s: %q %v", stack, got, err)
		}
	}
}

// TestNewStack_ApprovedWithTheNameOfAnother that is served, in another process.
// The other one goes on.
func TestNewStack_ApprovedWithTheNameOfAnother(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	empty := t.TempDir()
	h := newChangeHarnessForRoots(t, s.root, empty)
	s.root, s.at = empty, empty
	s.approve(t, s.settings("1.5.0", "1.5.0", nil))
	if got := h.versions(t); got != "acme/widgets 1.4.0, vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	for tool, args := range map[string]obj{"stacks": {}, "state": {"stack": "web"}, "plan": settingsArgs("web", vaultOnly)} {
		saysAll(t, tool, callToolError(t, h.session, tool, args), []string{empty, `is of a stack "payments", and this server serves another one by that name`})
	}
}

// TestNewStack_BesideOthers: the others work as they do, and a name that is not
// there says what the new one needs.
func TestNewStack_BesideOthers(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	empty := t.TempDir()
	h := newChangeHarnessForRoots(t, s.root, empty)
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	stacks := h.stacks(t)
	if len(stacks) != 2 || !stacks[0].New || stacks[0].Root != empty || stacks[1].New || stacks[1].Name != "payments" {
		t.Errorf("%+v", stacks)
	}
	saysAll(t, "one that is not there", callToolError(t, h.session, "state", obj{"stack": "web"}), []string{`"web" is not served here. Served stacks: payments`, empty + " " + newStackWords})
	var p planJSON
	callToolJSON(t, h.session, "plan", settingsArgs("web", vaultOnly), &p)
	saysAll(t, "next", p.Next, []string{"starts a new stack, called web, at " + empty})
	h.approveAll(t, p)
	if got := h.served.names(); !slices.Equal(got, []string{"payments", "web"}) {
		t.Errorf("%q", got)
	}
}

// TestNewStack_WaysToStart are the ways to name what is served, and the ones
// that stop the server before it starts.
func TestNewStack_WaysToStart(t *testing.T) {
	s := newRecordedStack(t)
	s.approve(t, s.settings("1.4.0", "1.4.0", nil))
	before := t.TempDir() // it has a change in its ledger and no settings
	copyLedgerFromBefore(t, before)
	one, other, isFile, noHead, withEquals := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "file"), t.TempDir(), filepath.Join(t.TempDir(), "a=b")
	writeFile(t, isFile, "")
	if err := os.MkdirAll(filepath.Join(noHead, "ledger", "proposals"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(noHead, "ledger", "proposals", strings.Repeat("a", 64)+".json"), "{}")
	if err := os.Mkdir(withEquals, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(withEquals))
	named := t.TempDir()
	writeConfig(t, named, "stack = \"payments\"\n")
	remote := t.TempDir()
	writeConfig(t, remote, "stack = \"payments\"\n[ledger]\nstore = \"file://"+t.TempDir()+"\"\n")

	for name, c := range map[string]struct {
		serve   []string
		names   []string
		unnamed string
		refused []string
	}{
		"an empty directory":                       {serve: []string{one}, unnamed: one},
		"one with a name":                          {serve: []string{"web=" + one}, names: []string{"web"}},
		"two with names":                           {serve: []string{"web=" + one, "dns=" + other}, names: []string{"dns", "web"}},
		"two, and one has a name":                  {serve: []string{"web=" + one, other}, names: []string{"web"}, unnamed: other},
		"beside a stack that is there":             {serve: []string{one, s.root}, names: []string{"payments"}, unnamed: one},
		"a stack with its own name":                {serve: []string{"payments=" + s.root}, names: []string{"payments"}},
		"a directory with a = in its name":         {serve: []string{withEquals}, unnamed: withEquals},
		"one from here with a = in its name":       {serve: []string{"a=b"}, unnamed: withEquals},
		"a name for one with a = in its name":      {serve: []string{"web=" + withEquals}, names: []string{"web"}},
		"a config file that has the name":          {serve: []string{"payments=" + named}, names: []string{"payments"}},
		"one from before, by what the ledger says": {serve: []string{before}, names: []string{"payments"}},

		"two without names":                     {serve: []string{one, other}, refused: []string{one, other, "both new stacks", "--serve <name>="}},
		"another name than the settings have":   {serve: []string{"web=" + s.root}, refused: []string{`is called "payments", and not "web"`}},
		"another name than the entries have":    {serve: []string{"web=" + before}, refused: []string{`is called "payments", and not "web"`}},
		"another name than the config has":      {serve: []string{"web=" + named}, refused: []string{`is called "payments", and not "web"`}},
		"another name in a remote store":        {serve: []string{"web=" + remote}, refused: []string{`is called "payments", and not "web"`}},
		"a name that can't be one":              {serve: []string{"pay.ments=" + one}, refused: []string{"can't be the name of a stack"}},
		"no name before the =":                  {serve: []string{"=" + one}, unnamed: one},
		"one name twice":                        {serve: []string{"web=" + one, "web=" + other}, refused: []string{`"web" is named by both`}},
		"one directory twice":                   {serve: []string{"web=" + one, "dns=" + one}, refused: []string{"have one ledger"}},
		"one directory twice, once with a name": {serve: []string{"web=" + one, one}, refused: []string{"have one ledger"}},
		"a directory that is not there":         {serve: []string{filepath.Join(one, "no")}, refused: []string{"does not exist", "make the directory first"}},
		"a file":                                {serve: []string{isFile}, refused: []string{"is not a directory"}},
		"a ledger without its head":             {serve: []string{noHead}, refused: []string{"no .ubx/ledger.lock"}},
	} {
		t.Run(name, func(t *testing.T) {
			served, page, err := startServing(c.serve, "127.0.0.1:0", &bytes.Buffer{})
			if c.refused != nil {
				if err == nil {
					page.Close()
					t.Fatal("it starts")
				}
				saysAll(t, "the refusal", err.Error(), c.refused)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer page.Close()
			unnamed := ""
			if served.unnamed != nil {
				unnamed = served.unnamed.at.dir
			}
			if !slices.Equal(served.names(), slices.Concat([]string{}, c.names)) || unnamed != c.unnamed {
				t.Errorf("it serves %q and %q", served.names(), unnamed)
			}
		})
	}
	hasNothing(t, "after all of them", one)
	hasNothing(t, "after all of them", other)
}

// copyLedgerFromBefore makes root a stack whose ledger has a change and no settings, as
// one from before has it, and no config file.
func copyLedgerFromBefore(t *testing.T, root string) {
	t.Helper()
	fixture, _, _ := buildFixtureLedger(t)
	if err := os.CopyFS(root, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	if chain, err := core.Open(root).Chain(); err != nil || len(chain) == 0 || chain[0].Stack != "payments" {
		t.Fatalf("%v %+v", err, chain)
	}
}

// TestNewStack_OneFromBeforeIsNot: a ledger with entries and no settings gets
// them in the same way, and the name stays.
func TestNewStack_OneFromBeforeIsNot(t *testing.T) {
	s := newRecordedStack(t)
	copyLedgerFromBefore(t, s.root)
	h := s.served(t)
	if got := h.stacks(t); len(got) != 1 || got[0].New || got[0].Name != "payments" || len(got[0].Resources) != 1 {
		t.Fatalf("%+v", got)
	}
	saysAll(t, "schema", callToolError(t, h.session, "schema", obj{"stack": "payments"}), []string{"stack payments has no provider", "Call plan with settings first"})
	saysAll(t, "another name", callToolError(t, h.session, "plan", settingsArgs("web", vaultOnly)), []string{`"web" is not served here`})
	h.settled(t, vaultOnly)
	if got := h.versions(t); got != "vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	if got := h.stacks(t); got[0].Name != "payments" || len(got[0].Resources) != 2 {
		t.Errorf("%+v", got)
	}
}

// TestNewStack_InTheWorkingDirectory: without --serve it has to have a .ubx/, so
// that a server that was started in the wrong place is not a stack. The error
// says how to start one there.
func TestNewStack_InTheWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	withConfigSearchDir(t, root)
	_, _, err := startServing(nil, "127.0.0.1:0", &bytes.Buffer{})
	if err == nil {
		t.Fatal("it starts")
	}
	saysAll(t, "the refusal", err.Error(), []string{"which holds no stack", "To start a new stack here", "ubx mcp --serve " + root})
	hasNothing(t, "after it was refused", root)

	if err := os.Mkdir(filepath.Join(root, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	served, page, err := startServing(nil, "127.0.0.1:0", &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()
	if served.unnamed == nil || served.unnamed.at.dir != root {
		t.Errorf("%+v", served.unnamed)
	}
	saysAll(t, "stderr", stderr.String(), []string{"a new stack at " + root + ", which has no name yet"})
}

// TestNewStack_WithAConfigFile: the name is from it. If it names a provider, the stack is one from before, and everything works.
func TestNewStack_WithAConfigFile(t *testing.T) {
	const vaultFile = "[providers.vault]\nsource = \"ubiquex/vault\"\nversion = \"1.4.0\"\n"
	s := newRecordedStack(t)
	writeConfig(t, s.root, "stack = \"payments\"\n")
	h := s.served(t)
	if got := h.stacks(t)[0]; !got.New || got.Name != "payments" || !strings.Contains(got.Next, "Stack payments, at "+s.root+", "+newStackWords) {
		t.Errorf("%+v", got)
	}
	h.settled(t, vaultOnly)
	if got := h.versions(t); got != "vault 1.4.0" {
		t.Errorf("schema answers from %s", got)
	}

	s = newRecordedStack(t)
	writeConfig(t, s.root, "stack = \"payments\"\n"+vaultFile)
	h = s.served(t)
	if got := h.stacks(t)[0]; got.New || got.Next != "" {
		t.Errorf("%+v", got)
	}
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}))

	// One of a directory above names another stack, and is not this one's.
	above := t.TempDir()
	writeConfig(t, above, vaultFile)
	below := filepath.Join(above, "web")
	if err := os.Mkdir(below, 0o755); err != nil {
		t.Fatal(err)
	}
	served, err := loadServedStacks([]string{"web=" + below}, ubxParts(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !served.byName["web"].isNew(context.Background()) {
		t.Error("a directory with nothing in it is not new")
	}
}
