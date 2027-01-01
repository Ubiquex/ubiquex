package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// The two change tools (UBI-295): plan proposes, apply ships what a human
// already approved. Neither creates an acceptance, and no tool does. The
// agent's only route to a shipped change runs through approval.Channel,
// where a human approves on a page the agent cannot drive. Absence is the
// gate: there is no approve tool to misconfigure, guard or leak a token
// for. apply refuses until the ledger holds an acceptance for the exact
// hash plan returned, and its refusal is written for the agent to relay
// to a human.

// noChannelError is what plan and apply say on a server that serves no
// stacks, and so started no approval page.
var noChannelError = errors.New("this server serves no stacks, so nothing can be planned or applied. It has to be started with `ubx mcp --serve <directory>`, once per stack; ask the person who configured it to add one")

// pendingLookup is the approval page's view of the served stacks: a
// pending proposal is one plan made in this running server (mcp_plans.go), and
// an approved one is the ledger's own entry. A declined one is remembered
// beside the plans. .ubx/plans/ is never read, so a
// hash this server did not make is not pending whether or not a file is
// there for it (ADR 0012). Every check `ubx ship` runs on a plan before its
// approval runs here before a human is asked to approve, so a page can
// never offer something that could not then ship.
func pendingLookup(served *servedStacks) approval.Lookup {
	return func(ctx context.Context, stack, hash string) (*approval.Pending, error) {
		st, err := served.find(ctx, stack)
		if err != nil {
			return nil, err
		}
		if st == nil {
			return nil, fmt.Errorf("stack %s is not served here: %w", stack, approval.ErrNotPending)
		}
		ledger, closeLedger, err := st.openLedger(ctx)
		if err != nil {
			return nil, err
		}
		if p, err := ledger.Read(hash); err == nil {
			pending := &approval.Pending{Ledger: ledger, Close: closeLedger, Accepted: p, Awaited: st.waits.awaited(hash)}
			if p.Kind == core.KindSettings {
				if pending.Effect, err = settingsInEffect(ledger, p); err != nil {
					closeLedger()
					return nil, err
				}
			}
			return pending, nil
		} else if !errors.Is(err, core.ErrProposalNotFound) {
			closeLedger()
			return nil, err
		}
		draft, ok, err := st.waitingPlan(ctx, hash)
		if err != nil {
			closeLedger()
			return nil, err
		}
		if !ok {
			d, err := st.answerTo(ctx, hash)
			if err == nil && d != nil {
				return &approval.Pending{Ledger: ledger, Close: closeLedger, Declined: d, Awaited: st.waits.awaited(hash)}, nil
			}
			closeLedger()
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("stack %s, plan %s: %w", stack, hash, approval.ErrNotPending)
		}
		now, err := st.inCall(ledger)
		if err == nil {
			err = checkPendingPlan(ledger, draft, now, hash)
		}
		if err != nil {
			closeLedger()
			return nil, err
		}
		return &approval.Pending{Ledger: ledger, Close: closeLedger, Draft: draft, Awaited: st.waits.awaited(hash), Shown: func() { st.waits.opened(hash) }, Recheck: func(ctx context.Context, l *core.Ledger) error {
			now, err := st.inCall(l)
			if err != nil {
				return err
			}
			return recheckReconcile(ctx, l, now.Cfg, now.secrets(), draft)
		}}, nil
	}
}

// checkPendingPlan is what a plan must satisfy before anyone is asked to
// approve it, once waitingPlan has found that it is the stack's and hashes to
// the name it is kept under: its cross-stack pins are still fresh, and its
// delta forms a dependency graph. The same checks, in the same order, as
// `ubx ship`'s own resolveAndValidatePlan and ValidateChangeGraph, with three
// more. A create, modify or destroy of another stack's address is refused (UBI-331),
// before any other ledger is opened. A pin naming a ledger outside the
// served set is refused without that ledger being opened (ADR 0010). So is
// a plan that would put credentials in the ledger (UBI-340).
//
// A plan that says something about a resource it changes or destroys, as
// it is now, that the ledger does not is refused wherever a plan can be
// accepted (UBI-345), and so is a change that creates what is already live
// or states what it creates (UBI-346), or that has two entries for one
// address (UBI-348).
//
// The page only gets plans this server made, and plan makes none that fails
// the checks on the plan alone. They stay as a second line (ADR 0012).
func checkPendingPlan(ledger *core.Ledger, draft *core.Proposal, st *stackInCall, hash string) error {
	if err := draft.CheckOwnStack(); err != nil {
		return fmt.Errorf("plan %s cannot be approved: %w. Ask the agent to plan the change again", hash, err)
	}
	if err := draft.CheckNoCredentials(); err != nil {
		return fmt.Errorf("plan %s: %w", hash, err)
	}
	if err := resolver.VerifyPinsWithin(draft, st.set.ledgerScope()); err != nil {
		return err
	}
	if err := ledger.VerifyPlan(draft, st.providers()); err != nil {
		return fmt.Errorf("plan %s cannot be approved: %w", hash, err)
	}
	return executor.ValidateChangeGraph(draft)
}

// --- plan ---

type planToolInput struct {
	Stack     string              `json:"stack" jsonschema:"a stack name, as the stacks tool lists it. For a new stack without one, the name that it gets"`
	Summary   string              `json:"summary" jsonschema:"what the change does and why, in a sentence. The human reads it as your account of the change, which nothing checks"`
	Change    map[string]any      `json:"change,omitempty" jsonschema:"a change that you write out: {\"resources\": [{\"type\": \"<type>\", \"name\": \"<name>\", \"op\": \"create\"|\"modify\", \"config\": {...}}], \"destroys\": [\"<stack>.<type>.<name>\"], \"overrides\": [{\"address\": \"<stack>.<type>.<name>\", \"config\": {...}}]}; an override replaces top-level config attributes of a resource this same change names, and is applied before anything resolves. It is an ubx:intent/v1 document without its summary; stack, kind and schema_version are filled in. Use the schema tool for what config a type takes, and state for a modify's current values. Give one of change, restore, reconcile and settings"`
	Restore   *planRestoreInput   `json:"restore,omitempty" jsonschema:"takes the stack back to what its ledger had at an earlier proposal. Give one of change, restore, reconcile and settings"`
	Settings  map[string]any      `json:"settings,omitempty" jsonschema:"changes what the stack is: its providers, the names of its secrets, the ledgers of the stacks that depend on it (known_dependents), and where its Kubernetes audit log is. Name only what changes: {\"providers\": {\"aws\": {\"config\": {\"region\": \"eu-west-1\"}}, \"kubernetes\": {\"config\": {\"server\": \"https://10.0.0.1\"}}, \"acme/widgets\": {\"version\": \"1.6.0\"}, \"acme/old\": null}, \"secrets\": {\"add\": [\"db_password\"], \"remove\": []}, \"known_dependents\": {\"add\": [], \"remove\": []}, \"k8s_audit\": {\"cluster\": \"prod\", \"region\": \"eu-west-1\"}}. A provider with a / in its name is one of Terraform's, by its publisher and name. One without is one of ubx's own. null takes a provider or k8s_audit away. Give one of change, restore, reconcile and settings"`
	Reconcile *planReconcileInput `json:"reconcile,omitempty" jsonschema:"keeps or undoes what somebody changed outside ubx in one resource, as scan reports it. Give one of change, restore, reconcile and settings"`
}

