package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// mcpDocs is what `ubx init` points at for the other way to work with ubx.
const mcpDocs = "https://docs.ubiquex.io/integrations/mcp"

// orWithAnAgent is the other next step: the same change, proposed by an agent.
const orWithAnAgent = "or have an AI agent propose changes: connect it to `ubx mcp` -- see " + mcpDocs

// newInitCmd is how a stack begins for somebody who has no agent (UBI-384). It
// proposes the stack's first settings, the same ones that the plan tool of ubx mcp
// proposes with the same words, and asks for the approval in the terminal. To
// change them is the plan tool's.
func newInitCmd() *cobra.Command {
	var (
		ledgerFlag  string
		name        string
		providers   []string
		set         []string
		out         string
		resetLedger bool
		force       bool
	)

	cmd := &cobra.Command{
		Use:   "init --name <stack> --provider <source>[@<version>]",
		Short: "Begin a new stack: propose its first settings, and approve them in the terminal",
		Long: `Proposes the first settings of a stack: its name, which it keeps for good, and the providers that it
has. They are recorded in the stack's ledger once you approve them, and everything ubx does with the
stack goes by them from then on. The ledger is a directory, or in a remote store, and it can be empty.

A provider without a version gets the newest one that there is. For one of ubx's own its schema is
downloaded, and the settings are checked against that. Nothing of anybody else's is downloaded or
started before the settings are approved.

--set says a setting of a provider, such as the region or the account that it works in. If one has to be
said and isn't, the error names it. The value is text, a number, or true and false, as the provider's
schema has it. For one of Terraform's, whose schema isn't there yet, it is text. A secret can't be written
out, and a setting with more in it can't be said: for those, begin the stack with an agent, through the
plan tool of "ubx mcp".

In a terminal this shows the settings and asks for a "yes". Without one it approves nothing: it writes
the proposal for "ubx accept", and says where.

Settings that a stack has already are changed with an agent, through the plan tool of "ubx mcp".`,
		Example: `  ubx init --name payments --provider ubiquex/aws --set region=eu-central-1
  ubx init --name payments --provider hashicorp/aws@6.60.0 --set region=eu-west-1
  ubx init --name payments --provider ubiquex/aws --provider ubiquex/github --set aws.region=eu-central-1 --set owner=acme
  ubx init --ledger s3://acme-ledger/prod/payments/ --name payments --provider ubiquex/aws --set region=eu-central-1`,
		Args: cobra.NoArgs,
		// init has no "finding" concept -- it either proposes settings or it
		// doesn't (UBI-20 exit-code contract): 0 or 2 only.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			at, err := ledgerForNew(cmd, ledgerFlag)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("init: %w", err)}
			}
			if resetLedger {
				if at.remote() {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: it works on a ledger in a directory, and %s is a remote store", at)}
				}
				return runResetLedger(cmd, at.dir, force)
			}
			if err := proposeFirstSettings(cmd, at, name, providers, set, out); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("init: %w", err)}
			}
			return nil
		},
	}

	addPlaceFlag(cmd, &ledgerFlag, "ledger", "where the stack's ledger is to be: a directory, or the address of a remote store. "+
		"Without it, what "+ledgerVariable+" says, or else the working directory")
	cmd.Flags().StringVar(&name, "name", "", "what the stack is called. It keeps this name for good (required)")
	cmd.Flags().StringArrayVar(&providers, "provider", nil, "a provider that the stack has, as <source> or <source>@<version> (repeatable, required). "+
		"ubiquex/<name> is one of ubx's own, such as ubiquex/aws, and any other is one of Terraform's, such as hashicorp/aws")
	cmd.Flags().StringArrayVar(&set, "set", nil, "a setting of a provider, as <setting>=<value>, such as region=eu-central-1 (repeatable). "+
		"If more than one provider can have it, as <provider>.<setting>=<value>, such as aws.region=eu-central-1")
	cmd.Flags().StringVar(&out, "out", "", "without a terminal, write the proposal here too (required then for a ledger in a remote store, which has no directory for plans)")
	cmd.Flags().BoolVar(&resetLedger, "reset-ledger", false, "do nothing but the documented reset of a broken ledger in a directory: clears its ledger head and stale plan drafts, moves its entries out of the way, preserves the salt. Refuses without --force if the ledger still looks healthy")
	cmd.Flags().BoolVar(&force, "force", false, "with --reset-ledger, reset even a ledger that looks healthy")
	return cmd
}

