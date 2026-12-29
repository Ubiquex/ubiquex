package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// The kinds of the plan tool (UBI-317, ADR 0005). A kind is the one member of
// the input that says how the change is worked out: change has it written
// out, restore takes it from the ledger, reconcile (reconcile.go) from a
// read of the resource, and settings (mcp_plan_settings.go) changes what the
// stack is. What comes after that, from the
// hash to apply, is the same for all of them.

// planInputShape is the input in the words a refusal shows it.
const planInputShape = `{"stack": "<stack>", "summary": "<what the change does>", "change": {"resources": [...], "destroys": [...]}}, ` +
	`or, to take the stack back to what it was at an earlier proposal, {"stack": "<stack>", "summary": "<why>", "restore": {"to": "<proposal id>"}}, ` +
	`or, to keep or undo a change that somebody made outside ubx, {"stack": "<stack>", "summary": "<why>", "reconcile": {"address": "<stack>.<type>.<name>", "action": "keep"|"undo"}}, ` +
	`or, to say which providers and secrets the stack has, {"stack": "<stack>", "summary": "<why>", "settings": ` + settingsInputShape + `}`

type planRestoreInput struct {
	To string `json:"to" jsonschema:"the id of one of this stack's own proposals, or a unique prefix of at least 4 hex characters, as history lists them. Aliases are not accepted"`
}

// planKind works out the change of one call to plan. note is for the agent, about
// how it was worked out.
type planKind func(ctx context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, summary string, opts ...resolver.ResolveOption) (p *core.Proposal, note string, err error)

// kind is the one that in has a member for.
func (in *planToolInput) kind() (planKind, error) {
	if strings.TrimSpace(in.Summary) == "" {
		return nil, errors.New("summary is required: say in a sentence what this does and why. The human reads it as your account of the change")
	}
	var kinds []planKind
	var given []string
	if in.Change != nil {
		given = append(given, "change")
		kinds = append(kinds, func(_ context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, summary string, opts ...resolver.ResolveOption) (*core.Proposal, string, error) {
			p, err := planChange(l, st, providers, in.Change, summary, opts...)
			return p, "", err
		})
	}
	if in.Restore != nil {
		given = append(given, "restore")
		kinds = append(kinds, func(_ context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, summary string, opts ...resolver.ResolveOption) (*core.Proposal, string, error) {
			p, err := planRestore(l, st, providers, in.Restore.To, summary, opts...)
			return p, "", err
		})
	}
	if in.Reconcile != nil {
		given = append(given, "reconcile")
		if a := in.Reconcile.Action; a != core.ReconcileKeep && a != core.ReconcileUndo {
			return nil, fmt.Errorf("reconcile.action is keep or undo, got %q. The call is %s", a, planInputShape)
		}
		kinds = append(kinds, func(ctx context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, summary string, opts ...resolver.ResolveOption) (*core.Proposal, string, error) {
			return planReconcile(ctx, l, st, providers, in.Reconcile, summary, opts...)
		})
	}
	if in.Settings != nil {
		given = append(given, "settings")
		kinds = append(kinds, func(ctx context.Context, l *core.Ledger, st *stackInCall, _ []resolver.DeclaredProvider, summary string, _ ...resolver.ResolveOption) (*core.Proposal, string, error) {
			p, notes, err := planSettings(ctx, l, st.Name, st.set.askVersionsFor, in.Settings, summary)
			return p, forAgent(notes), err
		})
	}
	switch len(given) {
	case 1:
		return kinds[0], nil
	case 0:
		return nil, errors.New("nothing says what to plan: give exactly one of change, restore, reconcile and settings. The call is " + planInputShape)
	}
	last := len(given) - 1
	return nil, fmt.Errorf("%s and %s were given, and a plan is only one of them. The call is %s", strings.Join(given[:last], ", "), given[last], planInputShape)
}

// refuseOldPlanInput answers a call that still has plan's input from before
// UBI-317 with the new one. Without it, the tool's schema would refuse the
// call first, and only say what is missing.
func refuseOldPlanInput(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
		if method != "tools/call" || !ok || params.Name != "plan" {
			return next(ctx, method, req)
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args["intent"] == nil {
			return next(ctx, method, req)
		}
		var res mcp.CallToolResult
		res.SetError(errors.New("plan does not take intent any more. What was in intent goes into change, and its summary goes beside stack. The call is " + planInputShape))
		return &res, nil
	}
}