type planJSON struct {
	Format       int    `json:"format"`
	Stack        string `json:"stack"`
	ProposalHash string `json:"proposal_hash"`
	// Kind is the proposal's, as the ledger has it. It is not the member of
	// the input: a restore is a change, and a reconcile a drift_adopt, a
	// drift_revert or, for a resource that is gone, a change.
	Kind        core.ProposalKind `json:"kind"`
	ApprovalURL string            `json:"approval_url"`
	BlastRadius core.BlastRadius  `json:"blast_radius"`
	// UnappliedChanges is the approved changes to an address this plan
	// changes too, which no apply has completed.
	UnappliedChanges []core.UnappliedChange `json:"unapplied_changes,omitempty"`
	// SecretsNotSet is the declared secrets this plan needs that have no
	// value in this server's environment now.
	SecretsNotSet []string `json:"secrets_not_set,omitempty"`
	// SecretsNotSetMaybeNeeded is the others without one that it needs only
	// if the provider does not return what it leaves as it is.
	SecretsNotSetMaybeNeeded []string `json:"secrets_not_set_maybe_needed,omitempty"`
	// DroppedPlans is the waiting plans that made room for this one.
	DroppedPlans []string `json:"dropped_plans,omitempty"`
	Next         string   `json:"next"`
	Render       string   `json:"render"`
	// RenderOmitted says that Render isn't there because it is too long, and
	// Resources is what the plan changes then, as far as that fits.
	RenderOmitted string   `json:"render_omitted,omitempty"`
	Resources     []string `json:"resources,omitempty"`
	// UnappliedOmitted is how many of UnappliedChanges did not fit.
	UnappliedOmitted int `json:"unapplied_changes_omitted,omitempty"`

	sets []proposalTarget
}

