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
// Four older tools (cli/mcp_why.go, cli/mcp_status.go, cli/mcp_history.go,
// cli/mcp_scan.go) each produce
// the exact same JSON shape the CLI's
// own --json output does -- never a parallel API, never a different
// shape than UBI-20's format:1 contract already defines. Not literally
// shared code with the CLI's own --json path, though: `cli/why.go`/
// `cli/status.go`/`cli/scan.go` each grew their own [ledger]-aware
// lookup (openLedgerForStack, UBI-32) independently of these
// compute*JSON functions, which needed the identical fix applied here
// separately (a real, if narrow, divergence this session found and
// closed -- see each compute*JSON function's own doc comment).
//
// The newer tools (stacks, state, schema, why, plan, apply) are in
// cli/mcp_serve.go, cli/mcp_change.go and cli/mcp_why_served.go. Every
// tool, old or new, addresses a served stack by name; none takes a path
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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// serveFlagName and serveFlagUsage are --serve. The usage text's claims
// are in TestMCP_DescriptionClaimsAreTested with the tools'.
const (
	serveFlagName  = "serve"
	serveFlagUsage = "a stack root (a directory holding .ubx/, whose .ubx/config sets stack) for this server to serve; repeatable. " +
		"Without --serve, the working directory, if it is a stack root. " +
		"Every tool sees only the served stacks: none takes a path, and a $cross or cross-stack pin outside them is refused. " +
		"The one exception is a destroy's known_dependents check, which reads what a served stack's own .ubx/config lists"
)

