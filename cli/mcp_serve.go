package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
	"github.com/ubiquex/ubiquex/provider"
)

// servedStack is one stack in the served set: a --serve root, or the
// working directory without --serve (UBI-295, UBI-302).
//
// Every tool sees only these
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md).
// An agent addresses a stack by name and never by path: no tool takes a
// ledger_dir, a $cross may read only a served stack, from that stack's own
// ledger (servedStacks.ledgerScope, applied by plan), and a pending plan whose
// cross-stack pin names any other stack or ledger is refused without that
// ledger being opened (checkPendingPlan, used by the approval page and why). So
// an agent cannot point the server at a stack nobody configured it to
// serve. The one stated exception is known_dependents in a served
// stack's own settings, opened only to refuse a destroy that would
// orphan a dependant (knownDependentsFor). Widening any of this later is
// painless; narrowing it would break whatever had come to rely on it.
type servedStack struct {
	Name string
	Root string

	// file is the config file as it was when the server started. It says where
	// the ledger is for as long as that runs, and all the rest if the ledger has
	// no settings. What a call goes by is inCall's to say.
	file *ResolvedConfig

	// set is the served set st belongs to: what a $cross from st, or a
	// pin in one of st's pending plans, may read (servedStacks.ledgerScope).
	set *servedStacks

	// waits is the calls of apply that wait for an answer. The plans
	// themselves are in set.parts.Plans (mcp_plans.go). keeping is held while
	// one is added, so that the limits hold.
	waits   planWaits
	keeping sync.Mutex

	applies applies

	schemaMu  sync.Mutex
	schemas   []stackSchema
	schemasOf *Config // whose providers they are

	// Of a new stack (mcp_new_stack.go): bare is that its root had no .ubx/ when
	// the server started, so that no config file is its own, gotName that a plan
	// gave it its name, and begun that it isn't new any more.
	bare, gotName bool
	begun         atomic.Bool
}

// servedStacks is what the server serves: the same roots for as long as it runs,
// by the names of their stacks.
type servedStacks struct {
	// mu is for byName and unnamed, which change once, when a new stack gets its
	// name. naming is held while a plan that gives one is kept, before mu.
	mu      sync.Mutex
	naming  sync.Mutex
	byName  map[string]*servedStack
	unnamed *unnamedRoot // nil if every root has a name

	parts serverParts

	// stopping is closed when the client has gone or the server is told to
	// stop (serveMCP). It is nil, and so never closed, where nobody would
	// close it.
	stopping chan struct{}

	// startTimer is time.NewTimer for how long a call of apply waits
	// (callWait). Tests set it, so that none has to wait that long.
	startTimer func(time.Duration) (expired <-chan time.Time, stop func() bool)

	// clock measures the applies. It is nil, for the real one, but in tests.
	clock executor.Clock

	// askVersionsFor is how long plan waits for what versions there are of a
	// provider.
	askVersionsFor time.Duration
}

func newServedStacks(parts serverParts) *servedStacks {
	return &servedStacks{byName: map[string]*servedStack{}, parts: parts, startTimer: startTimer, askVersionsFor: askVersionsFor}
}