// planToolDescription is what the model knows about what plan does. Its
// claims are listed, each with the test behind it, in
// TestMCP_DescriptionClaimsAreTested (UBI-322).
var planToolDescription = "Propose a change to a served stack. This is the one place to propose anything. Give exactly one of change, which you write out, restore, which goes back to an earlier proposal, reconcile, which settles a difference that somebody made outside ubx, and settings, which says what the stack is: its providers, the names of its secrets, the ledgers of the stacks that depend on it, and where its Kubernetes audit log is. " +
	"It is resolved against the stack's ledger and provider schema, with the stack's settings as they are when you call: if other ones are approved before the plan is, it can't be approved any more, and has to be planned again. " +
	"The tool keeps the result in this server's memory as a pending plan. It also writes a copy to the stack's .ubx/plans/ directory, named by its proposal_hash, " +
	"for people and for `ubx ship`, but not of the first settings of a new stack, whose directory stays empty until they are approved. It drops this stack's other pending plans and plan files that the ledger has moved past, because those can never be approved. " +
	"It returns the proposal_hash and an approval_url. " +
	"The approval page offers only plans this tool made in this running server, and never reads the plan files: changing or adding one there changes nothing on the page. " +
	"A waiting plan is lost when this server stops, and then has to be planned again. A plan that was approved is in the ledger and is not lost. " +
	"The page says so if an apply is waiting for the answer when the human opens it. " +
	"The human can also decline a plan on that page, with a reason or without. It can't be approved after that, its copy in .ubx/plans/ is removed, and nothing about it goes into the ledger: apply and why say that it was declined and give the reason. " +
	"This server remembers the last 20 plans of a stack that were declined, and forgets them when it stops. " +
	"You can plan a declined change again. It is a new plan with its own proposal_hash, and if it is the same change with the same summary, next says that it was declined before and why. " +
	fmt.Sprintf("At most %d plans of a stack wait at once: one more drops the oldest from the approval page, and dropped_plans and next name it. ", maxWaitingPlans) +
	"If a change that was approved and not applied yet creates, modifies or destroys a resource this plan touches too, unapplied_changes and next name that proposal and what it does. The plan is made all the same, and once one of the two is applied the other is refused. " +
	"If an earlier create of an address this plan creates may have gone through, next and the approval page say so and name that proposal, because the human has to look for the resource before approving. " +
	"In a modify, an attribute that you leave out stays as it is if schema marks it computed, at every depth, and is taken out if not. null takes out either. " +
	"A key of a map that a change has set is taken out if you leave it out. A list has the elements you write, and one you leave out is gone. render shows all that is taken out. If something that a change had set stays, render and next name it. " +
	"plan asks the provider about each modify. One that the provider refuses, or can only make with a new resource, is refused and names the attributes: plan the destroy, and after its apply the create, which are two approvals. " +
	"No secret is read for that but one that the provider's own settings need. If the provider can't be asked, the plan is made all the same, and render and next say so. " +
	"A sensitive attribute is set by naming a secret that the stack's settings declare: {\"$secret\": {\"name\": \"...\"}}. The schema tool lists the names. To have another one, propose it with settings; its value comes from the environment of this server, from UBX_SECRET_<NAME>, and only a person can put it there. " +
	"A value written into a sensitive attribute is refused, at any depth and also inside a JSON string, and the refusal names the attribute and does not repeat the value. So is a name the stack does not declare. " +
	"This tool does not return or keep a secret's value, only its name. If one has no value in this server's environment, secrets_not_set and next say so: apply would refuse the plan. That includes a secret that the settings of one of the stack's providers refer to. " +
	"A sensitive attribute that a modify leaves as it is may have to be sent again, because some providers never return it and would clear it. render says under the modify which secret that is, and the human approves it. " +
	"If one of those has no value here, secrets_not_set_maybe_needed and next say so. Apply then refuses only a resource that turns out to need it. " +
	"If an attribute keeps its secret's name and only the value behind the name has changed, the plan cannot see that and has no change for it. " +
	"To use an attribute of another resource of the stack, write this in place of the value: " + resolver.RefForm + ". For one of another served stack: " + crossExample + ", with the ledger that stacks returns. " +
	"To have one inside a text, write the parts: " + resolver.JoinForm + ". They are put together with nothing in between, and if all of them are known already, the plan has the finished text. " +
	"A part is a text, a $ref or a $cross, and what it refers to has to be a text, a number or a boolean. A secret or a sensitive attribute in it is refused. There are no templates: ${...} in a text is sent as it is, and refused if it names an attribute of a resource of the stack. " +
	"A $ref can also be the attribute alone, {\"$ref\": \"<stack>.<type>.<name>.<attribute>\"}, if a resource of the stack has it, or gets it with this change. " +
	"What looks like one of these and is not in this form is refused, and the refusal lists all of them. A $ref of an OpenAPI or JSON Schema document, such as \"#/components/schemas/Pet\", goes to the provider unchanged. " +
	"A $ref to a sensitive attribute is refused: set both from the same declared secret. " +
	"render says next to a value that was taken with $ref which attribute of which resource it came from, and the ledger keeps that. It is never guessed from two values being equal. " +
	"A destroy waits until what refers to the resource is destroyed, or changed so that it does not refer to it. " +
	"If something in the stack that the change leaves alone would refer to nothing after a destroy, the plan is refused and names it and the attribute. Destroy it too, or modify it in the same change. " +
	"A depends_on counts as well, until one of the two is destroyed or a change that destroys the one modifies the other. " +
	"This goes by what the ledger recorded, so a value that was typed instead of taken with $ref does not count. " +
	"A depends_on on a resource that is there already is recorded too, and render says so under the one that needs it. " +
	"If a resource that a value was taken from with $ref, or that a depends_on names, is destroyed after the plan was made, or has another value there, the plan is refused at approval and by apply. " +
	"restore takes the stack back to what its ledger had at restore.to: what was there then and is gone is created, what differs is modified, and what was added since is destroyed. " +
	"restore.to is one of this stack's own proposals, by its id or a unique prefix of it. Another stack's id is refused in the same words as one that does not exist. " +
	"What the stack had then counts only changes that took effect: one that failed or was never applied has no part in it. The ledger's order counts, which is the order of approval: a change approved before restore.to is part of it even if it was applied later. " +
	"The settings of the stack are not restored: it works with the providers that the stack has now, and if the settings have changed since restore.to, render says so. " +
	"A restore needs a declared secret for every sensitive attribute it has to set, because the ledger keeps the name it was set from and never the value. " +
	"If the ledger has no name for all of one, or the stack no longer declares it, the restore is refused and lists every such attribute. The value sent is the one the name has now, which may not be the one it had then. " +
	"A value that the provider chose itself, which no change set, is not put back. render and next list the attributes for which that makes a difference. " +
	"A value that the ledger records as taken from another resource, such as its id, is taken from that resource again if this restore creates it again, and what needs it waits for it. A resource that is still there and had such a value is modified to have the new one. " +
	"If a value equals one that the provider had made for a resource that is created again, and nothing says where it came from, the old value is sent, or left where it is, and render and next name both resources. " +
	"What is destroyed goes before what is created of the same type, because it can have the same name, unless it has to wait for it. Resources that each have to wait for the other can't be restored in one plan: the restore is refused and names them. " +
	"restore does not read live state: it goes from what the ledger has now to what it had then. If a resource was changed by hand, plan does not notice, and apply refuses to touch that one, as for any change. Call scan to find out before. " +
	"A restore that changes nothing says so, with nothing_to_plan, and makes no plan. " +
	"reconcile is for one live resource of the stack that scan reports as drifted or not_found. You give its address and an action, and no values: plan reads the resource itself, with the lookup and through the provider source that the ledger recorded. " +
	"action keep has the ledger record what is there now. The human's approval does that, the resource is not touched, and apply is not needed. " +
	"action undo has an apply put back what the ledger recorded, which overwrites what somebody changed. Nothing has happened until that apply succeeds. " +
	"render has a line for each attribute that differs, with the recorded and the live value, and says which of the two wins. A sensitive one is only said to have changed. " +
	"If nothing differs, it says so, with nothing_to_plan, and makes no plan. " +
	"undo sets a sensitive attribute again from the declared secret that the ledger recorded for it, with the value the name has now. If the ledger has none, undo is refused and names the attribute. " +
	"After keep, a sensitive attribute that somebody changed has a fingerprint in the ledger and no declared secret, so a later change to the resource may have to set it. " +
	"A sensitive attribute that the provider returned no value for is left as the ledger has it, and render and next name it, because nobody knows whether it changed. " +
	"One that scan has state_missing for can be kept and not undone, and a modify of it is refused until then. It can be destroyed as it is. " +
	"For a resource that is gone, keep records it as gone. That one does need apply, which looks again, destroys nothing, and is refused if the resource is there. undo is refused for it, and the refusal says how to create it again in two plans. " +
	"If the resource changes again before the human approves, the approval is refused, and if it changes between the approval and apply, apply is refused. Either says to plan again. " +
	"No plan of this kind can be approved while an apply of the stack runs, except where the ledger is in a remote store, which has no lock for that. " +
	"A new stack begins with settings, and plan takes nothing else for it. If it has no name yet, stack is the name that it gets, and another plan with another name takes the place of this one. " +
	"With settings, say only what changes: what you don't name stays, null takes a provider or k8s_audit away, a provider that is there keeps what you don't name of it, and a config replaces the old one as a whole. " +
	"A provider with a / in its name is one of Terraform's, called by its publisher and name, such as hashicorp/aws. One without is one of ubx's own. " + ownProviders +
	"Both take a config, such as a region. That of ubx's own is checked against the schema of the provider here: a name that isn't there, a wrong type and a setting that has to be said are refused, with what the setting is. That of Terraform's is not checked before the provider is used. " +
	"One of ubx's own declares which hosts it talks to, which environment variables it reads and which settings stay. render has all three for each one, with the names of the variables and never a value, and what is new with another version. It is started with no other variable, and not at all if its schema declares something else than was approved. " +
	"A setting that stays, such as an account, can't be changed or taken out while the stack has resources of that provider. The refusal says how many. " +
	"If you leave out the version of a new provider, the plan has the newest release there is, as an exact version. If you give one that does not exist, the plan is refused and names the newest ones. " +
	"To find that out, plan asks the registry that ubx downloads from, or the releases of ubx's schemas, and only for versions. If the registry can't be asked, a version of one of Terraform's that you give is planned all the same, and next says that nobody checked it. " +
	"Nothing of anybody else's is downloaded or started until a human has approved the settings that have it. For one of ubx's own, plan downloads the schema, which is data, and starts ubx's own program on it to check the settings, with no login. This approval is the one that lets its program run on that machine, so say in summary what each provider is for. " +
	"No setting can name a program on the computer, or say which variable a secret has its value from. A secret in a config is only named, as {\"$secret\": {\"name\": \"...\"}}, and a value written into a setting whose name says that it is a secret is refused and not repeated. " +
	"The approval is all there is to do: the settings count from the next call on. If they are as you ask for already, plan says so, with nothing_to_plan. " +
	"unapplied_changes and next then name the approved changes that apply would refuse with the new settings, because a provider has another version, other settings or is gone, and secrets_not_set the declared secrets without a value here. " +
	"If a provider of the stack can't be loaded, a change that doesn't need it is planned all the same, and next names that provider. A type that it may have is refused, and the refusal names it with the reason. To take a provider out, or give it another version, plan settings: that loads none that the stack has. " +
	"A plan changes the named stack only: a destroy or override naming another stack's address is refused, whether or not that stack is served. " +
	"No infrastructure is changed, nothing is added to the ledger, and no acceptance is created: a human has to open approval_url " +
	whereToOpen + ", and approve it there. You cannot approve it, and no tool can. " +
	"render is exactly what the human will be shown. Tell the human what the change does and give them approval_url first, and then call apply with the same proposal_hash: it waits for their answer, so they don't have to tell you that they approved. " + applyOpens