// ledgerForNew is ledgerFor for a stack that can have no ledger yet.
func ledgerForNew(cmd *cobra.Command, v string) (ledgerPlace, error) {
	if !cmd.Flags().Changed("ledger") && os.Getenv(ledgerVariable) == "" {
		return ledgerPlace{dir: "."}, nil
	}
	at, err := ledgerFor(cmd, "ledger", v)
	if err != nil || at.remote() {
		return at, err
	}
	if info, err := os.Stat(at.dir); errors.Is(err, os.ErrNotExist) {
		return at, fmt.Errorf("%s does not exist. For a new stack, make the directory first; otherwise check the path", at)
	} else if err != nil {
		return at, err
	} else if !info.IsDir() {
		return at, fmt.Errorf("%s is not a directory", at)
	}
	return at, nil
}

func proposeFirstSettings(cmd *cobra.Command, at ledgerPlace, name string, sources, set []string, outFile string) error {
	if name == "" {
		return errors.New("--name is required: what the stack is called. It keeps that name for good")
	}
	if err := checkNewStackName(name); err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	settings, said, err := settingsFromFlags(sources, set)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	ledger, closeLedger, err := at.open(ctx)
	if err != nil {
		return err
	}
	defer closeLedger()
	has, err := ledger.Settings()
	if err != nil {
		return err
	}
	if has != nil {
		return fmt.Errorf("the ledger at %s has the settings of stack %q already. To change them, start `ubx mcp --serve %s` and have an agent plan it", at, has.Stack, at.arg())
	}
	inTerminal := isTerminal(cmd.InOrStdin())
	if !inTerminal && at.remote() && outFile == "" {
		return errors.New("this is not a terminal, so nobody can approve the settings here, and a ledger in a remote store has no directory for plans. Say with --out <file> where the proposal goes")
	}

	p, notes, err := planSettings(ctx, ledger, name, askVersionsFor, settings, "The first settings of "+name+".",
		&ownSettings{secrets: newStackSecrets(&Config{Stack: name}, envSecrets{}), flags: true, said: said})
	if err != nil {
		return err
	}
	hash, err := core.Hash(p)
	if err != nil {
		return err
	}

	w, st := cmd.OutOrStdout(), newStyler(cmd)
	fmt.Fprintf(w, "The first settings of stack %s, for the ledger at %s\n\n", st.Bold(name), at)
	if err := writeSettings(w, p); err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Fprintln(w, "note: "+n.text)
	}

	if !inTerminal {
		return leaveForAccept(cmd, at, p, hash, outFile)
	}
	fmt.Fprintf(w, "\nApprove these settings, and begin the stack %s? Only 'yes' accepted: ", name)
	typed := ""
	if scanner := bufio.NewScanner(cmd.InOrStdin()); scanner.Scan() {
		typed = scanner.Text()
	}
	if typed != "yes" {
		fmt.Fprintln(w, "nothing was approved, and nothing was written")
		return nil
	}
	accepted, err := acceptRechecked(ctx, ledger, &Config{Stack: name}, p)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "accepted %s (stack %s)\n", st.Hash(accepted.ID), accepted.Stack)
	noteNewSettings(w, accepted)
	plan := "ubx plan"
	if at.dir != "." {
		plan += " --ledger " + at.arg()
	}
	fmt.Fprintln(w, st.GreenBold("next: write stack.ts and run `"+plan+"`"))
	fmt.Fprintln(w, orWithAnAgent)
	return nil
}

// leaveForAccept writes p, called hash, where `ubx accept` finds it.
func leaveForAccept(cmd *cobra.Command, at ledgerPlace, p *core.Proposal, hash, outFile string) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if outFile != "" {
		if err := os.WriteFile(outFile, append(data, '\n'), 0o644); err != nil {
			return err
		}
	}
	if _, err := writePlanFile(at, hash, data); err != nil {
		return err
	}
	what := shellWord(cmp.Or(outFile, hash))
	fmt.Fprintf(cmd.OutOrStdout(), "\nNothing is approved yet: this is not a terminal, so nobody was asked. To approve these settings, and begin the stack:\n  ubx accept --ledger %s %s\n", at.arg(), what)
	return nil
}

// settingsFromFlags is what the plan tool takes as settings, from the flag
// --provider, and what --set says. Which provider has a setting, and of what type it
// is, only the schemas say (ownSettings).
func settingsFromFlags(sources, set []string) (map[string]any, []saidSetting, error) {
	if len(sources) == 0 {
		return nil, nil, errors.New("--provider is required, for example --provider ubiquex/aws. The settings of a stack say which providers it has")
	}
	providers := map[string]any{}
	for _, given := range sources {
		source, version, pinned := strings.Cut(given, "@")
		if source == "" || pinned && version == "" {
			return nil, nil, fmt.Errorf("--provider %q: it takes <source> or <source>@<version>, such as ubiquex/aws or hashicorp/aws@6.60.0", given)
		}
		// The plan tool calls ubx's own by their name alone.
		name := strings.TrimPrefix(source, ownPublisher+"/")
		if _, twice := providers[name]; twice {
			return nil, nil, fmt.Errorf("--provider names %s twice", source)
		}
		p := map[string]any{}
		if pinned {
			p["version"] = version
		}
		providers[name] = p
	}
	said, err := saidSettings(set, slices.Sorted(maps.Keys(providers)))
	return map[string]any{"providers": providers}, said, err
}