// servedRoots is where the served set comes from (UBI-302, decided
// 2026-11-15; ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md).
// With --serve it is exactly the roots named. Without it, it is the
// server's own working directory, and only if that directory itself holds
// .ubx/: there is no walk upward, because a server that quietly serves
// some parent directory is serving a stack nobody named. Anywhere else the
// server does not start, so there is no mode in which it serves nothing.
func servedRoots(serve []string) ([]string, error) {
	if len(serve) > 0 {
		return serve, nil
	}
	cwd, err := configSearchStartDir()
	if err != nil {
		return nil, fmt.Errorf("resolve the server's own working directory: %w", err)
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	if info, err := os.Stat(filepath.Join(cwd, ".ubx")); err == nil && info.IsDir() {
		return []string{cwd}, nil
	}
	return nil, fmt.Errorf("ubx mcp was started in %s, which is not a ubx root. A ubx root is a stack's directory: "+
		"it holds .ubx/, as `ubx init` writes it, and its ledger has the stack's settings or its .ubx/config sets stack = \"<name>\". "+
		"Start the server in a stack's root, or name each stack it may serve with --serve <stack-root>, once per stack. "+
		"To start a new stack here, name this directory: ubx mcp --serve %s", cwd, cwd)
}

// loadServedSet is the served set the server starts with: servedRoots,
// each loaded by loadServedStacks. It never returns an empty set.
func loadServedSet(serve []string, parts serverParts, warnOut io.Writer) (*servedStacks, error) {
	roots, err := servedRoots(serve)
	if err != nil {
		return nil, err
	}
	return loadServedStacks(roots, parts, warnOut)
}

// loadServedStacks resolves each served root. Its stack has its name from the
// settings in the ledger, or else from .ubx/config, or else from what the ledger
// has, since that name is the only handle an agent gets. A root whose ledger has
// nothing in it is a new stack. It has the name that --serve gives it, and one
// can be without until it is planned (mcp_new_stack.go). Two roots naming the same
// stack are refused rather than one silently shadowing the other, and so is any
// ledger that holds more than its one stack (checkServedLedgers).
func loadServedStacks(roots []string, parts serverParts, warnOut io.Writer) (*servedStacks, error) {
	out := newServedStacks(parts)
	for _, r := range roots {
		given, dir := serveArg(r)
		root, bare, err := resolveStackRoot(dir)
		if err != nil {
			return nil, fmt.Errorf("--serve %s: %w", r, err)
		}
		file, err := loadConfigResolvedFromDir(root, warnOut)
		if err != nil {
			return nil, fmt.Errorf("--serve %s: %w", r, err)
		}
		name, err := nameFromLedger(context.Background(), root, file.Config, parts)
		local := parts.Ledger == nil && !file.Config.Ledger.remote()
		if given != "" && name != "" && given != name {
			return nil, fmt.Errorf("--serve %s: the stack at %s is called %q, and not %q. A stack keeps its name, so leave the name out, or name the directory that you mean", r, root, name, given)
		}
		if name == "" && err == nil && local { // the ledger has nothing in it
			if err := checkNewRoot(root); err != nil {
				return nil, fmt.Errorf("--serve %s: %w", r, err)
			}
			if given == "" {
				if out.unnamed != nil {
					return nil, fmt.Errorf("--serve: %s and %s are both new stacks, and nothing says which is which. Give them their names: --serve <name>=%s --serve <name>=%s", out.unnamed.root, root, out.unnamed.root, root)
				}
				out.unnamed = &unnamedRoot{root: root, file: file}
				continue
			}
			if err := checkNewStackName(given); err != nil {
				return nil, fmt.Errorf("--serve %s: %w", r, err)
			}
			name = given
		}
		switch {
		case name == "" && err != nil:
			return nil, fmt.Errorf("stack root %s: its .ubx/config names no stack, and its ledger could not be asked for the name: %w", root, err)
		case name == "" && file.Config.Ledger.remote():
			return nil, fmt.Errorf("stack root %s: its .ubx/config names no stack. Set `stack = \"<name>\"` there: a ledger in a remote store can't be opened without the name", root)
		case name == "":
			return nil, fmt.Errorf("stack root %s: its .ubx/config names no stack. Set `stack = \"<name>\"` there: an agent addresses a served stack by that name and never by path", root)
		}
		if prev, ok := out.byName[name]; ok {
			return nil, fmt.Errorf("--serve: stack %q is named by both %s and %s", name, prev.Root, root)
		}
		out.byName[name] = &servedStack{Name: name, Root: root, file: file, set: out, bare: bare}
	}
	if err := out.checkServedLedgers(context.Background(), warnOut); err != nil {
		return nil, fmt.Errorf("--serve: %w", err)
	}
	return out, nil
}

// names returns the served stack names, sorted.
func (s *servedStacks) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.byName))
	for n := range s.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// errNothingServed is what every served-stack tool says on a server
// started without --serve. stacks says it too, rather than listing
// nothing: an empty list reads as a server that is configured and holds
// no stacks, and the agent cannot tell the two apart (UBI-322).
var errNothingServed = errors.New("this server serves no stacks. It has to be started with `ubx mcp --serve <directory>`, once per stack; ask the person who configured it to add one")

// named returns the served stack that has the name, or nil.
func (s *servedStacks) named(name string) *servedStack {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byName[name]
}