// planNext is the next string plan returns: what happened, then what the
// agent asks the human to do.
func planNext(st *stackInCall, p *core.Proposal, approvalURL string, pruned int, dropped []string, unapplied []core.UnappliedChange, notSet, maybe []string, note string) string {
	inputs := p.Resolution.Inputs
	removed := ""
	if pruned > 0 {
		removed = fmt.Sprintf(" and %d older plan file(s) for this stack that the ledger had moved past were deleted", pruned)
	}
	noRoom := ""
	if len(dropped) > 0 {
		noRoom = fmt.Sprintf("No more than %d plans of a stack wait at once, so the oldest was dropped and can no longer be approved: %s. ", maxWaitingPlans, strings.Join(dropped, ", "))
	}
	secrets := ""
	if len(notSet) > 0 {
		secrets = "Tell the human before they approve: the plan needs " + withoutValue(notSet) + ". Apply refuses the plan until this server has been restarted with it, and a restart loses a plan that is still waiting. "
	}
	if len(maybe) > 0 {
		secrets += fmt.Sprintf("Tell the human before they approve: this server has no value for %s (%s). %s. ", nameSecrets(maybe), variablesOf(maybe), maybeNeeded)
	}
	after := fmt.Sprintf("Say that first. Then call apply with stack %s and this proposal_hash, without waiting for them to say anything: it waits up to %d seconds for their answer, and applies the change as soon as they approve it.", p.Stack, int(answerWait.Seconds()))
	if p.Kind == core.KindDriftAdopt {
		after = fmt.Sprintf("Say that first. Their approval is all there is to do: the ledger then has what is there now, and nothing has to be applied. "+
			"To hear their answer, call apply with stack %s and this proposal_hash, without waiting for them to say anything: it waits up to %d seconds for it, and then only says that this is recorded.", p.Stack, int(answerWait.Seconds()))
	}
	changed, what := secrets+unappliedNext(unapplied), "the change"
	if p.Kind == core.KindSettings {
		changed, what = st.settingsNext(p, unapplied, notSet), "what the settings change and whose providers they let in"
		after = fmt.Sprintf("Say that first. Their approval is all there is to do: the settings count from then on, and nothing has to be applied. "+
			"To hear their answer, call apply with stack %s and this proposal_hash, without waiting for them to say anything: it waits up to %d seconds for it, and then only says that this is recorded. "+
			"After that, call schema to see what the providers offer, and plan the next change.", p.Stack, int(answerWait.Seconds()))
	}
	saved := "A copy was saved as a file in the stack's .ubx/plans/" + removed + ". "
	if p.FirstSettings() {
		saved = "Nothing is written to the stack's ledger before that. "
	}
	return "The plan is waiting for approval in this server, and is lost if the server stops before then. " + saved + noRoom + changed + earlierCreatesNext(inputs) + notRestoredNext(inputs) + leftOutNext(inputs) + notAskedNext(inputs) + reconcileNext(p) + note + "No infrastructure has been changed and nothing has been approved. Ask the human to open " + approvalURL + " " + whereToOpen + ", " +
		"read " + what + ", and approve it there if it is right, or decline it. You cannot approve it yourself. " + after +
		" " + applyOpens + " If they declined it, apply says so and gives their reason."
}

// renamedNext says that a new stack was to have another name before.
func renamedNext(renamed []string) string {
	if len(renamed) == 0 {
		return ""
	}
	return "These plans gave the new stack another name, and can no longer be approved: " + strings.Join(renamed, ", ") + ". "
}

func registerPlanTool(server *mcp.Server, served *servedStacks, channel approval.Channel) {
	addTool(server, &mcp.Tool{
		Name:        "plan",
		Description: planToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in planToolInput) (any, error) {
		if channel == nil {
			return nil, noChannelError
		}
		if err := in.numbersFrom(req.Params.Arguments); err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		served, err := served.getForPlan(ctx, in.Stack, in.Settings != nil)
		if err != nil {
			return nil, err
		}
		workOut, err := in.kind()
		if err != nil {
			return nil, err
		}

		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		// Before a provider is started for its schema, so a ledger that is
		// refused starts nothing.
		ledger, closeLedger, err := served.openLedger(ctx)
		if err != nil {
			return nil, err
		}
		defer closeLedger()
		st, err := served.inCall(ledger)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		// Settings are planned without one: nobody has approved the providers in
		// them, and those that the stack has are not needed for it.
		started := &startedProviders{secrets: st.secrets()}
		defer started.Close()
		var loaded []stackSchema
		if in.Settings == nil {
			if loaded, err = st.providerSchemas(ctx, started); err != nil {
				return nil, err
			}
		}
		providers := make([]resolver.DeclaredProvider, 0, len(loaded))
		for _, l := range loaded {
			providers = append(providers, l.declared())
		}

		p, note, err := workOut(ctx, ledger, st, providers, in.Summary, resolver.WithLedgerScope(st.set.ledgerScope()), resolveSecrets(st.Cfg))
		var nothing *errNothingToPlan
		if errors.As(err, &nothing) {
			return planNothingJSON{Format: jsonFormatVersion, Stack: st.Name, NothingToPlan: true, Next: nothing.next}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("plan: %w", withReasons(ctx, err, providers))
		}
		if err := checkPlanned(st.Cfg, ledger, p); err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		if err := askAhead(ctx, ledger, st.Cfg, started, st.set.schemas, p); err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		hash, err := core.Hash(p)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		if err := executor.ValidateChangeGraph(p); err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		names, err := secretsIn(p)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		ofProviders, err := secretsOfProviders(st.Cfg)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		if p.Kind.NeedsApply() {
			names = append(names, ofProviders...)
			slices.Sort(names)
			names = slices.Compact(names)
		}
		after := st.Cfg
		if p.Settings != nil {
			after = settingsConfig(st.Name, &p.Settings.After)
			names = after.Secrets
		}
		// Before the plan waits, so that none does whose secrets can't be read.
		notSet, err := secretsWithoutValue(ctx, after, st.set.parts.Secrets, names)
		if err != nil {
			return nil, fmt.Errorf("plan: nothing was planned: %w", err)
		}
		maybe, err := secretsWithoutValue(ctx, st.Cfg, st.set.parts.Secrets, secretsMaybeIn(p, names))
		if err != nil {
			return nil, fmt.Errorf("plan: nothing was planned: %w", err)
		}
		data, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("plan: marshal proposal: %w", err)
		}
		if !p.FirstSettings() { // then nothing is written there yet
			if _, err := writePlanFile(st.at, hash, data); err != nil {
				return nil, fmt.Errorf("plan: %w", err)
			}
		}
		// This is the one place a plan is put where the page looks.
		declinedBefore, dropped, renamed, err := st.set.keepAs(ctx, st, ledger, hash, p, data)
		if err != nil {
			st.removePlanFile(hash)
			return nil, fmt.Errorf("plan: %w", err)
		}
		// The same tidy-up `ubx plan` does: a plan the ledger has moved
		// past can never be approved, so it goes. Never fatal.
		pruned, _ := pruneUnshippablePlans(st.at, ledger, st.Name, hash)

		unapplied, err := ledger.UnappliedChanges(p, st.providers())
		if p.Settings != nil {
			unapplied, err = ledger.StoppedChanges(st.providers(), declaredProviders(after))
		}
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		render, err := core.RenderProposal(p)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		handle, err := channel.Request(st.Name, hash)
		if err != nil {
			return nil, fmt.Errorf("plan: %w", err)
		}
		return planJSON{
			sets:             proposalTargets(p),
			Format:           jsonFormatVersion,
			Stack:            st.Name,
			ProposalHash:     hash,
			Kind:             p.Kind,
			ApprovalURL:      handle.URL,
			BlastRadius:      p.BlastRadius,
			UnappliedChanges: unapplied,
			SecretsNotSet:    notSet,

			SecretsNotSetMaybeNeeded: maybe,
			DroppedPlans:             append(renamed, dropped...),
			Next:                     planNext(st, p, handle.URL, pruned, dropped, unapplied, notSet, maybe, declinedBeforeNext(declinedBefore)+renamedNext(renamed)+notLoadedNext(loaded)+note),
			Render:                   string(render),
		}, nil
	})
}