// planChange is the kind that has the change written out.
func planChange(l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, change map[string]any, summary string, opts ...resolver.ResolveOption) (*core.Proposal, error) {
	intent, err := intentFromTool(change, st.Name)
	if err != nil {
		return nil, err
	}
	intent.Intent.Summary = summary
	// The call `ubx plan`, `ubx resolve` and `ubx promote` make before
	// Resolve (UBI-329). Resolve does not read Overrides, so without
	// this an agent's override was decoded and dropped, and the human
	// approved a proposal without it. It runs before Resolve's
	// WithLedgerScope pre-pass, which reads only the resources' merged
	// config, so a $cross an override brings in is checked against
	// the served set like any other. An override naming another
	// stack, or a resource the change does not name, is refused.
	if err := resolver.ApplyOverrides(intent); err != nil {
		return nil, err
	}
	dependents, err := knownDependentsFor(st.Cfg, nil)
	if err != nil {
		return nil, err
	}
	p, err := resolver.Resolve(l, providers, intent, dependents, opts...)
	if errors.Is(err, resolver.ErrDestroyOutsideStack) {
		return nil, fmt.Errorf("%w. Served stacks: %s. To destroy a served stack's resource, call plan with that stack", err, strings.Join(st.set.names(), ", "))
	}
	return p, err
}

// planRestore is the kind that takes the stack back to what it was.
func planRestore(l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, to, summary string, opts ...resolver.ResolveOption) (*core.Proposal, error) {
	target, err := restoreTarget(l, st.Name, to)
	if err != nil {
		return nil, err
	}
	dependents, err := knownDependentsFor(st.Cfg, nil)
	if err != nil {
		return nil, err
	}
	p, left, err := resolver.Restore(l, providers, target, summary, dependents, opts...)
	if err != nil {
		return nil, fmt.Errorf("restore to %s: %w", target.ID, err)
	}
	if len(p.Delta.Creates)+len(p.Delta.Modifies)+len(p.Delta.Destroys) == 0 {
		return nil, nothingToRestore(st.Name, target.ID, left)
	}
	return p, nil
}

// restoreTarget is the proposal of stack that to names. One that is another
// stack's and one that is nobody's get the same answer. A name
// that somebody gave a proposal, as an older ubx let them, is never looked up.
func restoreTarget(l *core.Ledger, stack, to string) (*core.Proposal, error) {
	ref := strings.ToLower(strings.TrimSpace(to))
	const takes = "restore.to is the id of a proposal in this stack's ledger, or a unique prefix of one, as history lists them. Aliases are not accepted"
	if len(ref) < minRefLen {
		return nil, fmt.Errorf("%w: %q has fewer than %d characters. %s", ErrRefTooShort, to, minRefLen, takes)
	}
	chain, err := l.Chain()
	if err != nil {
		return nil, err
	}
	var found []*core.Proposal
	for _, p := range ownProposals(chain, stack) {
		if strings.HasPrefix(p.ID, ref) {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return nil, fmt.Errorf("%w: stack %s has no proposal %s. %s", ErrRefNotFound, stack, to, takes)
	}
	ids := make([]string, len(found))
	for i, p := range found {
		ids[i] = p.ID
	}
	slices.Sort(ids)
	return nil, fmt.Errorf("%w: %q matches %d proposals (%s). Give more characters", ErrRefAmbiguous, to, len(ids), strings.Join(ids, ", "))
}

// planNothingJSON is plan's answer when there is nothing to plan.
type planNothingJSON struct {
	Format        int    `json:"format"`
	Stack         string `json:"stack"`
	NothingToPlan bool   `json:"nothing_to_plan"`
	Next          string `json:"next"`
}

func nothingToRestore(stack, to string, left []core.ResolutionInput) error {
	return &errNothingToPlan{"No plan was made: by its ledger, stack " + stack + " is already what it was at proposal " + to + ", so there is nothing to approve or apply. " +
		notRestoredNext(left) + "This is what the ledger says. To find out whether somebody has changed the infrastructure by hand, call scan."}
}

// notRestoredNext tells the agent what a restore does not put back, and what
// it puts back although it is of a resource that is gone.
func notRestoredNext(inputs []core.ResolutionInput) string {
	var each []string
	for _, in := range inputs {
		if in.IsNotRestored() {
			each = append(each, in.Resource+": "+in.From+" ("+core.WhyNotRestored(in.Status)+")")
		}
	}
	next := ""
	if len(each) > 0 {
		next = "Tell the human that these attributes are not put back to what they were: " + strings.Join(each, "; ") + ". "
	}
	for _, in := range inputs {
		if says, ok := in.SettingsKeptSays(); ok {
			next += "Tell the human: " + says + " "
		}
	}
	if old := oldValues(inputs); len(old) > 0 {
		next += "Tell the human before they approve: " + strings.Join(old, "; ") + ". " + core.WhyOldValue + ". "
	}
	return next
}

// oldValues is what a person reads about each value that a restore takes from
// what another resource had then, without knowing that it came from there.
func oldValues(inputs []core.ResolutionInput) []string {
	var each []string
	for _, in := range inputs {
		if says, ok := in.OldValueSays(); ok {
			each = append(each, in.Resource+": "+in.From+": "+says)
		}
	}
	return each
}