// Allow is the served set's half of resolver.LedgerScope: a neighbour
// stack may be read only if it is served, and only from its own ledger
// (ADR 0010). The scope is the stack, not the directory. The refusal names
// the served stacks and what the person running the server does to allow
// the read: serve that stack too. There is no second list of permitted
// targets. It is written from the names alone, before any ledger is
// opened, so it cannot say what an unserved stack holds.
func (s servedScope) Allow(stack, ref string) error {
	names := strings.Join(s.names(), ", ")
	if st := s.named(stack); st != nil {
		if st.ownsLedger(ref) {
			return nil
		}
		own := "its own ledger"
		if address, err := st.ledgerAddress(); err == nil {
			own = "its own ledger, ledger_dir " + address
		}
		return fmt.Errorf("that is not stack %s's ledger. Served stacks: %s. A served stack is read only from %s", stack, names, own)
	}
	// ref is offered as the root to serve only when it is not one
	// already: serving it again would not serve this stack.
	root := "<its stack root>"
	if !strings.Contains(ref, "://") && !s.servesRoot(ref) {
		root, _ = filepath.Abs(ref)
	}
	return fmt.Errorf("%q is not a stack this server serves. Served stacks: %s. To reference it, the person running the server has to serve it too, by adding --serve %s where this server is started", stack, names, root)
}

// servesRoot reports whether dir is a served stack's root.
func (s *servedStacks) servesRoot(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unnamed != nil && realPath(s.unnamed.root) == realPath(dir) {
		return true
	}
	for _, st := range s.byName {
		if realPath(st.Root) == realPath(dir) {
			return true
		}
	}
	return false
}

// ledgerAddress is the address of st's ledger as an agent gets it and as
// a $cross takes it for ledger_dir: the root of a git-local stack, or the
// stack's own address in its remote store, without any credentials
// (UBI-336).
func (st *servedStack) ledgerAddress() (string, error) {
	if !st.remoteStore() {
		return st.Root, nil
	}
	addr, err := ledgerstore.WithoutCredentials(st.file.Config.Ledger.Store)
	if err != nil {
		return "", err
	}
	return ledgerstore.WithStack(addr, st.Name)
}

// ownsLedger reports whether ref, a ledger address as core.OpenRef takes
// it, is st's own ledger: for a git-local stack the same files, for a
// remote one the same store and prefix, once opened, with or without the
// credentials st's config has in the address (ledgerAddress).
func (st *servedStack) ownsLedger(ref string) bool {
	if strings.Contains(ref, "://") {
		if !st.remoteStore() {
			return false
		}
		want, err := ledgerstore.CanonicalAddress(ref)
		if err != nil {
			return false
		}
		addr, err := ledgerstore.WithStack(st.file.Config.Ledger.Store, st.Name)
		if err != nil {
			return false
		}
		if got, err := ledgerstore.CanonicalAddress(addr); err == nil && got == want {
			return true
		}
		addr, err = st.ledgerAddress()
		if err != nil {
			return false
		}
		got, err := ledgerstore.CanonicalAddress(addr)
		return err == nil && got == want
	}
	return !st.remoteStore() && sameGitLedger(st.Root, ref)
}

// sameGitLedger reports whether two directories hold one git-local
// ledger: they are the same directory, or both the entries (ledger/) and
// the head (.ubx/ledger.lock) are the same files, which is how two stack
// roots come to share a ledger. Symlinks are resolved.
func sameGitLedger(a, b string) bool {
	if realPath(a) == realPath(b) {
		return true
	}
	for _, part := range []string{"ledger", filepath.Join(".ubx", "ledger.lock")} {
		if realPath(filepath.Join(a, part)) != realPath(filepath.Join(b, part)) {
			return false
		}
	}
	return true
}

// remoteStore reports whether st's ledger lives in a remote store rather
// than in its root, the same test openLedgerForStack makes.
func (st *servedStack) remoteStore() bool { return st.file.Config.Ledger.remote() }

// realPath is p absolute, cleaned and with symlinks resolved where it
// exists, so two spellings of one directory compare equal.
func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// ownProposals is the proposals in ps that are stack's own, in order. A
// git-local ledger's address lookup also finds another stack's proposal
// that only read the resource through a $cross (UBI-333).
func ownProposals(ps []*core.Proposal, stack string) []*core.Proposal {
	var own []*core.Proposal
	for _, p := range ps {
		if p.Stack == stack {
			own = append(own, p)
		}
	}
	return own
}

