package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// ledgerVariable says where the ledger is for a command that has no --ledger.
const ledgerVariable = "UBX_LEDGER"

// ledgerPlace is where the ledger of one stack is: in a directory, or at an
// address in a remote store, which is the whole one of that stack.
type ledgerPlace struct {
	dir     string // empty for a remote one
	address string // with any login that it was given with
}

// placeOf is the place that a person wrote as v. A leading ~ is the home
// directory: an MCP client has no shell to say so, nor has --ledger=~/x.
func placeOf(v string) (ledgerPlace, error) {
	if strings.Contains(v, "://") {
		if _, err := core.WithoutCredentials(v); err != nil {
			return ledgerPlace{}, err // it doesn't quote v, which can have a login
		}
		return ledgerPlace{address: v}, nil
	}
	if loginWithoutScheme.MatchString(v) {
		if _, err := os.Stat(v); err != nil {
			return ledgerPlace{}, errNotAnAddress
		}
	}
	dir, err := expandTilde(v)
	if err != nil {
		return ledgerPlace{}, err
	}
	return ledgerPlace{dir: filepath.Clean(dir)}, nil
}

// loginWithoutScheme is an address with a login that is not written as one. As a
// directory that isn't there it would be named in the error, login and all.
var loginWithoutScheme = regexp.MustCompile(`^[^/]*:[^/]*@`)

var errNotAnAddress = errors.New("it is neither a directory nor a valid store URI. One of those has :// after the kind of the store, as in s3://bucket/path/. It is not repeated here, because it seems to have a login")

func (at ledgerPlace) remote() bool { return at.address != "" }

// String is at as it can be shown and recorded: without a login.
func (at ledgerPlace) String() string {
	if at.remote() {
		return core.StoreName(at.address)
	}
	return at.dir
}

// arg is at as an argument in a command that ubx prints for somebody to run. An
// address with a query has a & in it.
func (at ledgerPlace) arg() string { return shellWord(at.String()) }