// intentFromTool turns the plan tool's change object into an
// ubx:intent/v1 document for stack. Unknown fields are refused rather
// than dropped, so a misspelled key is an error the agent sees and not a
// silently different change.
//
// why and history say that a proposal with a restore source was a restore, and
// that one with a source from an audit log was made by the person in it. So a
// change that was written out can't have either.
func intentFromTool(raw map[string]any, stack string) (*resolver.IntentFile, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("change: %w", err)
	}
	intent, err := resolver.ParseIntent(b)
	if err != nil {
		return nil, fmt.Errorf("change is not a valid ubx:intent/v1 document: %w", err)
	}
	if intent.Intent.Summary != "" {
		return nil, errors.New("change has a summary in intent, and it goes beside stack. The call is " + planInputShape)
	}
	sources := intent.Intent.Sources
	for _, r := range intent.Resources {
		sources = append(sources[:len(sources):len(sources)], r.Sources...)
	}
	for _, s := range sources {
		if s.Kind == core.IntentSourceRestore {
			return nil, errors.New("change has a source of kind restore, which only a restore has. To restore, the call is " + planInputShape)
		}
		if s.Kind == "reconcile" || core.IsAttribution(s.Kind) {
			return nil, fmt.Errorf("change has a source of kind %s, which only ubx writes, when it settles what somebody changed outside it. To do that, the call is %s", s.Kind, planInputShape)
		}
	}
	if intent.Stack == "" {
		intent.Stack = stack
	}
	if intent.Stack != stack {
		return nil, fmt.Errorf("change names stack %q but the call is for stack %q", intent.Stack, stack)
	}
	if intent.Kind == "" {
		intent.Kind = "ubx:intent/v1"
	}
	if intent.SchemaVersion == 0 {
		intent.SchemaVersion = 1
	}
	return intent, nil
}

// --- apply ---

type applyToolInput struct {
	Stack        string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	ProposalHash string `json:"proposal_hash" jsonschema:"the full 64-character proposal_hash plan returned"`
}

type applyJSON struct {
	Format       int                 `json:"format"`
	Stack        string              `json:"stack"`
	ProposalHash string              `json:"proposal_hash"`
	Outcome      string              `json:"outcome"`
	Acceptance   *core.Acceptance    `json:"acceptance"`
	ApplyRecord  *core.ApplyRecord   `json:"apply_record,omitempty"`
	Applies      []*core.ApplyRecord `json:"applies,omitempty"`
	// Shortened says what of the apply records did not fit.
	Shortened string `json:"shortened,omitempty"`
	Note      string `json:"note,omitempty"`
	// Words explains the recorded words above that are not plain.
	Words words `json:"words,omitempty"`
}

// describeApply says what became of the change, as history and why do, and
// explains the words of the records out holds.
func (out *applyJSON) describeApply(p *core.Proposal, attempts []*core.ApplyRecord) {
	out.Words = words{}
	if out.Outcome != "already_applied" {
		out.Outcome = proposalOutcome(p, attempts)
	}
	out.Words.add(out.Outcome)
	records := out.Applies
	if out.ApplyRecord != nil {
		records = append(records, out.ApplyRecord)
	}
	for _, rec := range records {
		if len(rec.ProviderPrograms) > 0 {
			out.Words.add(wordPrograms)
		}
		for _, ra := range rec.Resources {
			out.Words.addRecord(ra)
		}
	}
}