// readStackProposal reads a proposal an MCP call or the approval page
// names by id, if it is stack's. One git-local ledger can hold several
// stacks' proposals, and an id is a name like any other: it resolves
// among the named stack's proposals or is refused (ADR 0010's 2026-12-24
// amendment, UBI-332). An id that is another stack's gets the error of
// one that is nobody's, word for word, so it does not say which it was.
// An entry altered after it was written keeps core.ErrLedgerEntryAltered,
// whoever's it was: its stack field is as untrusted as the rest of it.
//
// core.Ledger.Read itself stays unscoped: the CLI, where a person names
// the ledger, reads any proposal in it.
func readStackProposal(ledger *core.Ledger, stack, id string) (*core.Proposal, error) {
	p, err := ledger.Read(id)
	if err != nil && !errors.Is(err, core.ErrProposalNotFound) {
		return nil, err
	}
	if err != nil || p.Stack != stack {
		return nil, fmt.Errorf("stack %s has no proposal %s: %w", stack, id, core.ErrProposalNotFound)
	}
	return p, nil
}

// secrets are the ones that the stack declares, for one use of its providers.
func (st *stackInCall) secrets() *stackSecrets {
	return newStackSecrets(st.Cfg, st.set.parts.Secrets)
}

// providerSelection is the single-provider selection st's config makes,
// exactly what applyProviderDefaults would fill in for a CLI verb given
// no flags.
func (st *stackInCall) providerSelection() (path, source, version string) {
	switch {
	case st.Cfg.Provider.Path != "":
		return st.Cfg.Provider.Path, "", ""
	case st.Cfg.Provider.Source != "":
		return "", st.Cfg.Provider.Source, st.Cfg.Provider.Version
	}
	return "", "", ""
}

// providers is st's part of core.Ledger.VerifyPlan.
func (st *stackInCall) providers() core.StackProviders {
	path, source, version := st.providerSelection()
	return stackProviders(st.Cfg, path, source, version)
}

// providerSchemas fetches every declared provider's schema and keeps it for as
// long as the stack has these providers: launching a provider per call is the
// slowest thing these tools do, and the schema of one version does not change.
// No provider is kept. Each is stopped before the call that started it ends.
func (st *stackInCall) providerSchemas(ctx context.Context) ([]stackSchema, error) {
	if !st.Cfg.recorded && !namesProvider(st.Cfg) {
		return nil, fmt.Errorf("stack %s has no provider: its ledger has no settings, and no config file names one. Call plan with settings first, and have the human approve it: %s", st.Name, settingsInputShape)
	}
	st.schemaMu.Lock()
	defer st.schemaMu.Unlock()
	if st.schemas != nil && sameProviders(st.schemasOf, st.Cfg) {
		return st.schemas, nil
	}
	path, source, version := st.providerSelection()
	loaded, err := loadStackSchemas(ctx, st.Cfg, st.secrets(), path, source, version)
	if err != nil {
		return nil, fmt.Errorf("stack %s: load provider schema: %w", st.Name, err)
	}
	st.schemas, st.schemasOf = loaded, st.Cfg
	return loaded, nil
}

// --- stacks ---

type stacksToolInput struct {
	IncludeDestroyed bool `json:"include_destroyed,omitempty" jsonschema:"also list, in each stack's destroyed, every address that has been destroyed and not recreated since, with the id of the proposal that destroyed it. Off by default"`
}

type stacksJSON struct {
	Format int              `json:"format"`
	Stacks []stackEntryJSON `json:"stacks"`
}

type stackEntryJSON struct {
	Name      string   `json:"name"`
	Root      string   `json:"root"`
	Ledger    string   `json:"ledger"` // what a $cross takes as ledger_dir (ledgerAddress)
	Head      string   `json:"head"`
	Resources []string `json:"resources"`
	// Destroyed is present, even when empty, exactly when the call asked
	// for it.
	Destroyed []destroyedJSON `json:"destroyed,omitzero"`
	// New is that the ledger has nothing in it, and Next what comes first then.
	// Name is empty if nobody has given one.
	New  bool   `json:"new,omitempty"`
	Next string `json:"next,omitempty"`
}

type destroyedJSON struct {
	Address     string `json:"address"`
	DestroyedBy string `json:"destroyed_by"` // the proposal's id, as why takes it
}