func newMCPCmd() *cobra.Command {
	var (
		serve          []string
		approvalListen string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve ubx's read, stack and change tools over MCP, for an AI assistant to call directly",
		Long: `Serves the Model Context Protocol (MCP) over stdio, so an AI assistant (Claude Code, Claude
Desktop, any MCP client) can ask ubx questions directly in conversation -- "who changed this bucket and
when" -- without the human already needing to know ubx's own command shapes.

Four older tools, each a thin wrapper over the exact JSON payload the equivalent --json CLI command
already produces. Like every tool here, they address a served stack by its name. They never accept
or ship anything and never append to a ledger. ubx_scan, and ubx_status with drift, do write one
thing to the stack: the ledger's salt, created on first use if the stack has none, and either can
fill the provider download cache:

  ubx_why      resource address or proposal ID -> its recorded history / one decision's full receipt
  ubx_status   a stack, optional live-state drift check -> fleet report, as it stands now
  ubx_history  a stack's whole proposal chain, newest first -> what has happened, including what is now gone
  ubx_scan     single resource -> new/drifted/unchanged classification + the generated proposal, inline

Four tools over the stacks this server was started to serve (UBI-295, UBI-307), each addressed by its
stack name, never by a path. They answer what an agent needs before it proposes a change, and
whether a change it proposed has been approved:

  stacks   the served stacks, each one's ledger head, and every live resource address
  state    one served stack's resources from its ledger; with an address, that resource's full state
  schema   the resource types a served stack's providers offer; with a type, its attributes
  why      an address, attribute or proposal -> approved/pending/unapproved/not_reverifiable/failed,
           with every record behind it, each one's acceptance re-checked as ubx verify does

Two tools change a served stack, and neither can approve anything:

  plan     an ubx:intent/v1 change -> a pending proposal, its hash, and an approval URL for a human
  apply    a proposal hash -> refused until a human has approved it; then shipped, idempotently

There is no approve tool. Approval happens on a page this server serves on loopback
(--approval-listen, default 127.0.0.1 on a free port): it shows the human the deterministic render
of the proposal, stores those exact bytes, and on approval records an acceptance with method
"loopback", approver "loopback:presence" (someone at this machine clicked; nothing about who) and
the hash of what was shown. ubx verify re-checks such an acceptance against the stored bytes.

The served stacks are the roots named with --serve <stack-root> (repeatable); each one's .ubx/config
must set stack = "<name>". Without --serve the server serves one stack: the one whose root is its
own working directory. Only that directory counts, with no walk upward to a parent. Started anywhere
else, it exits non-zero before the MCP handshake and says why. The approval page always starts.

Every tool sees only the served stacks. None takes a path; a $cross in plan may read only a served
stack's ledger and is refused, before anything is resolved, when it names any other; and the
approval page and why refuse a plan whose cross-stack pin names an unserved ledger, without opening
it. The one exception is known_dependents in a served stack's own .ubx/config: a destroy reads
those ledgers, wherever they are, only to refuse a destroy that would orphan a dependant.

Boundary by omission: ubx accept/revert-plan are NOT exposed here, deliberately, and no tool
approves a proposal. Accepting a proposal is a recorded human decision -- never something an
assistant does on a human's behalf mid-conversation. apply ships only what the ledger already shows
a human accepted; the approval page, not any tool, appends acceptances.

No tool takes a path to a stack. Each served stack's .ubx/config, read once at startup (cascading
upward from its root, exactly like every other ubx command does from cwd), is the configuration
every call against that stack runs under, so a call against one stack never inherits another
stack's provider identity or ledger store.`,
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
			if err := newMCPServer(served, page).Run(cmd.Context(), &mcp.StdioTransport{}); err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("mcp: %w", err)}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&serve, serveFlagName, nil, serveFlagUsage)
	cmd.Flags().StringVar(&approvalListen, "approval-listen", "127.0.0.1:0", "where the approval page listens; must be a loopback IP. Port 0 picks a free port, printed to stderr at startup")
	return cmd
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
		served = &servedStacks{byName: map[string]*servedStack{}}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "ubx", Version: versionString()}, nil)
	registerStacksTool(server, served)
	registerStateTool(server, served)
	registerSchemaTool(server, served)
	registerPlanTool(server, served, channel)
	registerApplyTool(server, served, channel)
	registerServedWhyTool(server, served, channel)
	registerWhyTool(server, served)
	registerStatusTool(server, served)
	registerScanTool(server, served)
	registerHistoryTool(server, served)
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
// makes it absolute, and refuses a directory that is not a ubx root.
//
// The refusal is the point. core.Open is a pure constructor that stats
// nothing (core/ledger.go), so a ledger opened at a directory that does
// not exist, or that was never initialized, walks an absent tree, finds
// no proposals, and reports total: 0 with no error. Serving it would
// tell an agent "this stack tracks nothing" when the truth is "the
// server was given the wrong path".
//
// The discriminator is `.ubx/`, not `ledger/`. Both of ubx's own
// legitimate zero-resource shapes have it and only one has ledger/:
// `ubx init` writes .ubx/config.hcl and no ledger/ at all (ledger/ is
// created lazily on the first accept), while a ledger built by
// `ubx accept --ledger-dir` gets .ubx/ledger.lock, .ubx/salt and
// ledger/ but no config file of its own.
//
// The result is absolute, and that is load-bearing rather than tidiness:
// the config cascade it feeds (loadConfigFromDir) walks UPWARD from its
// start directory, and filepath.Dir(".") is "." -- so a relative start
// would stop dead at the first directory and never see a parent's
// config. It is also what a $cross target is compared against
// (servedStacks.ledgerScope).
func resolveStackRoot(v string) (string, error) {
	expanded, err := expandTilde(v)
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", expanded, err)
	}
	info, statErr := os.Stat(filepath.Join(dir, ".ubx"))
	if statErr == nil && info.IsDir() {
		return dir, nil
	}
	return "", fmt.Errorf("%s is not a ubx root: it holds no .ubx/ directory. A ubx root is a directory `ubx init` (or `ubx accept --ledger-dir`) has written .ubx/ into; check the path, or initialize that directory first", dir)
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

// Every tool handler below returns `any` as its output type, not the
// concrete *whyJSON/*statusJSON/*scanJSON type -- confirmed necessary,
// not a stylistic choice: mcp.AddTool auto-generates and validates an
// output JSON Schema from the Out type via reflection, and every one of
// these payloads embeds *core.Proposal, which uses json.RawMessage
// extensively (CostDelta.MonthlyUSD, Modification.Before/After,
// ResolutionInput.Lookup, ...) for canonical-JSON encoding
// (ubiquex-knowledge/docs/engine/schema.md's hashing rules). json.RawMessage is a []byte under
// the hood, which the schema generator infers as a JSON "array" -- but
// the real value at runtime is arbitrary JSON (an object, in the lookup
// case), which then fails the generator's own output validation with a
// real, reproducible error ("type: ...has type \"object\", want one of
// \"null, array\""), caught by actually calling the tool end-to-end
// (`session.CallTool`) during this session's own testing, not assumed
// safe from the type signature alone. `Out any` (per AddTool's own doc
// comment: "if the output type is 'any', no output schema is generated")
// skips that broken inference entirely; the payload is still returned
// as structured JSON content exactly as before, just unvalidated against
// a schema that couldn't correctly describe canonical-JSON's own
// "anything, by design" fields in the first place.