// applyToolDescription is everything the model knows about what apply
// checks. Each safety claim in it is under test: see
// TestMCPApply_DescriptionClaimsAreTested, which names the test behind
// every claim (UBI-322).
const applyToolDescription = "Apply a planned change once a human has approved it. Refuses, and changes nothing, until the stack's ledger holds " +
	"an acceptance for exactly this proposal_hash; the refusal says what the human has to do. " +
	"If nobody has answered a waiting plan yet, this call first waits up to 45 seconds for the answer. Give the human approval_url before you call it. " +
	"If nobody has opened the plan's approval page yet, it has your client ask the human to open it, if the client can, and waits at the same time. The question names the stack and has up to 200 characters of the plan's summary. " +
	"What they answer to it approves nothing and declines nothing: only the page does that. If they don't want to open the page, or the client says so because it has nobody to ask, this call ends and tells you, the plan keeps waiting, and no later call asks for it again. " +
	"If the client can't ask, the first call for such a plan does not wait: it ends at once and has you write approval_url in your message to the human, and then call apply again. That call waits. " +
	"If they approve it on the approval page in that time, the change is applied at once, with every check below made after the approval. " +
	"If they decline it, or the plan is dropped, the call ends at once and nothing is applied. " +
	"If no answer comes, nothing is applied, and you can call apply again to go on waiting. After three such calls stop, and ask the human to tell you when they are done. " +
	"Waiting approves nothing and keeps nobody out: the other tools work, and so do an apply of another plan and an approval. " +
	"If a human accepts the plan with `ubx accept` or `ubx ship` instead, a call that is waiting notices only when its time is over, and then goes on. " +
	"A plan that needs no apply, which reconcile makes for keep, is waited for in the same way, and the answer then says that it is recorded. " +
	"If the human declined it on the approval page, the refusal says so and gives the reason as they wrote it, if they gave one: talk to them before you plan again. " +
	"A proposal_hash that is another stack's is refused before any provider is started, in the same words as one that does not exist. " +
	"Before starting the provider it also checks the ledger, and refuses with nothing changed if any check fails: " +
	"every resource it creates, modifies or destroys is in the named stack, and has one entry in the change; " +
	"nothing it creates is at an address the ledger held as live when the change was planned, or that another proposal has made live since, and nothing it modifies or destroys is something another proposal has changed since, by an apply, an adoption or a drift record; either way the refusal names that proposal; no create states what the resource is, which only an adoption does; " +
	"every proposal the change builds on, this one included, still hashes to its own id, so none was edited after it was written, and the approval of each is still the one that the proposal after it names; " +
	"the acceptance method is loopback (the approval page) or local (`ubx accept` or `ubx ship`), never another one; " +
	"for a loopback acceptance, the stored page the human was shown still hashes to the acceptance's rendered_hash; " +
	"and what the change says is there now agrees with the ledger as it was when the change was planned. " +
	"For each resource it modifies or destroys, that is the lookup that finds it, its observed_hash, the before values of a modify or the state of a destroy, and its provider source, " +
	"unless the ledger recorded no provider or the stack no longer declares that one. " +
	"The ledger has to hold the resource as live. If any of it disagrees, the refusal names the resource and what differs, but no values: call plan again. " +
	"A resource that a value was taken from with $ref still has to have that value in the ledger, and one that a depends_on names still has to be there. If another proposal has changed that since, the refusal names both resources and that proposal. " +
	"That goes only for what this change has not applied yet, and a change to another attribute does not matter. " +
	"The stack's settings are read again once no other apply of the stack can run, and stay as they are until this one ends. They still have to have each provider in the version that the change was planned with, and one of ubx's own with the same source. If not, the refusal names both versions, and says to plan again or to go back to the old one. The same goes for the provider's settings, such as its region, which render has under WHERE THIS HAPPENS: the refusal names those that are different now. " +
	"A settings proposal took effect when it was approved: apply does nothing for it, and note says whether its settings are in effect. " +
	"A change that names no provider or no version is refused too. " +
	"Right before it sends a modify, it asks the provider about it again. If the provider refuses it, or can only make it with a new resource, that modify is not sent, and its entry says so. " +
	"For a drift_revert, a change that puts back what the ledger recorded, it is the lookup and the values it puts back; its before values are what a scan read, and are not checked against the ledger. " +
	"That one is refused if the resource has changed again since it was planned, and the refusal says to plan again. " +
	"A drift_adopt, which reconcile makes for keep, took effect when it was approved: apply does nothing for it and says so. One that records a resource as gone is refused if the resource is there. " +
	"After starting the provider and before applying anything, it reads every resource the change still has to destroy. If one differs from what was approved, or cannot be read, nothing is applied, and the apply record names every such resource. " +
	"It reads each one again just before destroying it, and does not destroy it if it differs then. " +
	"The one exception, at either read, is a resource that differs after this change has destroyed or modified something that depends on it, in this call or an earlier one: " +
	"the difference is put down to that, the resource is destroyed, and its record says present_differs_excused. " +
	"If the ledger never had the state of a resource, which its entry in the change says in state_missing, only what the entry has is compared. " +
	"What the provider says it made is recorded as applied even if the rest of its answer can't be: state_missing in the apply record then says why there is no state, lookup has what the resource is found by, and note says how a person records what is there. " +
	"A resource whose destroy an earlier call began without learning the result is only looked up, to find out whether it is gone. " +
	"Someone else's change to it in that time cannot be told apart, so if you see present_differs_excused, tell the human which attributes it names. " +
	"The program that runs as one of ubx's own providers has a version of its own, which no plan has and nothing is refused for: provider_programs in the apply record says which one ran, with a note if it came from a local checkout or a mirror. That it is another number than the provider's in the plan is no mismatch. " +
	"A local acceptance carries no record of what was shown, so the apply record's acceptance_tier says \"convenience\" for it, and \"loopback_render_checked\" otherwise. " +
	"The value of each declared secret that the change still sets something from is read once, before anything is applied or recorded. If one is not declared, not set or empty, nothing is applied and the refusal names the secret. " +
	"If the provider returns no value for a sensitive attribute that a modify leaves as it is, the declared secret it was set from is read then and sent again, if the approved plan names it and it still has the value that was sent before. The apply record lists it under sent_again_unchanged, not as a change. " +
	"If that is not possible, that resource is not modified, and the refusal says why and what to plan. A value that the provider made itself is nobody's to send: the resource is modified, and not_known and note name it. " +
	"A value goes to the provider and nowhere else: this answer, the ledger and the apply record have its name and a fingerprint, also where the provider's own error or result repeats it, as it is or quoted, URL-encoded or in base64. " +
	"This call takes as long as the provider needs, and creating a database or a cluster can take most of an hour. ubx gives up on a change it has sent only after 3 hours, and its result is then unknown. " +
	"Before a change is sent, each resource has 5 minutes for starting the provider, reading and planning. One that needs longer is recorded as not started, and those that do not depend on it go on. The whole has no limit. " +
	"One apply of a stack runs at a time, `ubx ship` included, and a second one changes nothing. For a stack whose ledger is in a remote store that holds only within this server, and it does not hold between two copies of the repository. " +
	"If this server is still applying the same proposal_hash for an earlier call, this one waits for that to end, and then goes on with what is left. It waits up to 45 seconds, a wait for the human's answer included. " +
	"If that is not enough, or if this server is applying another proposal, the call is refused. The refusal names each resource in progress, what is being done to it and for how long already, and says when to call again. Nothing is wrong then: call again when it says. " +
	"Of an apply outside this server the refusal can only say that it is running. " +
	"If this call is cancelled, or the client goes away, it still finishes and records each resource whose change it has sent to the provider, however long the provider needs. It starts no other. " +
	"The apply record says which were not started and why, and the next apply goes on with them. A call that is cancelled before it has sent anything changes no resource. " +
	"Safe to call again: a change already applied is reported, not applied twice, and a change with a create whose result is unknown is refused before the provider is started, because the resource may exist and nothing can look it up. " +
	"The refusal names the resource and says what the human has to find out and what to do then. note names it too, when a call leaves one behind. " +
	"Returns the acceptance (who approved, how, and the hash of what they were shown), the outcome, and the apply record. " +
	"outcome is applied, partially_applied, failed (the provider was asked and nothing is known to have changed) or refused (ubx stopped before changing anything). The apply record is as the ledger keeps it, and its own summary says failed for a refused one too. " +
	"words explains each word in the answer that is not plain, such as unknown_post_timeout, which does not mean that anything timed out."

func registerApplyTool(server *mcp.Server, served *servedStacks, channel approval.Channel) {
	open := newOpener(server)
	addTool(server, &mcp.Tool{
		Name:        "apply",
		Description: applyToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in applyToolInput) (any, error) {
		if channel == nil {
			return nil, noChannelError
		}
		st, err := served.getForApply(ctx, in.Stack, in.ProposalHash)
		if err != nil {
			return nil, err
		}
		if !core.IsHash(in.ProposalHash) {
			return nil, fmt.Errorf("proposal_hash must be the full 64-character hash plan returned, got %q", in.ProposalHash)
		}
		ctx = executor.WithClock(ctx, st.set.clock)
		call, wait := st.applies.arrive(), &callWait{set: st.set}
		defer wait.done()
		// Whatever this reads from the ledger, it reads after the wait.
		if err := awaitAnswer(ctx, st, in.ProposalHash, wait, asker{open, req.Session, channel}); err != nil {
			return nil, err
		}
		// Not with ctx: some remote stores go on using the context they were
		// opened with, for new credentials, and what a cancelled apply
		// finishes has to be recorded.
		ledger, closeLedger, err := st.openLedger(context.WithoutCancel(ctx))
		if err != nil {
			return nil, err
		}
		defer closeLedger()
		p, err := ledger.Read(in.ProposalHash)
		if errors.Is(err, core.ErrProposalNotFound) {
			return nil, notApprovedError(ctx, st, channel, in.ProposalHash)
		}
		if err != nil {
			return nil, fmt.Errorf("not applied: %w", err)
		}
		if p.Acceptance == nil {
			return nil, fmt.Errorf("proposal %s is in the ledger without an acceptance, which should not happen; nothing was applied", p.ID)
		}

		out := applyJSON{Format: jsonFormatVersion, Stack: st.Name, ProposalHash: p.ID, Acceptance: p.Acceptance}
		if p.Kind.OnlyRecords() {
			// Nothing is applied, but the answer has the acceptance in it.
			if _, err := ledger.Chain(); err != nil {
				return nil, err
			}
			out.Outcome = outcomeRecorded
			out.Words = words{}
			out.Words.add(out.Outcome)
			out.Note = fmt.Sprintf("apply isn't needed, and did nothing: a %s proposal only records what is there, and the approval did that. The resource was not touched", p.Kind)
			if p.Kind == core.KindSettings {
				out.Note = "apply isn't needed, and did nothing: this proposal only records the settings of the stack, and the approval did that. No resource was touched."
				effect, err := settingsInEffect(ledger, p)
				if err != nil {
					return nil, err
				}
				out.Note += " " + effect
			}
			return out, nil
		}
		if p.Kind != core.KindChange && p.Kind != core.KindDriftRevert {
			return nil, fmt.Errorf("proposal %s is kind %q, which apply does not execute", p.ID, p.Kind)
		}
		// The page refuses such a plan, but this one may have been accepted
		// before it did, or with `ubx accept` (UBI-331).
		if err := p.CheckOwnStack(); err != nil {
			return nil, fmt.Errorf("not applied: proposal %s cannot be applied: %w", p.ID, err)
		}
		mine, other, err := st.turn(ctx, p, call, wait)
		if err != nil {
			return nil, err
		}
		if other != nil {
			return other.out, other.err
		}
		var applied any
		defer func() { st.applies.end(mine, applied, err, ctx.Err() != nil) }()
		applied, err = applyProposal(ctx, st, ledger, p, out, mine)
		return applied, err
	})
}