// shellWord is s as one word for a shell.
func shellWord(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-:@%+,=", r))
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// openRemoteLedgerStore is ledgerstore.Open but in tests, which have a store in
// memory that outlives one command.
var openRemoteLedgerStore = ledgerstore.Open

// open opens the ledger at at. The function it returns closes it.
func (at ledgerPlace) open(ctx context.Context) (*core.Ledger, func() error, error) {
	if !at.remote() {
		return core.Open(at.dir), func() error { return nil }, nil
	}
	store, closeStore, err := openRemoteLedgerStore(ctx, at.address)
	if err != nil {
		return nil, nil, fmt.Errorf("ledger store: open %s: %w", at, err)
	}
	return core.OpenStoreAt(store, at.address), closeStore, nil
}

// file is the config file of the ledger at at. A remote one has none.
func (at ledgerPlace) file(warnOut io.Writer) (*ResolvedConfig, error) {
	if at.remote() {
		return &ResolvedConfig{Config: &Config{}}, nil
	}
	return loadConfigResolvedFromDir(at.dir, warnOut)
}

const ledgerFlagUsage = "the stack's ledger: a directory, or the address of a remote store, as the stacks tool of ubx mcp returns it. " +
	"Without it, what " + ledgerVariable + " says, or else the working directory, if that has a ledger"

func addLedgerFlag(cmd *cobra.Command, v *string) { addPlaceFlag(cmd, v, "ledger", ledgerFlagUsage) }

func addPlaceFlag(cmd *cobra.Command, v *string, name, usage string) {
	cmd.Flags().StringVar(v, name, "", usage)
}

// howStacksBegin ends each message about a ledger that isn't there.
const howStacksBegin = "A new stack begins with `ubx mcp --serve <directory>` and an agent that plans its settings, or in a terminal with `ubx init`"

// ledgerFor is the ledger that a command has to work on: v, the value of its flag
// called name, or else what ledgerVariable says, or else the working directory if
// that has one.
func ledgerFor(cmd *cobra.Command, name, v string) (ledgerPlace, error) {
	from := "--" + name
	if !cmd.Flags().Changed(name) {
		if v = os.Getenv(ledgerVariable); v == "" {
			here := ledgerPlace{dir: "."}
			if mustExist(here, core.Open(here.dir)) == nil {
				return here, nil
			}
			return ledgerPlace{}, fmt.Errorf("the working directory has no ledger, and nothing says where it is. Name it with %s <directory or address>, or in the variable %s. %s", from, ledgerVariable, howStacksBegin)
		}
		from = ledgerVariable
	}
	if v == "" {
		return ledgerPlace{}, fmt.Errorf("%s is empty. It takes the directory that has the ledger, or the address of the ledger in a remote store", from)
	}
	at, err := placeOf(v)
	if err != nil {
		return ledgerPlace{}, fmt.Errorf("%s: %w", from, err)
	}
	return at, nil
}

// openLedger opens the ledger of a command that needs no settings, and only
// reads. It refuses a place without a ledger: nothing in it is not the same as a
// ledger that has nothing wrong.
func openLedger(cmd *cobra.Command, v string) (ledgerPlace, *core.Ledger, func() error, error) {
	return openLedgerNamed(cmd, "ledger", v)
}

func openLedgerNamed(cmd *cobra.Command, flag, v string) (ledgerPlace, *core.Ledger, func() error, error) {
	at, err := ledgerFor(cmd, flag, v)
	if err != nil {
		return at, nil, nil, err
	}
	ledger, closeLedger, err := at.open(cmd.Context())
	if err != nil {
		return at, nil, nil, err
	}
	if err := mustExist(at, ledger); err != nil {
		closeLedger()
		return at, nil, nil, err
	}
	return at, ledger, closeLedger, nil
}

func mustExist(at ledgerPlace, ledger *core.Ledger) error {
	if ledger.Exists() {
		return nil
	}
	// Exists has no error of its own. And one that has only its head is a ledger
	// whose entries are gone, which verify has to say.
	head, err := ledger.Head()
	if err != nil {
		return fmt.Errorf("the ledger at %s can't be read: %w", at, err)
	}
	if head != "" {
		return nil
	}
	return fmt.Errorf("there is no ledger at %s. %s", at, howStacksBegin)
}

// stacksIn is the names of the stacks that ledger has proposals of, sorted. It
// is one for every ledger but an old one.
func stacksIn(ledger *core.Ledger) ([]string, error) {
	chain, err := ledger.Chain()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range chain {
		names = append(names, p.Stack)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// stackOf is the name of the stack whose ledger this is: what its settings say,
// or else the file, or else its proposals.
func stackOf(ledger *core.Ledger, at ledgerPlace, cfg *Config) (string, error) {
	if cfg.Stack != "" {
		return cfg.Stack, nil
	}
	names, err := stacksIn(ledger)
	switch {
	case err != nil:
		return "", err
	case len(names) == 1:
		return names[0], nil
	case len(names) == 0:
		return "", fmt.Errorf("nothing says what the stack at %s is called, because its ledger has nothing in it. Its settings give it its name. %s", at, howStacksBegin)
	}
	return "", fmt.Errorf("the ledger at %s has proposals of several stacks (%s), and this works on a ledger that has one. `ubx verify` and `ubx stats` read it", at, strings.Join(names, ", "))
}

// errNoPlansKept is that a ledger in a remote store has no directory for plans.
var errNoPlansKept = errors.New("no plan is kept for a ledger in a remote store, so it can't be found by its hash. `ubx plan --out <file>` writes one to a file, and `ubx accept <file>` accepts it from there")

// next is what to do with the plans that a command has just made of at's ledger
// and kept (writePlanFile). out is the file that one was written to too, or "".
func (at ledgerPlace) next(out string, hashes []string, needsConfirm bool) string {
	ship := nextShipHint(hashes, needsConfirm)
	switch {
	case !at.remote():
		return ship
	case out == "":
		return "run this again with --out <file>. No copy of the plan was kept, because the ledger is in a remote store and has no directory for plans"
	}
	accept := "ubx accept " + shellWord(out)
	if needsConfirm {
		accept += " --confirm-destroys"
	}
	return accept + ", then " + nextShipHint(hashes, false) + ". The file is the only copy: the ledger is in a remote store and has no directory for plans"
}

// verifyPins is resolver.VerifyPinsWithin for a CLI verb on l.
func verifyPins(l *core.Ledger, p *core.Proposal) error {
	return resolver.VerifyPinsWithin(p, allowAllLedgers{l})
}

// allowAllLedgers is the resolver.LedgerScope of every CLI verb. It allows
// everything: a person running the CLI names neighbour ledgers on their
// own machine. Nothing `ubx mcp` runs may use it, since there an agent
// names them (TestMCP_LedgersAreOpenedInOnePlace).
//
// A pin records its ledger's address without credentials (UBI-340), which
// is enough to open it, except in a store that needs the login in the
// address (core.WithoutCredentials). So a ledger beside own, the verb's own
// one, is opened with own's.
type allowAllLedgers struct{ own *core.Ledger }

func (allowAllLedgers) Allow(stack, ref string) error { return nil }

func (c allowAllLedgers) OpenNeighbour(ctx context.Context, stack, ref string, folds bool) (*core.Ledger, func() error, error) {
	return core.OpenRef(ctx, c.own.WithLogin(ref))
}

// sameLedgerAddress reports whether a and b, two store URIs, name one
// ledger, whatever credentials either has.
func sameLedgerAddress(a, b string) bool {
	canonical := func(ref string) string {
		safe, err := ledgerstore.WithoutCredentials(ref)
		if err != nil {
			return ""
		}
		addr, err := ledgerstore.CanonicalAddress(safe)
		if err != nil {
			return ""
		}
		return addr
	}
	x := canonical(a)
	return x != "" && x == canonical(b)
}

func init() {
	// Registers the concrete gocloud.dev/blob-backed opener core.OpenRef
	// uses for a store-URI-shaped ref (core/resolver's own $cross "stack"
	// resolution, and a destroy's own known_dependents check) -- core
	// itself never imports ledgerstore, matching the "core stays
	// dependency-free" inversion every other heavy-SDK integration in
	// this codebase already uses.
	core.RegisterRemoteLedgerOpener(func(ctx context.Context, storeURI string) (core.LedgerStore, func() error, error) {
		return ledgerstore.Open(ctx, storeURI)
	})
}

// openStack opens the ledger of a command, and returns what it has to go by
// (goBy). stack is the one that a plan or a document says it is of, or "".
func openStack(ctx context.Context, cmd *cobra.Command, v, stack string, file *ResolvedConfig) (ledgerPlace, *core.Ledger, func() error, *Config, error) {
	at, err := ledgerFor(cmd, "ledger", v)
	if err != nil {
		return at, nil, nil, nil, err
	}
	ledger, closeLedger, cfg, err := openStackAt(ctx, cmd, at, stack, file)
	return at, ledger, closeLedger, cfg, err
}

func openStackAt(ctx context.Context, cmd *cobra.Command, at ledgerPlace, stack string, file *ResolvedConfig) (*core.Ledger, func() error, *Config, error) {
	ledger, closeLedger, cfg, noSettings, err := openStackAnyway(ctx, cmd, at, stack, file)
	if err == nil && noSettings != nil {
		closeLedger()
		err = noSettings
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return ledger, closeLedger, cfg, nil
}

// openStackAnyway is openStackAt for a command that can also be what gives the
// ledger its first settings. noSettings refuses everything else.
func openStackAnyway(ctx context.Context, cmd *cobra.Command, at ledgerPlace, stack string, file *ResolvedConfig) (_ *core.Ledger, closeLedger func() error, cfg *Config, noSettings, err error) {
	ledger, closeLedger, err := at.open(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cfg, err = goBy(cmd, at, ledger, stack, file)
	if none := (*noSettingsError)(nil); errors.As(err, &none) {
		return ledger, closeLedger, file.Config, none, nil
	}
	if err != nil {
		closeLedger()
		return nil, nil, nil, nil, err
	}
	return ledger, closeLedger, cfg, nil, nil
}

// openStackFor is openStackAt for the approval of p.
func openStackFor(ctx context.Context, cmd *cobra.Command, at ledgerPlace, p *core.Proposal, file *ResolvedConfig) (*core.Ledger, func() error, *Config, error) {
	if p.Kind != core.KindSettings {
		return openStackAt(ctx, cmd, at, p.Stack, file)
	}
	ledger, closeLedger, cfg, _, err := openStackAnyway(ctx, cmd, at, p.Stack, file)
	return ledger, closeLedger, cfg, err
}

// noSettingsError refuses a ledger that has no settings, where nothing else
// names a provider.
type noSettingsError struct {
	at    ledgerPlace
	stack string // or "" if nothing says
}

func (e *noSettingsError) Error() string {
	at := e.at.arg()
	return fmt.Sprintf("the ledger at %s has no settings. They are what says which providers the stack has, and nothing is downloaded or started before they are approved. "+
		"To propose them, run `ubx init --ledger %s --name %s --provider <source>`, for example with ubiquex/aws, or start `ubx mcp --serve %s` and have an agent plan them", e.at, at, cmp.Or(e.stack, "<name>"), at)
}