// runResetLedger is UBI-64's own sanctioned fresh-start path: the founder-
// test finding was that deleting ledger/ by hand while leaving .ubx/ in
// place leaves .ubx/ledger.lock pointing at a proposal that no longer
// exists, and every fold-touching command (status/scan/resolve/ship/plan
// short-hash lookup, ...) then fails with a raw chain error. Rather than
// teaching users to hand-delete .ubx internals to recover (which also
// destroys .ubx/salt -- see below), this gives them one sanctioned command.
//
// Scoped deliberately narrow, decided at build time per the ticket's own
// "consider... decide at build": git-directory ledgers only, not remote
// LedgerStore-backed ones -- a remote store is a shared bucket nobody
// "hand-deletes" the internals of the way a local .ubx/ directory invites;
// its equivalent fix is restoring the missing proposal objects from
// wherever the store's own backups live, not a local CLI command. Clears
// exactly two things -- the head pointer and any stale plan drafts (parked
// under .ubx/plans/, each one pinned to a Parent this reset is about to
// make stale) -- and deliberately leaves three untouched:
//   - .ubx/salt: still needed to keep any $redacted markers in whatever
//     ledger/proposals files remain on disk meaningful, and losing it
//     gains nothing a reset needs (core/salt.go's own "never part of any
//     hashed content" already means it's harmless to keep).
//   - ledger/: real accepted history. Not deleted, but moved beside
//     itself whole: left where it is, without a head, it would be a ledger
//     that has lost its head, and refused everywhere.
func runResetLedger(cmd *cobra.Command, dir string, force bool) error {
	out := cmd.OutOrStdout()
	ledger := core.Open(dir)
	if err := ledger.CheckVersion(); err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w", err)}
	}

	head, headErr := ledger.Head()
	// One that only lost its head has its history still.
	healthy := errors.Is(headErr, core.ErrNoLedgerHead)
	if healthy && !force {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w. Or start over with --force, which moves the entries out of the way", headErr)}
	}
	if headErr == nil && head != "" {
		if _, rerr := ledger.Read(head); rerr == nil {
			healthy = true
		}
	}
	if healthy && !force {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf(
			"init --reset-ledger: the ledger head resolves to a real, readable proposal -- this looks like a healthy ledger, not a broken one; resetting it would orphan its real history (the proposal files are moved out of the way, not deleted, but nothing will chain to them from a fresh head again). Re-run with --force if you really mean to start over, or run `ubx verify` first to confirm whether the chain is actually broken")}
	}

	headPath := filepath.Join(dir, ".ubx", "ledger.lock")
	hadHead := headErr != nil || head != ""

	// The entries without the head would be a ledger that lost it, which everything
	// refuses (core.ErrNoLedgerHead). So they go beside it, all of them.
	keptAt := ""
	if ledger.Exists() {
		keptAt = filepath.Join(dir, "ledger-before-"+time.Now().UTC().Format("20060102T150405.000Z"))
		if err := os.Rename(filepath.Join(dir, "ledger"), keptAt); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w", err)}
		}
	}
	if err := os.Remove(headPath); err != nil && !os.IsNotExist(err) {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w", err)}
	}

	plansDir := filepath.Join(dir, ".ubx", "plans")
	nPlans := 0
	if entries, err := os.ReadDir(plansDir); err == nil {
		nPlans = len(entries)
	} else if !os.IsNotExist(err) {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w", err)}
	}
	if err := os.RemoveAll(plansDir); err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("init --reset-ledger: %w", err)}
	}

	if keptAt != "" {
		_, _ = fmt.Fprintf(out, "what the ledger had is in %s now\n", keptAt)
	}
	if !hadHead && nPlans == 0 && keptAt == "" {
		fmt.Fprintf(out, "no ledger head or plan drafts found at %s -- nothing to reset (salt, if any, left untouched)\n", dir)
		return nil
	}
	fmt.Fprintf(out, "ledger head cleared, %d stale plan draft(s) removed at %s -- salt preserved untouched\n", nPlans, dir)
	return nil
}
