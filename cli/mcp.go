// Package cli's mcp.go is UBI-25's `ubx mcp` verb: serves the Model
// Context Protocol over stdio, so an AI assistant can call ubx's tools
// directly in conversation instead of a human already knowing the CLI's
// own argument shapes (see ubiquex-knowledge/records/retired/architecture.md --
// "MCP server").
//
// One binary, not a second `cmd/ubx-mcp` executable -- `ubx mcp` is a
// cobra subcommand like every other verb, just one that blocks serving
// requests instead of running once and exiting.
//
// The tools are stacks, state and schema (cli/mcp_serve.go), why
// (cli/mcp_why_served.go), history (cli/mcp_history_served.go), scan
// (cli/mcp_scan_served.go), plan and apply (cli/mcp_change.go). Each
// addresses a served stack by name; none takes a path
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md).
//
// Boundary by omission, stated here and in --help, not left to be
// inferred: `ubx accept`/`ship`/`revert-plan` are deliberately NOT
// exposed as tools. Accepting a proposal is a recorded human decision --
// never something an assistant does on a human's behalf mid-conversation.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/approval"
)

// serveFlagName and serveFlagUsage are --serve. The usage text's claims
// are in TestMCP_DescriptionClaimsAreTested with the tools'.
const (
	serveFlagName  = "serve"
	serveFlagUsage = "the directory of a stack for this server to serve; repeatable. " +
		"The stack has its name from its ledger, or else from stack in its .ubx/config. " +
		"A directory with nothing in it is a new stack. It gets its name from the first plan of its settings, or here, as <name>=<directory>, which several new ones need. " +
		"Without --serve, the working directory, if it holds .ubx/. " +
		"Every tool sees only the served stacks: none takes a path, and a $cross or cross-stack pin outside them is refused. " +
		"The one exception is a destroy's known_dependents check, which reads what a served stack's own settings list. " +
		"A stack is served only from a ledger that holds that stack and no other: the server does not start on a ledger several stacks share, or with two roots that have one ledger, and refuses a call if a ledger becomes shared later. The ubx CLI still works on such a ledger"
)