// crossExample is how an agent is told to write a $cross, in stacks and in plan.
// TestMCPStacks_CrossExamplePlans fills it in from what the tools return
// and plans it, so it cannot drift from what core/resolver/refs.go takes.
const crossExample = resolver.CrossForm

const stacksToolDescription = "List the stacks this server serves, with each one's current ledger head and the address of every live resource " +
	"(<stack>.<type>.<name>): one an applied change created or an adoption recorded, and that has not been destroyed since. A data source is not listed. " +
	"These are the only stacks any tool here accepts; refer to a stack by the name given here, since no tool takes a path. " +
	"With include_destroyed, each stack also lists the addresses that are gone and the proposal that destroyed each, which why explains; a destroy that has not been applied does not count. " +
	"To use a value from another served stack in a plan, write this in place of the value in a resource's config: " + crossExample + ". " +
	"<ledger> is that stack's ledger as given here, the rest of \"to\" is one of its live addresses, and state on that address shows its attributes. " +
	"ledger is the stack's root, or its address in a remote store, and either is read the same way from any stack here. It never contains credentials: any in the configured address are left out. " +
	"A $cross in a plan may read only these stacks, each from its own ledger, and a pending plan whose cross-stack pin names any other stack or ledger cannot be approved. " +
	"The one exception: a destroy also reads the ledgers this stack's own settings list as known_dependents, only to refuse a destroy that would orphan something there. " +
	"A stack is served only from a ledger that holds that stack and no other. If a stack's ledger comes to hold another stack's proposals, every call that opens it is refused, " +
	"and so is a $cross or pin that reads it; no tool can change that, so tell the person who runs this server. " +
	"A stack with new set to true has nothing in its ledger yet, and next says how it begins: plan with settings comes first, and until a human has approved that every other tool refuses it in the same words. " +
	"Its name is empty if nobody has said one: the stack in that plan names it, for good once it is approved. Nothing is written to its root before that. " +
	"Call this first: a modify or destroy in plan has to name an address that exists."

func registerStacksTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "stacks",
		Description: stacksToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in stacksToolInput) (*mcp.CallToolResult, any, error) {
		root, called, err := served.newRoot(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := stacksJSON{Format: jsonFormatVersion, Stacks: []stackEntryJSON{}}
		if root != "" {
			says, err := newStackSays(ctx, "", root, called)
			if err != nil {
				return nil, nil, err
			}
			out.Stacks = append(out.Stacks, stackEntryJSON{Root: root, Ledger: root, Resources: []string{}, New: true, Next: says})
		}
		names := served.names()
		if len(names) == 0 && root == "" {
			return nil, nil, errNothingServed
		}
		for _, name := range names {
			st := served.named(name)
			ledger, closeLedger, err := st.openLedgerToFold(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("stack %s: %w", name, err)
			}
			entry, err := stackEntry(ledger, st, in.IncludeDestroyed)
			closeLedger()
			if err != nil {
				return nil, nil, fmt.Errorf("stack %s: %w", name, err)
			}
			if says := st.saysNew(ctx); says != nil {
				entry.New, entry.Next = true, says.Error()
			}
			out.Stacks = append(out.Stacks, *entry)
		}
		return nil, out, nil
	})
}

// stackEntry folds st's ledger as of the head it reports, so the head and
// both lists describe one moment. AddressesAt lists what Fleet does, which
// is what state and scan list, and FoldState finds each one (UBI-336).
func stackEntry(ledger *core.Ledger, st *servedStack, includeDestroyed bool) (*stackEntryJSON, error) {
	address, err := st.ledgerAddress()
	if err != nil {
		return nil, err
	}
	head, err := ledger.Head()
	if err != nil {
		return nil, err
	}
	addresses, err := ledger.AddressesAt(head, st.Name, includeDestroyed)
	if err != nil {
		return nil, err
	}
	entry := &stackEntryJSON{Name: st.Name, Root: st.Root, Ledger: address, Head: head, Resources: []string{}}
	if includeDestroyed {
		entry.Destroyed = []destroyedJSON{}
	}
	for _, a := range addresses {
		if a.Tombstoned {
			entry.Destroyed = append(entry.Destroyed, destroyedJSON{Address: a.Address.String(), DestroyedBy: a.TombstonedBy})
		} else {
			entry.Resources = append(entry.Resources, a.Address.String())
		}
	}
	return entry, nil
}