// applyProposal applies p, whose turn it is, and returns what the call does.
func applyProposal(ctx context.Context, served *servedStack, ledger *core.Ledger, p *core.Proposal, out applyJSON, running *runningApply) (any, error) {
	// Before the lock, which makes files.
	if err := ledger.CheckVersion(); err != nil {
		return nil, fmt.Errorf("not applied: %w", err)
	}
	// One apply of a stack at a time (UBI-353), and what follows is read
	// with the lock held.
	ledger, release, err := ledger.LockApply()
	if errors.Is(err, core.ErrApplyRunning) {
		return nil, fmt.Errorf("not applied: %w. This call changed nothing. It is not one of this server's, so what it is doing is not known here. "+
			"It can take long, if it is creating something that does. It may be an earlier call of yours, if this server was restarted since. Call apply again in a few minutes, with the same proposal_hash", err)
	}
	if err != nil {
		return nil, fmt.Errorf("not applied: %w", err)
	}
	defer release()
	// ADR 0009, before a provider is started: the chain this change
	// builds on hashes to its ids, and the acceptance is one that
	// executes. executor.Ship runs the same gate again, so this is
	// the early refusal, not the only one.
	if _, _, err := ledger.ReadForExecution(p.ID); err != nil {
		return nil, fmt.Errorf("not applied: %w", err)
	}
	// Settings can't be approved while the lock is held, so these are the
	// stack's until this ends. A remote store has no lock, and there they are
	// this apply's to the end all the same.
	st, err := served.inCall(ledger)
	if err != nil {
		return nil, fmt.Errorf("not applied: %w", err)
	}
	// Ship checks this again too. Here it is before a provider starts.
	if err := ledger.VerifyPlan(p, st.providers()); err != nil {
		return nil, fmt.Errorf("not applied: proposal %s: %w", p.ID, err)
	}
	before, err := ledger.ApplyAttempts(p.ID)
	if err != nil {
		return nil, fmt.Errorf("not applied: %w", err)
	}
	if unknown := core.UnknownCreates(p, before); len(unknown) > 0 {
		return nil, fmt.Errorf("not applied: proposal %s cannot be applied again, and this call changed nothing. %s", p.ID, unknownCreateAdvice(p, before, unknown))
	}

	// If the client cancels the call, or goes away, executor.Ship finishes
	// what it has begun and starts nothing else (UBI-367). Everything here
	// that is closed or released when this returns lasts until then.
	ctx, done := st.set.untilStopping(ctx)
	defer done()
	// How long that may take is executor.Ship's to say: there is no limit for
	// the whole.
	ctx = executor.WithProgress(provider.InOwnProcessGroup(ctx), running.watch)
	salt, err := ledger.Salt()
	if err != nil {
		return nil, err
	}
	secrets := st.secrets()
	pool, err := newShipPool(ctx, st.Cfg, secrets, salt, st.set.schemas)
	if err != nil {
		return nil, fmt.Errorf("apply: %w", err)
	}
	defer pool.Close()

	sealed, err := executor.Ship(ctx, ledger, pool, p, secrets.option(ctx))
	if errors.Is(err, executor.ErrAlreadyApplied) {
		attempts, aerr := ledger.ApplyAttempts(p.ID)
		if aerr != nil {
			return nil, aerr
		}
		out.Outcome = "already_applied"
		out.Applies = attempts
		out.describeApply(p, attempts)
		out.Note = "this change was applied before; nothing was done this time"
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("apply: %w", err)
	}
	out.ApplyRecord = sealed
	attempts, err := ledger.ApplyAttempts(p.ID)
	if err != nil {
		return nil, fmt.Errorf("apply: the change ran, and its record could not be read back: %w", err)
	}
	out.describeApply(p, attempts)
	if out.Outcome != "applied" {
		out.Note = "the change did not fully apply; the apply record says which resources failed and why"
		unknown := core.UnknownCreates(p, attempts)
		if len(unknown) == 0 {
			out.Note += ". Calling apply again retries what did not apply"
		}
		if drifted := driftedDestroys(sealed); len(drifted) > 0 {
			out.Note = fmt.Sprintf("the change did not fully apply: %s changed after the destroy was planned, so ubx did not destroy it. "+
				"Calling apply again does not help while it differs, and neither does planning the destroy again until the ledger has recorded what is there now. To do that, call plan with reconcile and action keep for it, and have the human approve that. Then plan the destroy again, if it should still go. "+
				"The apply record says what differs and what was applied", shortList(drifted, ", ", inWhy))
		}
		if neither := neitherModifies(sealed); len(neither) > 0 {
			out.Note += fmt.Sprintf(". Calling apply again does not help %s: it is neither as it was nor as this change asked for. "+
				"A human has to look at it. To have the ledger record what is there now, call plan with reconcile and action keep for it. Once that is approved, plan the change again if it is still wanted", shortList(neither, ", ", inWhy))
		}
		if len(unknown) > 0 {
			out.Note += ". Do not call apply again, it is refused. " + unknownCreateAdvice(p, attempts, unknown)
		}
	}
	for _, more := range []string{notKnownNote(notKnownIn(sealed)), stateMissingIn(sealed)} {
		if out.Note != "" && more != "" {
			out.Note += ". "
		}
		out.Note += more
	}
	return out, nil
}

// unknownCreateAdvice is what has to happen before anything more is done
// about a change that may have created unknown (UBI-353). Only a person can
// find out, so it is written for the agent to relay.
func unknownCreateAdvice(p *core.Proposal, attempts []*core.ApplyRecord, unknown []core.Address) string {
	var names, adopt, rest []string
	for _, addr := range unknown {
		names = append(names, addr.String())
		adopt = append(adopt, fmt.Sprintf("`ubx scan --type %s --name %s --lookup <what identifies it>`", addr.Type, addr.Name))
	}
	for _, c := range proposalTargets(p) {
		if !slices.Contains(unknown, c.addr) && changeOutcome(p.Kind, attempts, c.addr) != outcomeApplied {
			rest = append(rest, c.addr.String())
		}
	}
	advice := fmt.Sprintf("%s may exist: the provider was asked to create it, and nobody knows whether that went through. "+
		"Ask the human to look at the provider and find out whether it is there. "+
		"If it is not there, call plan with the create again, and have the human approve that plan. "+
		"If it is there, a human adopts it with %s, then `ubx accept` on the proposal that writes. ",
		shortList(names, ", ", inWhy), shortList(adopt, " and ", "go the same way"))
	if len(rest) > 0 {
		return advice + fmt.Sprintf("The rest of this change that was not applied is not applied by this proposal any more: put %s into the new plan too, or into one of its own. What was applied stays applied", shortList(rest, ", ", inWhy))
	}
	return advice + "Everything else in this change was applied, and stays so"
}