// --- ubx_why ---

type whyToolInput struct {
	Query string `json:"query" jsonschema:"a resource address (<stack>.<type>.<name>) or a 64-character-hex proposal ID. A resource address returns its FULL history (every adoption and drift, newest first); a proposal ID returns one specific decision in detail, including attribution (who/when/from where) and every changed attribute."`
	Stack string `json:"stack,omitempty" jsonschema:"for a proposal-id query, the served stack whose ledger holds it, as the stacks tool lists it. A resource-address query names its own stack, which must be served"`
}

func registerWhyTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "ubx_why",
		Description: "Explain who changed an infrastructure resource, when, and why -- or replay a resource's " +
			"entire recorded history. ubx's ledger records every adoption and every detected drift as a proposal, " +
			"each with a best-effort attribution (the IAM/GCP/Kubernetes identity, event, and timestamp responsible, " +
			"when it could be determined) and the exact attributes that changed. Reach for this whenever asked " +
			"\"who changed X\", \"when did Y change\", or \"why does Z look like this\" for infrastructure ubx " +
			"already tracks. A sensitive attribute (a password, a key) is never returned as real material -- only " +
			"a salted fingerprint (see the \"$redacted\" shape), so you can report that it changed without ever " +
			"seeing what it changed to.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in whyToolInput) (*mcp.CallToolResult, any, error) {
		stack := in.Stack
		if !proposalIDPattern.MatchString(in.Query) {
			addr, ok := core.ParseAddress(in.Query)
			if !ok {
				return nil, nil, fmt.Errorf("ubx_why: %q is not a valid proposal ID (64-char hex) or resource address (<stack>.<type>.<name>)", in.Query)
			}
			// An address names its own stack, and that stack has to be
			// served; the stack argument does not override it.
			stack = addr.Stack
		}
		st, err := served.get(stack)
		if err != nil {
			return nil, nil, fmt.Errorf("ubx_why: %w", err)
		}
		payload, err := computeWhyJSON(ctx, st.Cfg, st.Root, st.Name, in.Query)
		if err != nil {
			return nil, nil, err
		}
		return nil, payload, nil
	})
}

// --- ubx_status ---

type statusToolInput struct {
	Stack           string `json:"stack,omitempty" jsonschema:"a served stack name, as the stacks tool lists it (required)"`
	Drift           bool   `json:"drift,omitempty" jsonschema:"also read each resource's current live state and classify it clean/drifted/unreadable (requires provider identity below); false (the default) is ledger-only -- fast, no credentials needed, reports what the ledger last recorded without checking whether it's still true"`
	ProviderPath    string `json:"provider_path,omitempty" jsonschema:"path to a provider binary already on disk (mutually exclusive with source; only used when drift is true)"`
	Source          string `json:"source,omitempty" jsonschema:"provider registry source, e.g. hashicorp/aws or hashicorp/kubernetes (mutually exclusive with provider_path; requires provider_version; only used when drift is true)"`
	ProviderVersion string `json:"provider_version,omitempty" jsonschema:"explicit provider version to acquire, e.g. 6.54.0 (required with source)"`
	ProviderConfig  string `json:"provider_config,omitempty" jsonschema:"JSON object configuring the provider, e.g. {\"region\":\"us-east-1\"} (only used when drift is true)"`
}

func registerStatusTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "ubx_status",
		Description: "Report what a stack tracks RIGHT NOW: every resource currently in its ledger's folded " +
			"state, with address, kind, and when it was accepted, optionally checked against live state. Reach " +
			"for this to answer \"what does ubx track\", \"what's the current fleet\", or (with drift=true and " +
			"provider identity supplied) \"has anything drifted since we last recorded it\". This is the CURRENT " +
			"state, not the history: a resource that was created and later destroyed is gone from it while its " +
			"proposals remain in the ledger permanently, so zero resources does NOT mean the ledger is empty. " +
			"The summary's proposals_total says how many proposals the chain holds for the stack asked about; " +
			"if that is above zero and " +
			"resources is empty, call ubx_history to see what happened. Ledger-only mode (the default) is " +
			"instant and needs no credentials; drift mode makes a real read against live infrastructure and " +
			"needs the same provider identity ubx_scan does. A resource this tool can't read live state for is " +
			"reported \"unreadable\" with a reason, not silently dropped -- the walk always covers every " +
			"resource.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in statusToolInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(in.Stack)
		if err != nil {
			return nil, nil, fmt.Errorf("ubx_status: %w", err)
		}
		cfg := st.Cfg
		providerPath, source, providerVersion := in.ProviderPath, in.Source, in.ProviderVersion
		if providerPath == "" && source == "" {
			switch {
			case cfg.Provider.Path != "":
				providerPath = cfg.Provider.Path
			case cfg.Provider.Source != "":
				source = cfg.Provider.Source
				if providerVersion == "" {
					providerVersion = cfg.Provider.Version
				}
			}
		}
		providerConfig := in.ProviderConfig
		if providerConfig == "" && len(cfg.ProviderConfig) > 0 {
			b, err := providerConfigJSON(cfg.ProviderConfig)
			if err != nil {
				return nil, nil, fmt.Errorf("ubx_status: %w", err)
			}
			providerConfig = b
		}

		payload, err := computeStatusJSON(ctx, statusJSONOptions{
			Config:          cfg,
			LedgerDir:       st.Root,
			Stack:           st.Name,
			Drift:           in.Drift,
			ProviderPath:    providerPath,
			Source:          source,
			ProviderVersion: providerVersion,
			ProviderConfig:  providerConfig,
		})
		if err != nil {
			return nil, nil, err
		}
		return nil, payload, nil
	})
}

// --- ubx_history ---

type historyToolInput struct {
	Stack string `json:"stack,omitempty" jsonschema:"a served stack name, as the stacks tool lists it (required)"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many proposals to return, newest first (default 50, maximum 500). The response always reports total (how many the chain actually holds) and truncated, so a shortened list is never mistaken for a complete history"`
}

func registerHistoryTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "ubx_history",
		Description: "List what has actually HAPPENED in a stack: every proposal in its ledger, newest first, " +
			"with each one's kind, summary, blast radius, who accepted it and when. Reach for this to answer " +
			"\"what has happened here\", \"what has been done to this stack\", or any question about the past " +
			"rather than the present. This is the tool to use when ubx_status returns no resources but you have " +
			"not established that the ledger is empty: status reports the CURRENT state, and a resource that was " +
			"created and later destroyed leaves nothing in it while its proposals remain in the history " +
			"permanently. Returns proposal IDs, each of which ubx_why takes directly for the full detail of one " +
			"decision. Ledger-only and instant: no provider, no credentials, no network.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in historyToolInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(in.Stack)
		if err != nil {
			return nil, nil, fmt.Errorf("ubx_history: %w", err)
		}
		payload, err := computeHistoryJSON(ctx, historyJSONOptions{
			Config:    st.Cfg,
			LedgerDir: st.Root,
			Stack:     st.Name,
			Limit:     historyToolLimit(in.Limit),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("ubx_history: %w", err)
		}
		return nil, payload, nil
	})
}

// historyToolLimit applies ubx_history's own default and ceiling.
//
// A real default rather than "everything": a long-lived ledger's whole
// chain dumped into a model's context is an unbounded cost, and the
// answer to "what has happened here" is almost always in the recent
// end. A ceiling as well as a default, because a caller asking for
// 100000 is not making an informed choice about context budget, and the
// payload's own total/truncated fields mean a capped answer still says
// how much history it did not return. Zero or negative means unset, not
// unlimited: unlimited is not on the menu here at all.
func historyToolLimit(requested int) int {
	const (
		defaultLimit = 50
		maxLimit     = 500
	)
	switch {
	case requested <= 0:
		return defaultLimit
	case requested > maxLimit:
		return maxLimit
	default:
		return requested
	}
}

// --- ubx_scan ---