// --- state ---

type stateToolInput struct {
	Stack   string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Address string `json:"address,omitempty" jsonschema:"optional: one resource address (<stack>.<type>.<name>) to return the full recorded state of, every attribute and its current value. Omit to list the stack's resources without their values"`
}

// stateJSON is statusJSON, and when an address is asked for, the folded state
// of that resource and the provider the ledger recorded for it.
type stateJSON struct {
	statusJSON
	Address  string            `json:"address,omitempty"`
	Provider *core.ProviderRef `json:"provider,omitempty"`
	State    json.RawMessage   `json:"state,omitempty"`
	// Settings are the stack's, unless an address is asked for or the ledger has
	// none.
	Settings *settingsJSON `json:"settings,omitempty"`
}

func registerStateTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "state",
		Description: "Report what a served stack holds now, from its ledger: every live resource, with the last proposal that took effect on it (kind and proposal_id) and when that one was approved (accepted_at). " +
			"One that was approved and not applied, or whose apply failed or was refused, changed nothing, so it is not the one named here; history lists it. " +
			"Without an address it also shows settings, which is what the stack is: its providers with their versions and configs, the names of its secrets and never a value, its known dependents and its Kubernetes audit log, as plan takes them. proposal_id there is the proposal that made them. A stack that has them in a config file still has none here. " +
			"Pass address to also get that one resource's full recorded state (every attribute's current value), which is what a modify " +
			"in plan has to be written against, and provider, the source and version of the provider that the ledger recorded with the last change approved for that resource. " +
			"One of ubx's own has the name that the stack gives it as its source, and schema says where its schema is from. An empty version means that an older ubx did not record it. " +
			"It can be another version than the one in the stack's settings now, which is what schema answers from. An adopted resource has none until a change to it is approved, and one made with a provider that a config file names by path has none at all. summary.proposals_total counts every proposal the stack has recorded, so a stack with no live " +
			"resources can still have a history: if it has proposals and no resources, call history to see what happened. Reads the ledger only; it never contacts a provider, so it cannot say whether live " +
			"infrastructure still matches. For that, call scan. The state is what ubx last recorded. An attribute that the provider does not return is there as ubx sent it, and nothing has checked it since. " +
			"A sensitive value is returned as a fingerprint. That includes one an older ubx recorded in the clear, once a scan or plan of this stack has found it; until then it is returned as stored. " +
			"{\"$unsettled\": ...} in the place of a value means that the ledger does not say what is there, because an older ubx took a key with a dot in it for two. The path and the proposal are in it. scan shows what is there.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in stateToolInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(ctx, in.Stack)
		if err != nil {
			return nil, nil, err
		}
		status, settings, err := computeStatusJSON(ctx, st)
		if err != nil {
			return nil, nil, err
		}
		out := stateJSON{statusJSON: *status}
		if in.Address == "" {
			out.Settings = settings
			return nil, out, nil
		}
		addr, ok := core.ParseAddress(in.Address)
		if !ok {
			return nil, nil, fmt.Errorf("address %q is not of the form <stack>.<type>.<name>", in.Address)
		}
		if addr.Stack != st.Name {
			return nil, nil, fmt.Errorf("address %s belongs to stack %q, not %q", in.Address, addr.Stack, st.Name)
		}
		ledger, closeLedger, err := st.openLedgerToFold(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer closeLedger()
		folded, found, err := ledger.FoldState(addr)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			return nil, nil, fmt.Errorf("stack %s holds no live resource at %s. Call stacks to see the addresses it does hold", st.Name, in.Address)
		}
		fleet, err := ledger.Fleet(st.Name)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range fleet {
			if e.Address == addr {
				if p := e.Provider; p != nil && *p != (core.ProviderRef{}) {
					out.Provider = p
				}
			}
		}
		out.Address = addr.String()
		out.State = folded
		return nil, out, nil
	})
}

// --- schema ---

type schemaToolInput struct {
	Stack    string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Type     string `json:"type,omitempty" jsonschema:"optional: one resource type (e.g. fake_widget). Omit to list every resource type the stack's providers offer"`
	Provider string `json:"provider,omitempty" jsonschema:"optional: which declared provider (its source, as listed) to look the type up in, needed only when two of the stack's providers both offer the type"`
}