func newMCPCmd() *cobra.Command {
	var (
		serve          []string
		approvalListen string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve ubx's read and change tools over MCP, for an AI assistant to call directly",
		Long: `Serves the Model Context Protocol (MCP) over stdio, so an AI assistant (Claude Code, Claude
Desktop, any MCP client) can ask ubx questions directly in conversation -- "who changed this bucket and
when" -- without the human already needing to know ubx's own command shapes.

Eight tools work on the stacks this server was started to serve, and a call names a stack by its
stack name. Six of them read. They answer what an agent needs before it proposes a change, whether a
change it proposed has been approved, and what has happened in the stack:

  stacks   the served stacks, each one's ledger head, and every live resource address; on request, the
           destroyed ones too, each with the proposal that destroyed it
  state    one served stack's resources from its ledger; with an address, that resource's full state.
           scan is the one that compares them with live infrastructure
  schema   the resource types a served stack's providers offer; with a type, its attributes
  why      an address, attribute or proposal -> approved/pending/declined/unapproved/not_reverifiable/failed,
           with every record behind it, each one's acceptance re-checked as ubx verify does
  history  one served stack's proposals, newest first, a page at a time
  scan     one resource, or every resource in the stack, read live and compared with the ledger ->
           clean/drifted/not_found/unmanaged/unreadable. Given a destroyed resource's address, it
           checks that nothing is there. It proposes nothing and adds nothing to the ledger, but it
           writes the ledger's salt if the stack has none

The other two change a served stack, and neither can approve anything:

  plan     a change written out, a restore to an earlier proposal, a reconcile, which keeps or
           undoes what somebody changed outside ubx, or settings, which say what the stack is: its
           providers and the names of its secrets -> a pending proposal, its hash, and an approval
           URL for a human
  apply    a proposal hash -> shipped once a human has approved it, idempotently. If nobody has
           answered yet, it waits up to 45 seconds for the answer on the approval page, and is
           refused if none comes or the human declines. If nobody has opened that page yet, it has
           the client ask the human to open it. If the client can't, the first apply does not wait
           and tells the agent to give the human the link

If the client cancels an apply or goes away, or the server gets SIGTERM or SIGINT, the resources whose
change has been sent to the provider are finished and recorded, and no other is started. The next apply
goes on with the rest. The server exits after that. SIGKILL can't be handled: it leaves a create whose
result nobody knows, and many clients send it a few seconds after SIGTERM. So don't close the client
while something is being created.

An apply takes as long as the provider needs, and only after 3 hours does ubx give up on a change it has
sent. Before a change is sent, each resource has 5 minutes for starting the provider, reading and
planning. If the client gives up on the call and calls apply again for the same proposal, that call
waits up to 45 seconds for the earlier one to end and goes on with the rest, or is told which resources
are in progress, for how long already, and when to call again.

There is no approve tool. Approval happens on a page this server serves on loopback
(--approval-listen, default 127.0.0.1 on a free port): it shows the human the deterministic render
of the proposal, stores those exact bytes, and on approval records an acceptance with method
"loopback", approver "loopback:presence" (someone at this machine clicked; nothing about who) and
the hash of what was shown. ubx verify re-checks such an acceptance against the stored bytes.
A human can also decline a plan there and say why. The server remembers that in memory, tells the
agent when it calls apply or why, and writes nothing about it to the ledger.

The served stacks are the roots named with --serve <stack-root> (repeatable). A stack has its name from
the settings in its ledger, or else from stack = "<name>" in its .ubx/config, or else from the proposals
in its ledger. If the ledger is in a remote store, which can't be opened without the name, the config
file must say it. Without --serve the server serves one stack: the one whose root is its own working
directory, if that holds .ubx/. Only that directory counts, with no walk upward to a parent. Started
anywhere else, it exits non-zero before the MCP handshake and says why. The approval page always starts.

To start a new stack, make a directory and name it:

  ubx mcp --serve ~/stacks/payments

Tell the agent what the stack is for. It plans the stack's settings, which are its providers and the
names of its secrets, and you approve them on the page. That is the approval that lets a provider's
program run on this machine. Until then no other tool works on the stack, nothing is downloaded or
started for a provider, and nothing is written to the directory. plan only asks which versions there
are, at the registry and in the releases of ubx's schemas. The stack keeps the name that this plan
gives it. To say the name here, or to start several new stacks at once, use
--serve payments=~/stacks/payments. The server does not start if the ledger there has another name.

A stack is served only from a ledger that holds that stack and no other. A git-local ledger can hold
several stacks' proposals in one chain; the server exits non-zero before the handshake if a served
root's does, or if two served roots have the same ledger. It checks again each time a tool or the
approval page opens a ledger, and refuses the call if the ledger has become shared since. The rest of
the ubx CLI still works on a shared ledger.

Every tool sees only the served stacks. None takes a path; a $cross in plan may read only a served
stack, from that stack's own ledger, and is refused, before anything is resolved, when it names any
other; and the approval page and why refuse a plan whose cross-stack pin names an unserved stack or
ledger, without opening it. A plan destroys only the named stack's own resources. A proposal id
resolves only among the named stack's proposals and its pending and declined plans; any other id is
refused as one that does not exist.
The one exception is known_dependents in a served stack's own settings: a destroy reads
those ledgers, wherever they are, only to refuse a destroy that would orphan a dependant.

The approval page offers only plans that the plan tool of the same running server made. The server
keeps them in memory, so a waiting plan is lost when it stops and has to be planned again; an approved
one is in the ledger. plan also writes each to .ubx/plans/, for people and for ubx ship, but the page
never reads that directory: a plan made by the CLI is accepted with ubx accept or ubx ship.

Boundary by omission: ubx accept/revert-plan are NOT exposed here, deliberately, and no tool
approves a proposal. Accepting a proposal is a recorded human decision -- never something an
assistant does on a human's behalf mid-conversation. apply ships only what the ledger already shows
a human accepted; the approval page, not any tool, appends acceptances.

No tool takes a path to a stack. A stack's settings are its providers, the names of its secrets, its
known dependents and where its Kubernetes audit log is. They come from its ledger, and each call reads
them there: settings that a human approves count from the next call on, without a restart, and a call
goes by the same ones from its beginning to its end. apply reads them once no other apply can run.
A stack whose ledger has no settings has them from its .ubx/config, read once at startup, cascading
upward from its root as it does from cwd for every other ubx command. So a call against one stack never
inherits another stack's providers or ledger store.

Where the ledger is always comes from .ubx/config, as it was at startup. Beside that, a stack whose
ledger has its settings needs no config file. If one says something else than the settings, the server
starts and says so on stderr, and schema, plan, apply, scan and the approval page refuse to work until
the file is corrected. That needs no restart.

The value of a secret in the settings comes from this server's environment, from UBX_SECRET_<NAME>.

No tool takes a provider either. Every tool that launches one (schema, scan, plan, apply) launches
one that the stack's settings have, set up as they say. That can fill the provider download cache. plan
can propose others, and they count once a human has approved them. An agent never names a binary for
this server to run.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Everything that can refuse to start runs before the MCP
			// handshake, so a client launching the server in the wrong
			// place sees a non-zero exit and this message, not a server
			// that starts and then serves nothing.
			served, page, err := startServing(serve, approvalListen, cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("mcp: %w", err)}
			}
			defer page.Close()
			ctx, stop := stopOnSignal(cmd.Context())
			defer stop()
			if err := serveMCP(ctx, served, page, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("mcp: %w", err)}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&serve, serveFlagName, nil, serveFlagUsage)
	cmd.Flags().StringVar(&approvalListen, "approval-listen", "127.0.0.1:0", "where the approval page listens; must be a loopback IP. Port 0 picks a free port, printed to stderr at startup")
	return cmd
}

// stopOnSignal is ctx until this process gets SIGTERM or SIGINT. The server
// then finishes what it has begun and exits by itself, so a second signal does
// nothing more: clients send several, one soon after the other.
//
// It also keeps the process alive when it writes to a client that has gone. Go
// ends a process that writes to a closed stdout or stderr, unless somebody
// listens for SIGPIPE, and an apply may still be running then. The signal is
// listened for and not ignored, because a provider would inherit the latter.
func stopOnSignal(ctx context.Context) (context.Context, func()) {
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	return ctx, func() {
		stop()
		signal.Stop(pipe)
	}
}

// Before adding a tool here, or changing what one does or says: a tool
// description is the only thing the model reasons from, and it cannot
// check it. A description that states a safety property -- never writes,
// never accepts, never contacts a provider, only reaches certain stacks --
// is a claim under test. Add the phrase, and the test that proves it, to
// TestMCP_DescriptionClaimsAreTested (cli/mcp_claims_test.go) in the same
// change; that test fails when a listed claim or its test goes missing. A
// claim that is not true yet is not written until it is (UBI-322).
//
// newMCPServer builds the ubx MCP server with every tool registered, the
// served-stack tools over served (nil serves nothing) and plan/apply
// handing approval to channel (nil when nothing is served). Factored out from
// newMCPCmd's RunE so tests can connect to it directly over an in-memory
// transport (mcp.NewInMemoryTransports), never a real stdio subprocess.
func newMCPServer(served *servedStacks, channel approval.Channel) *mcp.Server {
	if served == nil {
		served = newServedStacks(ubxParts())
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "ubx", Version: versionString()}, nil)
	registerStacksTool(server, served)
	registerStateTool(server, served)
	registerSchemaTool(server, served)
	registerPlanTool(server, served, channel)
	registerApplyTool(server, served, channel)
	registerServedWhyTool(server, served, channel)
	registerServedHistoryTool(server, served)
	registerServedScanTool(server, served)
	return server
}

// expandTilde resolves a leading "~/" (or a bare "~") in a --serve root
// against the server's own home directory.
//
// ubx expands tilde nowhere else, on purpose: every other path it takes
// arrives through a shell, which has already expanded it, and adding
// expansion to `--ledger-dir` would change long-settled CLI semantics
// for no gain. `ubx mcp` is usually launched by an MCP client from a
// JSON config, with no shell in front of it, and a person writes
// "~/stacks/payments" there because that is how a human writes a path.
// Left alone, Go reads that as a RELATIVE directory literally named "~",
// under whatever directory the client happened to start the server in.
//
// "~user/" is refused rather than guessed. Resolving another user's
// home is not portably available here, and a wrong guess produces a
// real-looking absolute path.
//
// Resolved through userHomeDir, the package var (configcascade.go), not
// a bare os.UserHomeDir call, so tests point it at a scratch directory
// instead of depending on the host's own $HOME.
func expandTilde(p string) (string, error) {
	if p == "" || p[0] != '~' {
		return p, nil
	}
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return "", fmt.Errorf("%q: a ~user path cannot be resolved here -- pass an absolute path instead", p)
	}
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %q: %w", p, err)
	}
	if p == "~" {
		return home, nil
	}
	return filepath.Join(home, p[2:]), nil
}

// resolveStackRoot prepares one served root: expands a leading tilde,
// makes it absolute, and refuses one that is no directory.
//
// The refusal is the point. core.Open is a pure constructor that stats
// nothing (core/ledger.go), so a ledger opened at a directory that does
// not exist walks an absent tree, finds no proposals, and reports
// total: 0 with no error. A directory that is there and has nothing in it is a
// new stack, and every tool says so (mcp_new_stack.go).
//
// bare is that it has no .ubx/. checkNewRoot refuses one that has the entries
// of a ledger and not its head.
//
// The result is absolute, and that is load-bearing rather than tidiness:
// the config cascade it feeds (loadConfigResolvedFromDir) walks UPWARD from its
// start directory, and filepath.Dir(".") is "." -- so a relative start
// would stop dead at the first directory and never see a parent's
// config. It is also what a $cross target is compared against
// (servedStacks.ledgerScope).
func resolveStackRoot(v string) (root string, bare bool, err error) {
	expanded, err := expandTilde(v)
	if err != nil {
		return "", false, err
	}
	dir, err := filepath.Abs(expanded)
	if err != nil {
		return "", false, fmt.Errorf("resolve %q: %w", expanded, err)
	}
	info, statErr := os.Stat(filepath.Join(dir, ".ubx"))
	if statErr == nil && info.IsDir() {
		return dir, false, nil
	}
	info, err = os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("%s does not exist. For a new stack, make the directory first; otherwise check the path", dir)
	}
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("%s is not a directory", dir)
	}
	return dir, true, nil
}

// providerConfigJSON marshals a .ubx/config [provider_config] table
// (map[string]any, the same shape applyProviderConfigDefault marshals
// for the CLI) to the JSON string --provider-config/provider_config
// already takes.
func providerConfigJSON(m map[string]any) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal provider_config: %w", err)
	}
	return string(b), nil
}

// Every tool handler returns `any` as its output type, not the concrete
// type of its payload -- confirmed necessary, not a stylistic choice:
// mcp.AddTool auto-generates and validates an output JSON Schema from the
// Out type via reflection, and payloads here carry json.RawMessage
// (state's folded state, the two sides of a scan diff) for canonical-JSON
// encoding (ubiquex-knowledge/docs/engine/schema.md's hashing rules).
// json.RawMessage is a []byte under the hood, which the schema generator
// infers as a JSON "array" -- but the real value at runtime is arbitrary
// JSON (an object, for a folded state), which then fails the generator's own output validation with a
// real, reproducible error ("type: ...has type \"object\", want one of
// \"null, array\""), caught by actually calling the tool end-to-end
// (`session.CallTool`) during this session's own testing, not assumed
// safe from the type signature alone. `Out any` (per AddTool's own doc
// comment: "if the output type is 'any', no output schema is generated")
// skips that broken inference entirely; the payload is still returned
// as structured JSON content exactly as before, just unvalidated against
// a schema that couldn't correctly describe canonical-JSON's own
// "anything, by design" fields in the first place.