// inWhy is where the rest is of a list that is too long for a note of apply.
const inWhy = "why has, with this proposal as its subject"

// notKnownIn lists what rec sent no value for, because the provider made the
// value itself and does not return it.
func notKnownIn(rec *core.ApplyRecord) []string {
	var out []string
	for _, ra := range rec.Resources {
		for _, path := range ra.NotKnown {
			out = append(out, ra.Address.String()+": "+path)
		}
	}
	return out
}

func notKnownNote(left []string) string {
	if len(left) == 0 {
		return ""
	}
	return "The provider made a value itself and does not return it: " + shortList(left, "; ", inWhy) +
		". ubx could not send it with the change, and does not know whether it is still what it was"
}

// stateMissingIn is what rec has of changes that were made and whose state is not
// recorded, "" if there are none.
func stateMissingIn(rec *core.ApplyRecord) string {
	var each []string
	for _, ra := range rec.Resources {
		if ra.StateMissing != "" {
			each = append(each, fmt.Sprintf("%s (%s)", ra.Address, ra.StateMissing))
		}
	}
	if len(each) == 0 {
		return ""
	}
	return "The provider made the change and gave an answer that can't be recorded: " + shortList(each, "; ", inWhy) +
		". So the ledger has the change, and not what the resource is now. Tell the person, and call plan with reconcile and action keep for each address, which records what is there once they approve it. Until then nothing that needs that state can be planned"
}

// neitherModifies lists the resources rec found to be neither as they were
// nor as asked for.
func neitherModifies(rec *core.ApplyRecord) []string {
	var out []string
	for _, ra := range rec.Resources {
		if n := len(ra.Reconciliation); n > 0 && ra.Reconciliation[n-1].Outcome == executor.OutcomeNeither {
			out = append(out, ra.Address.String())
		}
	}
	return out
}

// driftedDestroys lists the resources rec did not destroy because they are
// not what was approved any more.
func driftedDestroys(rec *core.ApplyRecord) []string {
	var out []string
	for _, ra := range rec.Resources {
		if n := len(ra.Reconciliation); n > 0 && ra.Reconciliation[n-1].Outcome == executor.OutcomePresentDrifted {
			out = append(out, ra.Address.String())
		}
	}
	return out
}

// notApprovedError is apply's refusal for a hash the ledger has not
// accepted. It is the one error in this surface the agent is expected to
// hit in normal use, so it is written as an instruction to relay, naming
// the place a human approves, rather than as a failure.
func notApprovedError(ctx context.Context, st *servedStack, channel approval.Channel, hash string) error {
	_, ok, err := st.waitingPlan(ctx, hash)
	if err != nil {
		return notApplied(err)
	}
	if !ok {
		d, err := st.answerTo(ctx, hash)
		if err != nil {
			return notApplied(err)
		}
		if d != nil {
			return errors.New("not applied: " + declinedAnswer(d))
		}
		return fmt.Errorf("stack %s has no plan %s, approved or pending. Only plans made by this running server's plan tool are pending here: "+
			"a waiting plan is lost when the server stops, and one the stack has moved past, or that enough newer plans have followed, is dropped. Call plan again to propose the change", st.Name, hash)
	}
	handle, err := channel.Request(st.Name, hash)
	if err != nil {
		return err
	}
	return fmt.Errorf("not applied: nobody has approved this change yet, and nothing was changed. This call waits up to %d seconds for an answer, and none came. "+
		"If you have not done so, ask the human to open %s "+whereToOpen+", read the change, and approve it there if it is right, or decline it. "+
		"You cannot approve it yourself. You can call apply again with the same proposal_hash to go on waiting. "+
		"If this was the third such call without an answer, stop calling it and ask the human to tell you when they are done. "+
		"The plan is lost if this server stops before it is approved, and then you have to call plan again", int(answerWait.Seconds()), handle.URL)
}

// notApplied is for a plan that nobody has approved, as far as the ledger says,
// and that could not be looked at.
func notApplied(err error) error {
	return fmt.Errorf("not applied: nothing was changed, and whether a human has answered is not known: %w", err)
}

// declinedAnswer is what the agent is told about a plan that a human declined.
// Their reason is as they wrote it, and nothing follows it.
func declinedAnswer(d *approval.Declined) string {
	said := "They gave no reason"
	if d.Reason != "" {
		said = "The reason they gave: " + d.Reason
	}
	return "the human declined this change on the approval page. Nothing was changed, and this plan can no longer be approved. Talk to them about what they want before you call plan again. " + said
}

// declinedBeforeNext is what next says of a plan that a human declined before.
func declinedBeforeNext(d *approval.Declined) string {
	if d == nil {
		return ""
	}
	said := "without giving a reason. "
	if d.Reason != "" {
		said = "and gave this reason: \"" + d.Reason + "\". "
	}
	return "The human declined this same change before, " + said + "If they have not asked for it since, tell them that you planned it again and why. "
}

// servedPlanDeclined remembers that a human declined a plan and why, and
// removes the plan's file, so that `ubx ship` does not find it either.
func servedPlanDeclined(served *servedStacks) approval.Decline {
	return func(ctx context.Context, stack, hash string, d approval.Declined) error {
		st, err := served.find(ctx, stack)
		if err != nil {
			return err
		}
		if st == nil {
			return fmt.Errorf("stack %s is not served here: %w", stack, approval.ErrNotPending)
		}
		ledger, closeLedger, err := st.openLedger(ctx)
		if err != nil {
			return err
		}
		defer closeLedger()
		if _, err := ledger.Read(hash); err == nil {
			return approval.ErrAlreadyApproved
		} else if !errors.Is(err, core.ErrProposalNotFound) {
			return err
		}
		ok, err := st.declinePlan(ctx, hash, d)
		if err != nil {
			return err
		}
		if !ok {
			first, err := st.answerTo(ctx, hash)
			if err != nil {
				return err
			}
			if first != nil && *first == d {
				return nil
			} else if first != nil {
				return approval.ErrAlreadyDeclined
			}
			return fmt.Errorf("stack %s, plan %s: %w", stack, hash, approval.ErrNotPending)
		}
		st.removePlanFile(hash)
		return nil
	}
}

// servedPlanConsumed drops a plan, and removes its file, once its proposal
// is accepted, the same tidy-up `ubx ship` does when a plan is approved. The
// ledger now holds the proposal, so both are redundant. Failure is ignored:
// a leftover file is pruned by the next plan for that stack.
func servedPlanConsumed(served *servedStacks) approval.Accepted {
	return func(stack, hash string) {
		ctx, cancel := context.WithTimeout(context.Background(), tidyTimeout)
		defer cancel()
		if st, _ := served.find(ctx, stack); st != nil {
			st.planApproved(hash)
			st.removePlanFile(hash)
		}
	}
}