type schemaListJSON struct {
	Format    int                  `json:"format"`
	Stack     string               `json:"stack"`
	Providers []schemaProviderJSON `json:"providers"`
	// Secrets are the names a {"$secret": {"name": ...}} can have. Where
	// their values come from is not in any tool's answer.
	Secrets []string `json:"secrets"`
}

type schemaProviderJSON struct {
	Source          string   `json:"source"`
	Version         string   `json:"version,omitempty"`
	ResourceTypes   []string `json:"resource_types"`
	DataSourceTypes []string `json:"data_source_types"`
}

type schemaTypeJSON struct {
	Format   int             `json:"format"`
	Stack    string          `json:"stack"`
	Provider string          `json:"provider"`
	Type     string          `json:"type"`
	Block    schemaBlockJSON `json:"block"`
	Secrets  []string        `json:"secrets"` // as in schemaListJSON
}

type schemaBlockJSON struct {
	Attributes []schemaAttrJSON   `json:"attributes"`
	Blocks     []schemaNestedJSON `json:"blocks,omitempty"`
}

type schemaAttrJSON struct {
	Name      string          `json:"name"`
	Type      json.RawMessage `json:"type,omitempty"`
	Required  bool            `json:"required,omitempty"`
	Optional  bool            `json:"optional,omitempty"`
	Computed  bool            `json:"computed,omitempty"`
	Sensitive bool            `json:"sensitive,omitempty"`
	// SensitiveParts are the parts of a value that are sensitive when all of
	// it is not and type has no room to say so, by their paths in it.
	SensitiveParts []string         `json:"sensitive_parts,omitempty"`
	Description    string           `json:"description,omitempty"`
	Nested         []schemaAttrJSON `json:"nested,omitempty"`
}

type schemaNestedJSON struct {
	Name     string          `json:"name"`
	Nesting  string          `json:"nesting"`
	MaxItems int64           `json:"max_items,omitempty"`
	Block    schemaBlockJSON `json:"block"`
}

func registerSchemaTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "schema",
		Description: "Describe what a served stack's providers accept, for the providers and versions in the stack's settings now: settings that a human approves count from the next call on. With no type: every resource and data source type, per provider. " +
			"With type: that resource type's attributes, each marked required, optional, computed (the provider may set it) and sensitive, " +
			"with nested blocks. sensitive_parts lists the parts of a value that are sensitive when all of it is not, by their paths in it. " +
			"A sensitive attribute, or part, is never given its value in a plan. Write exactly {\"$secret\": {\"name\": \"<name>\"}} in its place, " +
			"or as an element of it if it is a map or a list, with a name from secrets, which lists what this stack's settings declare. " +
			"Where a value comes from is not shown here, and the value is a person's to set. To have another name, or another provider, propose it with plan and settings. Read this before writing a plan, so " +
			"the config you propose matches what the provider takes.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in schemaToolInput) (*mcp.CallToolResult, any, error) {
		served, err := served.get(ctx, in.Stack)
		if err != nil {
			return nil, nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		ledger, closeLedger, err := served.openLedgerToFold(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer closeLedger()
		st, err := served.inCall(ledger)
		if err != nil {
			return nil, nil, err
		}
		loaded, err := st.providerSchemas(ctx)
		if err != nil {
			return nil, nil, err
		}

		if in.Type == "" {
			out := schemaListJSON{Format: jsonFormatVersion, Stack: st.Name, Providers: []schemaProviderJSON{}, Secrets: secretNames(st.Cfg)}
			for _, l := range loaded {
				out.Providers = append(out.Providers, schemaProviderJSON{
					Source:          l.Source,
					Version:         l.Version,
					ResourceTypes:   sortedSchemaKeys(l.Schemas.Resources),
					DataSourceTypes: sortedSchemaKeys(l.Schemas.DataSources),
				})
			}
			return nil, out, nil
		}

		var matches []stackSchema
		for _, l := range loaded {
			if in.Provider != "" && l.Source != in.Provider {
				continue
			}
			if _, ok := l.Schemas.Resources[in.Type]; ok {
				matches = append(matches, l)
			}
		}
		switch len(matches) {
		case 0:
			if in.Provider != "" {
				return nil, nil, fmt.Errorf("provider %q of stack %s offers no resource type %q. Call schema without type to list what it offers", in.Provider, st.Name, in.Type)
			}
			return nil, nil, fmt.Errorf("no provider of stack %s offers a resource type %q. Call schema without type to list what they offer", st.Name, in.Type)
		case 1:
		default:
			sources := make([]string, len(matches))
			for i, m := range matches {
				sources[i] = m.Source
			}
			return nil, nil, fmt.Errorf("resource type %q is offered by more than one provider of stack %s (%s). Pass provider to choose", in.Type, st.Name, strings.Join(sources, ", "))
		}
		m := matches[0]
		block := m.Schemas.Resources[in.Type].Block
		return nil, schemaTypeJSON{
			Format:   jsonFormatVersion,
			Stack:    st.Name,
			Provider: m.Source,
			Type:     in.Type,
			Block:    schemaBlockToJSON(provider.SensitivityOf(m.Source, in.Type, block), block),
			Secrets:  secretNames(st.Cfg),
		}, nil
	})
}