// scanToolInput has no out parameter (UBI-321). It had one, which wrote
// the generated proposal to any path the model named, with no limit to
// the stack root or anywhere else. On the CLI, --out is a path a human
// typed; here the path and much of the content come from the model, so
// it was an arbitrary file write on a tool described as read-only. The
// proposal is returned inline, so nothing was lost by removing it. The
// MCP SDK refuses an argument the schema does not name, so a call that
// still sends out is refused before the handler runs and writes nothing.
type scanToolInput struct {
	Stack           string `json:"stack" jsonschema:"the served stack the resource belongs to, as the stacks tool lists it"`
	Type            string `json:"type" jsonschema:"resource type, e.g. aws_s3_bucket, google_pubsub_topic, kubernetes_secret_v1, helm_release"`
	Name            string `json:"name" jsonschema:"resource name within the stack"`
	Lookup          string `json:"lookup" jsonschema:"JSON object identifying the resource to the provider. The shape is PER RESOURCE TYPE and is often not \"id\": an aws_sqs_queue is identified by queue_url. Guessing wrong is the common failure; the error names the attributes this provider expects, so read it rather than trying another guess."`
	ProviderPath    string `json:"provider_path,omitempty" jsonschema:"path to a provider binary already on disk (mutually exclusive with source)"`
	Source          string `json:"source,omitempty" jsonschema:"provider registry source, e.g. hashicorp/aws (mutually exclusive with provider_path; requires provider_version)"`
	ProviderVersion string `json:"provider_version,omitempty" jsonschema:"explicit provider version to acquire, e.g. 6.54.0 (required with source; no \"latest\" resolution)"`
	ProviderConfig  string `json:"provider_config,omitempty" jsonschema:"JSON object configuring the provider, e.g. {\"region\":\"us-east-1\"}"`
	NoAttribution   bool   `json:"no_attribution,omitempty" jsonschema:"skip best-effort attribution (CloudTrail/GCP Cloud Audit Logs/EKS audit logs) for a drift finding"`
	Propose         string `json:"propose,omitempty" jsonschema:"on drift, which resolution(s) to generate: adopt (record the new reality, default), revert (propose restoring the ledger's prior value), or both. No effect on a never-before-seen resource, which always generates an adoption"`
}

func registerScanTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "ubx_scan",
		Description: "Read one resource's LIVE state from its real provider (cloud API or cluster) and compare it " +
			"against what the ledger last recorded, classifying it new/drifted/unchanged. This makes a real network " +
			"read against live infrastructure, and it never ships or accepts anything and never adds a proposal to " +
			"the ledger. It does write one thing to the stack: the ledger's salt, created on first use if the stack " +
			"has none (on a git store, .ubx/salt and a .gitignore line). On a new or drifted resource it returns the " +
			"generated proposal inline (the exact JSON ubx accept would later sign, if a human decides to) -- " +
			"reach for this to answer \"has this resource changed\", \"what would ubx propose if I scanned this " +
			"right now\", or to onboard a resource ubx has never seen. A Sensitive-flagged attribute (a password, " +
			"a key, a rendered Helm manifest that might carry one) is never returned as real material, only a " +
			"salted fingerprint.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scanToolInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(in.Stack)
		if err != nil {
			return nil, nil, fmt.Errorf("ubx_scan: %w", err)
		}
		cfg, stack := st.Cfg, st.Name
		providerPath, source, providerVersion := in.ProviderPath, in.Source, in.ProviderVersion
		if providerPath == "" && source == "" {
			switch {
			case cfg.Provider.Path != "":
				providerPath = cfg.Provider.Path
			case cfg.Provider.Source != "":
				source = cfg.Provider.Source
				if providerVersion == "" {
					providerVersion = cfg.Provider.Version
				}
			}
		}
		providerConfig := in.ProviderConfig
		if providerConfig == "" && len(cfg.ProviderConfig) > 0 {
			b, err := providerConfigJSON(cfg.ProviderConfig)
			if err != nil {
				return nil, nil, fmt.Errorf("ubx_scan: %w", err)
			}
			providerConfig = b
		}
		if providerConfig == "" {
			providerConfig = "{}"
		}
		lookup := in.Lookup
		if lookup == "" {
			lookup = "{}"
		}
		if in.Type == "" || in.Name == "" {
			return nil, nil, fmt.Errorf("ubx_scan: stack, type, and name are all required")
		}

		payload, err := computeScanJSON(ctx, scanJSONOptions{
			Config:          cfg,
			Stack:           stack,
			ResourceType:    in.Type,
			ResourceName:    in.Name,
			Lookup:          lookup,
			ProviderPath:    providerPath,
			Source:          source,
			ProviderVersion: providerVersion,
			ProviderConfig:  providerConfig,
			LedgerDir:       st.Root,
			NoAttribution:   in.NoAttribution,
			Propose:         in.Propose,
			K8sAudit:        cfg.K8sAudit,
		})
		if err != nil {
			return nil, nil, err
		}
		return nil, payload, nil
	})
}
