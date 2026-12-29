package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// What a test says about a stack: where its ledger is, what it is called, and
// which settings its ledger has.

func inDir(dir string) ledgerPlace { return ledgerPlace{dir: dir} }

// placeFor is the place that --ledger v names.
func placeFor(t *testing.T, v string) ledgerPlace {
	t.Helper()
	at, err := placeOf(v)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// fakeSource is the fake provider as Terraform's. TestMain has it in the mirror
// that every test has.
const fakeSource, fakeVersion = "acme/fake", "1.0.0"

// inMirror is where the mirror in dir has the fake provider.
func inMirror(dir string) string {
	return filepath.Join(dir, filepath.FromSlash(fakeSource), fakeVersion, runtime.GOOS+"_"+runtime.GOARCH, "provider")
}

// runInstead has ubx run the program at path as the fake provider.
func runInstead(t *testing.T, path string) {
	t.Helper()
	mirror := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(inMirror(mirror)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, inMirror(mirror)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UBX_PROVIDER_MIRROR", mirror)
}

// withSettings gives the ledger in dir settings with the fake provider, if it has none.
func withSettings(t *testing.T, dir, stack string, change ...func(*core.StackSettings)) {
	t.Helper()
	l := ledgerAt(t, dir)
	if has, err := l.Settings(); err != nil {
		t.Fatal(err)
	} else if has == nil {
		recordSettings(t, l, stack, change...)
	}
}

// begun gives l settings of stack if there is nothing in it, and returns its head.
func begun(t *testing.T, l *core.Ledger, stack string) string {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head == "" {
		recordSettings(t, l, stack)
		if head, err = l.Head(); err != nil {
			t.Fatal(err)
		}
	}
	return head
}

// named has p name the approval of its parent, if l has that, and returns p. What
// makes proposals does so, and a test that writes one by hand has to.
func named(t *testing.T, l *core.Ledger, p *core.Proposal) *core.Proposal {
	t.Helper()
	if err := l.SetParent(p, p.Parent); err != nil && !errors.Is(err, core.ErrProposalNotFound) {
		t.Fatal(err)
	}
	return p
}

// parentIn is what a proposal in JSON says of its parent, the entry id of l.
func parentIn(t *testing.T, l *core.Ledger, id string) string {
	t.Helper()
	p := named(t, l, &core.Proposal{Parent: id})
	return fmt.Sprintf(`"parent": %q, "parent_acceptance": %q`, id, p.ParentAcceptance)
}

// acceptAfter is core.Accept, after begun if p has no parent.
func acceptAfter(t *testing.T, l *core.Ledger, p *core.Proposal) (*core.Proposal, error) {
	t.Helper()
	if p.Parent == "" {
		p.Parent = begun(t, l, p.Stack)
	}
	return core.Accept(l, named(t, l, p))
}

// recordSettings has a person approve settings of stack with the fake provider,
// and with what change makes of them.
func recordSettings(t *testing.T, l *core.Ledger, stack string, change ...func(*core.StackSettings)) {
	t.Helper()
	s := core.StackSettings{Providers: []core.SettingsProvider{{Kind: core.ProviderTerraform, Source: fakeSource, Version: fakeVersion}}}
	for _, c := range change {
		c(&s)
	}
	p, err := l.ProposeSettings(stack, s, "what "+stack+" is")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Accept(l, p); err != nil {
		t.Fatal(err)
	}
}

// configOf is what a command goes by on l.
func configOf(t *testing.T, l *core.Ledger) *Config {
	t.Helper()
	cfg, err := goBy(l, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// with is settings with these providers and no other.
func with(providers ...core.SettingsProvider) func(*core.StackSettings) {
	return func(s *core.StackSettings) { s.Providers = providers }
}

// terraform is a provider from Terraform's in settings, and own is one of ubx's own.
func terraform(source, version string) core.SettingsProvider {
	return core.SettingsProvider{Kind: core.ProviderTerraform, Source: source, Version: version}
}

func own(name string) core.SettingsProvider {
	return core.SettingsProvider{Kind: core.ProviderUbx, Name: name, Source: "ubiquex/" + name, Version: "1.0.0"}
}

// secrets are the names that settings have for secrets.
func secrets(names ...string) func(*core.StackSettings) {
	return func(s *core.StackSettings) { s.Secrets = names }
}

// ledgerAt is the ledger in the directory, or at the address, v.
func ledgerAt(t *testing.T, v string) *core.Ledger {
	t.Helper()
	if strings.Contains(v, "://") {
		return openAt(t, v)
	}
	return core.Open(v)
}

// stackIn is a new directory whose ledger has settings of stack, and nothing else.
func stackIn(t *testing.T, stack string, change ...func(*core.StackSettings)) string {
	t.Helper()
	dir := t.TempDir()
	recordSettings(t, core.Open(dir), stack, change...)
	return dir
}

// nextIn is the hand-written proposal draft of stack, as the next one of the
// ledger at v. That gets settings if it has none.
func nextIn(t *testing.T, v, stack, draft string) string {
	t.Helper()
	withSettings(t, v, stack)
	head, err := ledgerAt(t, v).Head()
	if err != nil || !strings.Contains(draft, `"parent": ""`) {
		t.Fatalf("%v, in\n%s", err, draft)
	}
	return strings.Replace(draft, `"parent": ""`, parentIn(t, openAt(t, v), head), 1)
}

// alsoIn puts a widget of another stack in the ledger of the stack in root,
// approved and applied. No command of ubx does that. It returns its address.
func alsoIn(t *testing.T, root, stack, name string) string {
	t.Helper()
	entry := strings.NewReplacer("PARENT", ledgerHead(t, root), "billing", stack, "invoice", name).Replace(billingEntry)
	writeHandWrittenEntry(t, root, entry, "2026-08-01T09:06:00Z", name)
	return stack + ".fake_widget." + name
}

// openAt opens the ledger that --ledger v names.
func openAt(t *testing.T, v string) *core.Ledger {
	t.Helper()
	l, closeLedger, err := placeFor(t, v).open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeLedger() })
	return l
}

// intentOfDestroy is a file that asks for the destroy of address.
func intentOfDestroy(t *testing.T, address string) string {
	t.Helper()
	stack, _, _ := strings.Cut(address, ".")
	return jsonFile(t, obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": stack, "intent": obj{"summary": "destroy it"}, "destroys": []string{address}})
}

// inCall is st with the settings that its ledger has now.
func inCall(t *testing.T, st *servedStack) *stackInCall {
	t.Helper()
	ledger, closeLedger, err := st.openLedger(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer closeLedger()
	in, err := st.inCall(ledger)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// connectServed connects a client to a server over an already-loaded
// served set, with the approval page started as `ubx mcp` starts it.
func connectServed(t *testing.T, served *servedStacks) *mcp.ClientSession {
	t.Helper()
	page, err := approval.NewLoopback("127.0.0.1:0", pendingLookup(served), servedPlanConsumed(served), servedPlanDeclined(served))
	if err != nil {
		t.Fatalf("approval page: %v", err)
	}
	t.Cleanup(func() { page.Close() })
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := newMCPServer(served, page).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// writeConfig writes the file that `ubx sdk gen` reads, in dir.
func writeConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".ubx", "config"), content)
}

// errText renders an error for assertion, or "" for nil. runUbx's root
// command sets SilenceErrors, so a refusal never reaches the output
// buffer -- a test that only searched stdout would pass on any error at
// all, including the one it was written to rule out.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// saidOn runs ubx, and gives what it wrote on each of the two.
func saidOn(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ensureFakeProviderStateDir(t)
	var out, errs bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&errs)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errs.String(), err
}