func sortedSchemaKeys(m map[string]*provider.Schema) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func schemaBlockToJSON(sensitive provider.Sensitivity, b provider.Block) schemaBlockJSON {
	out := schemaBlockJSON{Attributes: schemaAttrsToJSON(sensitive, b.Attributes)}
	for _, nb := range b.NestedBlocks {
		inBlock, _, _ := sensitive.In(nb.TypeName)
		out.Blocks = append(out.Blocks, schemaNestedJSON{
			Name:     nb.TypeName,
			Nesting:  nestingName(nb.Nesting),
			MaxItems: nb.MaxItems,
			Block:    schemaBlockToJSON(inBlock, nb.Block),
		})
	}
	return out
}

func schemaAttrsToJSON(sensitive provider.Sensitivity, attrs []provider.Attribute) []schemaAttrJSON {
	out := make([]schemaAttrJSON, 0, len(attrs))
	for _, a := range attrs {
		inAttr, whole, parts := sensitive.In(a.Name)
		out = append(out, schemaAttrJSON{
			Name:        a.Name,
			Type:        a.Type,
			Required:    a.Required,
			Optional:    a.Optional,
			Computed:    a.Computed,
			Sensitive:   whole,
			Description: a.Description,
			Nested:      schemaAttrsToJSON(inAttr, a.NestedAttributes),

			SensitiveParts: parts,
		})
	}
	return out
}

// nestingName is a nested block's nesting mode in the words Terraform's
// own schema documentation uses for it.
func nestingName(m provider.NestingMode) string {
	switch m {
	case provider.NestingSingle:
		return "single"
	case provider.NestingList:
		return "list"
	case provider.NestingSet:
		return "set"
	case provider.NestingMap:
		return "map"
	case provider.NestingGroup:
		return "group"
	}
	return "invalid"
}

// serveWith loads the served set for a server with these parts, and has it make
// its approval channel. serveMCP takes both.
func serveWith(serve []string, parts serverParts, warnOut io.Writer) (*servedStacks, approval.Channel, error) {
	served, err := loadServedSet(serve, parts, warnOut)
	if err != nil {
		return nil, nil, err
	}
	channel, err := parts.Approval(pendingLookup(served), servedPlanConsumed(served), servedPlanDeclined(served))
	if err != nil {
		return nil, nil, err
	}
	return served, channel, nil
}

// startServing is everything `ubx mcp` does before the MCP handshake: it
// loads the served set and starts the approval page. The page always
// starts, since the served set is never empty.
func startServing(serve []string, approvalListen string, errOut io.Writer) (*servedStacks, *approval.Loopback, error) {
	var page *approval.Loopback
	parts := ubxParts()
	parts.Approval = func(lookup approval.Lookup, accepted approval.Accepted, decline approval.Decline) (_ approval.Channel, err error) {
		page, err = approval.NewLoopback(approvalListen, lookup, accepted, decline)
		return page, err
	}
	served, _, err := serveWith(serve, parts, errOut)
	if err != nil {
		return nil, nil, err
	}
	serving := served.names()
	if served.unnamed != nil {
		serving = append(serving, "a new stack at "+served.unnamed.root+", which has no name yet")
	}
	fmt.Fprintf(errOut, "ubx mcp: approval page at %s, serving %s\n", page.URL(), strings.Join(serving, ", "))
	return served, page, nil
}
