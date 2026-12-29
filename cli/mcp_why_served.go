package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/provider"
)

// The served why tool (UBI-307; ADR 0005, design in
// ubiquex-knowledge/plans/cli-to-mcp-migration.md §4). One question: is
// this what someone approved, and who? It answers for a resource, one of
// its attributes, or a proposal, with the verdict first and the records
// behind it after. It takes in what core.Blame has per attribute and
// what `ubx verify` decides per acceptance. The acceptance checks are
// verify's own (checkAcceptance), not a second implementation.

// whyVerdict values. Ordered weakest-first by verdictRank, which is how a
// subject with several deciding records (an object attribute whose leaves
// were set by different proposals) is given the weakest of them.
const (
	verdictApproved        = "approved"
	verdictPending         = "pending"
	verdictDeclined        = "declined"
	verdictUnapproved      = "unapproved"
	verdictNotReverifiable = "not_reverifiable"
	verdictFailed          = "failed"
)

// whyCheck values: the per-record reading of verify's acceptanceCheckJSON.
const (
	checkVerified      = "verified"
	checkConvenience   = "convenience"
	checkInconclusive  = "inconclusive"
	checkFailed        = "failed"
	checkRemovedMethod = "removed_method"
)

// dialogue read statuses. The tool returns the
// conversation only when the file is inside the stack root and still
// hashes to the content_hash the approved proposal recorded, because what
// it returns is offered as the conversation behind an approved change.
const (
	dialogueRead          = "read"
	dialogueMissing       = "missing"
	dialogueHashMismatch  = "content_hash_mismatch"
	dialogueOutsideRoot   = "outside_stack_root"
	dialogueUnreadable    = "unreadable"
	dialogueNoContentHash = "no_content_hash"
)

// maxCarriedForwardDepth bounds carriedForward's walk back through
// restores of restores. Each step moves to an older head, so the walk
// ends anyway; the bound is against a ledger that loops.
const maxCarriedForwardDepth = 64

type whyServedInput struct {
	Stack     string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Subject   string `json:"subject" jsonschema:"what to explain: a resource address (<stack>.<type>.<name>), or a proposal id or a unique prefix of one (at least 4 hex characters). Aliases are not accepted"`
	Attribute string `json:"attribute,omitempty" jsonschema:"address subjects only: one attribute path, as attributes lists it (for example tags.env, or tags[\"app.kubernetes.io/name\"] for a key with a dot in it). A leading config. is accepted. The verdict is then for the record that set this attribute"`
	Address   string `json:"address,omitempty" jsonschema:"proposal id subjects only: one resource address the proposal changes. The record then holds only that resource's changes and apply steps, with every value, step and error however long. Use it for a change that came back with attributes_omitted, or an apply with steps_omitted"`
}

type whyServedSubject struct {
	Address  string `json:"address,omitempty"`
	Proposal string `json:"proposal,omitempty"`
}

type whyServedJSON struct {
	Format     int              `json:"format"`
	Stack      string           `json:"stack"`
	Subject    whyServedSubject `json:"subject"`
	Attribute  string           `json:"attribute,omitempty"`
	Verdict    string           `json:"verdict"`
	VerdictWhy string           `json:"verdict_detail"`
	// Words explains the words below that are not plain on their own.
	Words       words              `json:"words,omitempty"`
	ChainIntact bool               `json:"chain_intact"`
	Findings    []chainFindingJSON `json:"chain_findings,omitempty"`
	ApprovalURL string             `json:"approval_url,omitempty"`
	Records     []whyServedRecord  `json:"records"`
	// RecordsOmitted is the start of the id of each record left out,
	// newest first (limitRecords).
	RecordsOmitted []string             `json:"records_omitted,omitempty"`
	Attributes     []whyServedAttribute `json:"attributes,omitempty"`
	DestroyedBy    *int                 `json:"destroyed_by,omitempty"`
}

// whyServedPin is one ledger a proposal read a value from through a
// $cross, or that one of those had read from in turn.
type whyServedPin struct {
	Resource    string `json:"resource"`
	Ledger      string `json:"ledger"`
	PinnedHead  string `json:"pinned_head"`
	CurrentHead string `json:"current_head"`
	Moved       bool   `json:"moved"`
}

type whyServedRecord struct {
	Proposal    string               `json:"proposal"`
	Kind        core.ProposalKind    `json:"kind"`
	Summary     string               `json:"summary"`
	ResolvedAt  string               `json:"resolved_at"`
	AcceptedAt  string               `json:"accepted_at,omitempty"`
	Acceptance  *whyServedAcceptance `json:"acceptance,omitempty"`
	Check       string               `json:"check,omitempty"`
	CheckDetail string               `json:"check_detail,omitempty"`
	Outcome     string               `json:"check_outcome,omitempty"`
	Sources     []whyServedSource    `json:"sources,omitempty"`
	Attribution *whyServedAttrib     `json:"attribution,omitempty"`
	Applied     *whyServedApplied    `json:"applied,omitempty"`
	Changes     []whyServedChange    `json:"changes"`
	// OtherResources is set when Changes holds one resource only: how many
	// more the proposal names.
	OtherResources *int `json:"other_resources,omitempty"`
	// Settings is what a settings proposal changes.
	Settings   []core.SettingDiff `json:"settings,omitempty"`
	WrongPlace []wrongPlaceJSON   `json:"wrong_place,omitempty"`
	Pins       []whyServedPin     `json:"cross_stack_pins,omitempty"`
	PinsUnread string             `json:"cross_stack_pins_unread,omitempty"` // why Pins is missing
	Dialogue   *whyServedDialogue `json:"dialogue,omitempty"`
}

type whyServedAcceptance struct {
	Method       string   `json:"method"`
	Approvers    []string `json:"approvers"`
	RenderedHash string   `json:"rendered_hash,omitempty"`

	// Of the removed methods pr_merge and pr_review: where people approved
	// it, and what the reviewer wrote.
	Platform      string `json:"platform,omitempty"`
	PRNumber      int64  `json:"pr_number,omitempty"`
	MergeSHA      string `json:"merge_sha,omitempty"`
	ReviewComment string `json:"review_comment,omitempty"`
}

// whyServedSource is one recorded source, as recorded, plus where on the
// proposal it sits. Address is empty for a document-level intent.sources
// entry and names the resource for a resource-level one.
type whyServedSource struct {
	Address string `json:"address,omitempty"`
	core.IntentSource
	CarriedForward *whyCarriedForward `json:"carried_forward,omitempty"`
}

// whyCarriedForward marks a resource source that a restore copied from
// the head it restored, rather than one this entry's own resolution
// produced. Presentation only (UBI-307): core.IntentSource records no
// "inherited from", so it is worked out from the restore's own document
// source and the same fold restore itself used.
type whyCarriedForward struct {
	ByRestore    string `json:"by_restore"`
	RestoredHead string `json:"restored_head"`
	From         string `json:"from,omitempty"`
	Note         string `json:"note"`
}

type whyServedAttrib struct {
	Actors             []string `json:"actors,omitempty"`
	UnattributedReason string   `json:"unattributed_reason,omitempty"` // as recorded; Words explains it
	Backend            string   `json:"backend,omitempty"`
}

type whyServedApplied struct {
	Outcome    string           `json:"outcome"`
	FinishedAt string           `json:"finished_at,omitempty"`
	Attempts   int              `json:"attempts"`
	Runs       []whyServedRun   `json:"runs,omitempty"`
	Steps      []whyServedSteps `json:"steps,omitempty"`
	// StepsOmitted is how many of those entries did not fit in the answer.
	StepsOmitted int `json:"steps_omitted,omitempty"`
}

// whyServedRun is one attempt, newest first: what became of the resources
// it recorded, and when it ended. One that was interrupted has no end.
type whyServedRun struct {
	Attempt    int64  `json:"attempt"`
	Outcome    string `json:"outcome"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// whyServedSteps is what one attempt recorded about one resource, as
// recorded: the states it went through, what ubx read back, and the errors.
type whyServedSteps struct {
	Attempt   int64                        `json:"attempt"`
	Address   string                       `json:"address"`
	Steps     []core.Transition            `json:"states,omitempty"`
	ReadBacks []core.ReconciliationAttempt `json:"read_backs,omitempty"`
	Errors    []core.ErrorRecord           `json:"errors,omitempty"`

	SentAgainUnchanged map[string]core.SecretUse `json:"sent_again_unchanged,omitempty"`
	NotKnown           []string                  `json:"not_known,omitempty"`
}

type whyServedDialogue struct {
	Ref          string             `json:"ref"`
	Status       string             `json:"status"`
	Detail       string             `json:"detail,omitempty"`
	Conversation *resolver.Dialogue `json:"conversation,omitempty"`
}

type whyServedAttribute struct {
	Path     string          `json:"path"`
	Value    json.RawMessage `json:"value,omitempty"`
	Redacted bool            `json:"redacted,omitempty"`
	SetBy    *int            `json:"set_by,omitempty"`

	// OutsideUbx says that no change of this stack made the value.
	OutsideUbx string `json:"changed_outside_ubx,omitempty"`
}

// whyServedToolDescription is everything the model knows about what why
// decides. The claims in it are under test in mcp_why_served_test.go.
const whyServedToolDescription = "Answer \"is this what someone approved, and who?\" for a served stack's resource, one of its attributes, or a proposal. " +
	"subject is a resource address or a proposal id (a unique prefix of at least 4 hex characters will do); aliases are not accepted. " +
	"An id or prefix is matched only against this stack's own proposals and the pending and declined plans: one that is another stack's is refused in the same words as one that does not exist. " +
	"A pending plan is one this running server's plan tool made. It is lost when the server stops, and a plan file made any other way is not found here. " +
	"The verdict comes first: approved (the acceptance re-checks: the page the human approved still hashes to what they were shown), " +
	"not_reverifiable (someone approved it, but the approval cannot be checked again from the ledger: a local `ubx accept`/`ubx ship`, " +
	"a removed acceptance method, or a check that could not reach a conclusion), failed (the check found the record does not hold, " +
	"or the ledger chain is broken), unapproved (the record carries no acceptance, or a plan at the gate can no longer be approved), " +
	"pending (a plan waiting at the gate: approval_url is where the human approves or declines it, and there are no records yet), " +
	"or declined (the human declined the plan on the approval page: verdict_detail gives the reason as they wrote it, if they gave one, and nothing about it is in the ledger). " +
	"For an address the verdict is for the record behind the current value, or for a destroyed resource the record that destroyed it; " +
	"with attribute, for the record that set that attribute (the weakest of them, for an object whose leaves were set by several). " +
	"chain_intact is on every answer. On a broken chain the verdict is failed and there are no records: the ledger will not read past an entry altered after it was written. " +
	"records, newest first, are this stack's own proposals that touched the subject, each with its acceptance, its own check (the same check `ubx verify` runs), " +
	"its sources, drift attribution, apply outcome, changes, and a captured `ubx chat` conversation where one is named and still matches its recorded hash. " +
	"An acceptance by a removed method, pr_merge or pr_review, also says which pull request it was (platform, pr_number, merge_sha) and what the reviewer wrote (review_comment). " +
	"A source of kind restore says that the proposal is a restore, and its ref is the proposal that it takes the stack back to. The plan tool lets nobody but restore write one. " +
	"changes is what the proposal sets out to change, as the ledger recorded it: for each resource an op (create, modify or destroy) and each attribute's value before and after, " +
	"where one that is missing was not recorded. For an address, a record holds that resource's changes only, and other_resources counts the other resources the proposal changes; " +
	"a proposal that only read a data source with that address is not among the records. " +
	"An address whose create has not taken effect is refused, and the refusal gives the id and outcome of the newest proposal that creates it: ask for that id. " +
	"An approved change may never have happened: before saying one did, read the change's own outcome. " +
	"outcome is applied if the last apply of that resource succeeded, not_applied if no apply has recorded it, refused if ubx stopped before asking the provider for it, " +
	"failed if the provider was asked and it was not done, and unknown if ubx cannot tell whether it was done. For one that did not take effect, error is the last error recorded for it. " +
	"recorded is for an adoption or adopted drift: the infrastructure was already so, and a create there made nothing. It is for settings too, a change of the stack's own settings, which touches no resource: " +
	"settings on such a record has each one that it changes, before and after, where one that is missing was not set. " +
	"wrong_place on a record is a change that an older ubx recorded as applied and made to another attribute, because a key has a dot in it: went_to is what it changed and meant_for what it was meant for, or each attribute it can have been meant for if the ledger does not say. Tell the person: scan shows what is there now. " +
	"{\"$unsettled\": ...} in the place of a current value means that the ledger does not say what is there, because of such a change, which it names. " +
	"applied is about the whole proposal: its outcome, the outcome of each attempt (runs), and steps, what each attempt recorded for each resource: the states it went through, what ubx read back, and every error in full. " +
	"words explains each word in the answer that is not plain, such as unknown_post_timeout, which does not mean that anything timed out. " +
	"In an error the provider returned, a sensitive value that ubx had sent it or read from it is replaced by " + provider.SecretMark + ". One the provider changed, shortened or made up itself can remain, and so can any in an error recorded before ubx did this. " +
	"A create lists what was asked for, not what the provider computed; a value taken from a resource created in the same proposal is a $computed reference. " +
	"A sensitive value is returned as a fingerprint. That includes one an older ubx recorded in the clear, once a scan or plan of this stack has found it; until then it is returned as stored. " +
	"Long answers are limited, and say so: attributes_omitted on a change is how many attributes were left out because the values did not fit; " +
	"steps_omitted on applied is the same for its steps; to get either, pass that record's proposal id as subject with the resource as address. records_omitted lists the ids of an address's older records that were left out; pass one the same way. " +
	"For an address, attributes lists every current attribute with set_by, the index of the record that the value comes from. " +
	"changed_outside_ubx on one means that ubx did not set it: somebody changed it there, that record found it, and what was approved is keeping it. " +
	"It reads the stack's ledger, the pending and declined plans in this server's memory, and any dialogue file a record names; for a pending plan with a cross-stack pin, " +
	"it also opens the ledger that pin names if the pinned stack is served and that is its own ledger, and otherwise reports the plan unapproved without opening it. " +
	"For a proposal id, cross_stack_pins lists the ledgers the change read through a $cross, and those they read in turn, and whether each has moved since; under the same rule, or cross_stack_pins_unread says why not. " +
	"It never contacts a provider and writes nothing."

func registerServedWhyTool(server *mcp.Server, served *servedStacks, channel approval.Channel) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "why",
		Description: whyServedToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in whyServedInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(ctx, in.Stack)
		if err != nil {
			return nil, nil, err
		}
		out, err := computeServedWhy(ctx, st, channel, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})
}

func computeServedWhy(ctx context.Context, st *servedStack, channel approval.Channel, in whyServedInput) (*whyServedJSON, error) {
	subject := strings.TrimSpace(in.Subject)
	if subject == "" {
		return nil, errors.New("subject is required: a resource address (<stack>.<type>.<name>) or a proposal id")
	}
	var only *core.Address
	if in.Address != "" {
		if _, ok := core.ParseAddress(subject); ok {
			return nil, errors.New("address narrows a proposal id subject to one resource; this subject is already a resource address")
		}
		a, ok := core.ParseAddress(in.Address)
		if !ok {
			return nil, fmt.Errorf("address %q is not of the form <stack>.<type>.<name>", in.Address)
		}
		only = &a
	}
	ledger, closeLedger, err := st.openLedgerToFold(ctx)
	if err != nil {
		return nil, err
	}
	defer closeLedger()

	verify, err := core.VerifyChain(ledger)
	if err != nil {
		return nil, fmt.Errorf("why: %w", err)
	}
	out := &whyServedJSON{
		Format:      jsonFormatVersion,
		Stack:       st.Name,
		ChainIntact: verify.ChainIntact,
		Findings:    chainFindingsToJSON(verify.Findings),
		Records:     []whyServedRecord{},
	}

	if addr, ok := core.ParseAddress(subject); ok {
		if addr.Stack != st.Name {
			return nil, fmt.Errorf("%s is in stack %q, not %q. Call why with stack %s if this server serves it", subject, addr.Stack, st.Name, addr.Stack)
		}
		out.Subject.Address = addr.String()
		if !out.ChainIntact {
			return brokenChain(out), nil
		}
		if err := whyAddress(ledger, st, addr, in.Attribute, out); err != nil {
			return nil, err
		}
		limitRecords(out, whyMaxRecords)
		if err := limitAnswer(out.Records); err != nil {
			return nil, fmt.Errorf("why: %w", err)
		}
		out.Words = whyWords(out.Records)
		return out, nil
	}
	if in.Attribute != "" {
		return nil, errors.New("attribute applies to a resource address only; this subject is a proposal")
	}
	if !isHexRef(subject) {
		return nil, fmt.Errorf("%q is neither a resource address (<stack>.<type>.<name>) nor a proposal id. Aliases are not accepted here; give the proposal id the alias names", subject)
	}
	if !out.ChainIntact {
		// The ledger refuses to read a chain with an altered entry, so
		// there are no records to give. A prefix cannot be expanded
		// either; a full id is reported as given.
		if core.IsHash(subject) {
			out.Subject.Proposal = subject
		}
		return brokenChain(out), nil
	}
	unapproved := func(err error) *whyServedJSON {
		out.Verdict = verdictUnapproved
		out.VerdictWhy = "this plan can no longer be approved: " + err.Error() + ". Call plan again to propose the change"
		return out
	}
	id, pending, declined, err := resolveServedRef(ctx, ledger, st, subject)
	out.Subject.Proposal = id
	if errors.As(err, new(alteredPlan)) {
		return unapproved(err), nil
	}
	if err != nil {
		return nil, err
	}
	if declined != nil {
		out.Verdict, out.VerdictWhy = verdictDeclined, declinedAnswer(declined)
		return out, nil
	}
	if pending != nil {
		now, err := st.inCall(ledger)
		if err != nil {
			return nil, fmt.Errorf("why: %w", err)
		}
		if err := checkPendingPlan(ledger, pending, now, id); err != nil {
			return unapproved(err), nil
		}
		head, err := ledger.Head()
		if err != nil {
			return nil, fmt.Errorf("why: %w", err)
		}
		if pending.Parent != head {
			out.Verdict = verdictUnapproved
			out.VerdictWhy = fmt.Sprintf("the ledger has moved past this plan (it was made on head %s; the head is now %s), so it can never be approved. Call plan again to propose the change", pending.Parent, head)
			return out, nil
		}
		if channel == nil {
			return nil, noChannelError
		}
		handle, err := channel.Request(st.Name, id)
		if err != nil {
			return nil, fmt.Errorf("why: %w", err)
		}
		out.Verdict = verdictPending
		out.ApprovalURL = handle.URL
		out.VerdictWhy = "this plan is at the gate and nobody has approved it yet. A human approves or declines it at approval_url, " + whereToOpen
		return out, nil
	}

	p, err := readStackProposal(ledger, st.Name, id)
	if err != nil {
		return nil, fmt.Errorf("why: %w", err)
	}
	rec, err := buildServedRecord(ledger, st, p, only)
	if err != nil {
		return nil, err
	}
	if only != nil && len(rec.Changes) == 0 {
		return nil, fmt.Errorf("proposal %s changes nothing on %s. Ask without address to get every resource it changes", id, only)
	}
	if only == nil {
		rec.Pins, rec.PinsUnread = servedPins(ctx, st, p)
	}
	out.Records = append(out.Records, rec)
	if only == nil {
		if err := limitAnswer(out.Records); err != nil {
			return nil, fmt.Errorf("why: %w", err)
		}
	}
	out.Words = whyWords(out.Records)
	out.Verdict, out.VerdictWhy = verdictOfRecord(rec)
	return out, nil
}

// brokenChain is the whole answer on a chain that does not verify. The
// ledger will not read past an altered entry, so no record can be shown,
// and no approval read from it would mean anything if one could.
func brokenChain(out *whyServedJSON) *whyServedJSON {
	out.Verdict = verdictFailed
	out.VerdictWhy = fmt.Sprintf("the ledger chain is broken (%d finding(s) in chain_findings): an entry no longer hashes to its id, so the ledger will not read the chain and nothing in it can be shown as approved. `ubx verify` lists every affected entry", len(out.Findings))
	return out
}

// resolveServedRef expands a proposal id or unique prefix against st's own
// proposals in the ledger and the plans this server made that are pending or
// were declined. A prefix has to match exactly one hash across all of them, and
// ambiguity names the candidates. pending is the plan when the hash is at the
// gate rather than in the ledger, and declined the answer when a human declined
// it. Plan files take no part (ADR 0012), so why never calls a
// plan pending that the approval page does not offer. The error is an
// alteredPlan, and id is set, if what is kept as that plan is another.
//
// Another stack's proposals in the same ledger do not take part either
// (UBI-332): an id of theirs is not found, a prefix is not ambiguous on
// their account, and no message names them.
func resolveServedRef(ctx context.Context, ledger *core.Ledger, st *servedStack, ref string) (id string, pending *core.Proposal, declined *approval.Declined, err error) {
	ref = strings.ToLower(ref)
	if len(ref) < minRefLen {
		return "", nil, nil, fmt.Errorf("%w: %q is only %d character(s) -- give at least %d", ErrRefTooShort, ref, len(ref), minRefLen)
	}
	chain, err := ledger.Chain()
	if err != nil {
		return "", nil, nil, fmt.Errorf("why: %w", err)
	}
	seen := map[string]bool{}
	var matches []string
	for _, p := range chain {
		if p.Stack == st.Name && strings.HasPrefix(p.ID, ref) && !seen[p.ID] {
			seen[p.ID] = true
			matches = append(matches, p.ID)
		}
	}
	inLedger := len(matches)
	hashes, err := st.planHashes(ctx)
	if err != nil {
		return "", nil, nil, fmt.Errorf("why: %w", err)
	}
	for _, h := range hashes {
		if strings.HasPrefix(h, ref) && !seen[h] {
			seen[h] = true
			matches = append(matches, h)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", nil, nil, fmt.Errorf("%w: stack %s has no proposal or pending plan %s. Only plans made by this running server's plan tool are pending here: a waiting plan is lost when the server stops, and one the stack has moved past is removed", ErrRefNotFound, st.Name, ref)
	case 1:
	default:
		return "", nil, nil, fmt.Errorf("%w: %q matches %d proposals (%s) -- give more characters", ErrRefAmbiguous, ref, len(matches), strings.Join(matches, ", "))
	}
	id = matches[0]
	if inLedger == 1 {
		return id, nil, nil, nil
	}
	draft, ok, err := st.waitingPlan(ctx, id)
	if errors.As(err, new(alteredPlan)) {
		return id, nil, nil, err
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("why: %w", err)
	}
	if !ok {
		d, err := st.answerTo(ctx, id)
		if err != nil {
			return "", nil, nil, fmt.Errorf("why: %w", err)
		}
		if d != nil {
			return id, nil, d, nil
		}
		// Approved or dropped since it was listed.
		return "", nil, nil, fmt.Errorf("why: plan %s is no longer pending. Ask again", id)
	}
	return id, draft, nil, nil
}

// neverCreated is the refusal for an address that recorded proposals of
// st's create, when none of those creates has taken effect (UBI-337,
// UBI-336). It is nil if no proposal creates it. The caller has found that
// ProposalsForAddress lists none: that rule, which the CLI shares, counts
// a create only once it has been applied.
func neverCreated(ledger *core.Ledger, st *servedStack, addr core.Address) error {
	chain, err := ledger.Chain()
	if err != nil {
		return fmt.Errorf("why: %w", err)
	}
	var newest *core.Proposal
	n := 0
	for _, p := range ownProposals(chain, st.Name) {
		if p.SetsOutToCreate(addr) {
			newest = p
			n++
		}
	}
	if newest == nil {
		return nil
	}
	attempts, err := ledger.ApplyAttempts(newest.ID)
	if err != nil {
		return fmt.Errorf("why: %w", err)
	}
	outcome := changeOutcome(newest.Kind, attempts, addr)
	explained := outcome
	if meaning := wordMeanings[outcome]; meaning != "" {
		explained += " (" + meaning + ")"
	}
	if msg := lastError(attempts, addr, outcome, whyMaxErrorBytes); msg != "" {
		explained += ". The error: " + msg
	}
	if n == 1 {
		return fmt.Errorf("%s is not known to have been created, so there is no verdict on it. Proposal %s creates it, and that create has not taken effect: its outcome is %s. Call why with that id as the subject", addr, newest.ID, explained)
	}
	return fmt.Errorf("%s is not known to have been created, so there is no verdict on it. %d proposals create it, and none of those creates has taken effect. The newest is %s, where its outcome is %s. Call why with that id as the subject", addr, n, newest.ID, explained)
}

func whyAddress(ledger *core.Ledger, st *servedStack, addr core.Address, attribute string, out *whyServedJSON) error {
	proposals, err := ledger.ProposalsForAddress(addr)
	if err != nil {
		return fmt.Errorf("why: %w", err)
	}
	proposals = ownProposals(proposals, st.Name)
	if len(proposals) == 0 {
		if err := neverCreated(ledger, st, addr); err != nil {
			return err
		}
		return fmt.Errorf("no proposal in stack %s touches %s. The stacks tool lists the addresses it holds", st.Name, addr)
	}
	index := map[string]int{}
	for i := len(proposals) - 1; i >= 0; i-- {
		rec, err := buildServedRecord(ledger, st, proposals[i], &addr)
		if err != nil {
			return err
		}
		index[proposals[i].ID] = len(out.Records)
		out.Records = append(out.Records, rec)
	}
	at := func(id string) *int {
		if i, ok := index[id]; ok {
			return &i
		}
		return nil
	}

	blame, err := core.Blame(ledger, addr)
	if err != nil {
		return fmt.Errorf("why: %w", err)
	}
	if blame.Destroyed && blame.DestroyedBy != nil {
		out.DestroyedBy = at(blame.DestroyedBy.ProposalID)
	}
	for _, e := range blame.Entries {
		a := whyServedAttribute{Path: e.Path, Redacted: e.Redacted, SetBy: at(e.ProposalID)}
		if !e.Redacted {
			a.Value = e.Value
		}
		if a.SetBy != nil && out.Records[*a.SetBy].Kind == core.KindDriftAdopt {
			a.OutsideUbx = "ubx did not set this. It was changed outside ubx, and keeping it was approved"
		}
		out.Attributes = append(out.Attributes, a)
	}

	if attribute != "" {
		if blame.Destroyed && out.DestroyedBy == nil {
			return fmt.Errorf("%s was destroyed, so it has no current attribute %s. Ask without attribute for its history", addr, attribute)
		}
		if blame.Destroyed {
			return fmt.Errorf("%s was destroyed by %s, so it has no current attribute %s. Ask without attribute for its history", addr, blame.DestroyedBy.ProposalID, attribute)
		}
		matched := matchAttribute(out.Attributes, attribute)
		if len(matched) == 0 {
			for _, keys := range attrpath.OldReadings(attribute) {
				if as := attrpath.Of(keys...); as != attribute && len(matchAttribute(out.Attributes, as)) > 0 {
					return fmt.Errorf("%s has no current attribute %s. A key with a dot in it has to be quoted: %s", addr, attribute, as)
				}
			}
			return fmt.Errorf("%s has no current attribute %q. Ask without attribute to get every path it has", addr, attribute)
		}
		out.Attribute = attribute
		out.Attributes = matched
		decided := map[int]bool{}
		for _, a := range matched {
			if a.SetBy == nil {
				out.Verdict, out.VerdictWhy = madeUnderAnotherStack(st, "set the current value of "+a.Path)
				return nil
			}
			decided[*a.SetBy] = true
		}
		out.Verdict, out.VerdictWhy = weakestVerdict(out.Records, decided)
		if len(decided) > 1 {
			out.VerdictWhy = fmt.Sprintf("%s is an object whose leaves were set by %d different records; this is the weakest of them: %s", attribute, len(decided), out.VerdictWhy)
		}
		return nil
	}

	switch {
	case blame.Destroyed && out.DestroyedBy == nil:
		out.Verdict, out.VerdictWhy = madeUnderAnotherStack(st, "destroyed it")
	case blame.Destroyed:
		out.Verdict, out.VerdictWhy = verdictOfRecord(out.Records[*out.DestroyedBy])
		if slices.ContainsFunc(proposals, func(p *core.Proposal) bool { return p.ID == blame.DestroyedBy.ProposalID && p.RecordsGone(addr) }) {
			out.VerdictWhy = "it is gone, and ubx did not destroy it; the verdict is for the record that says so: " + out.VerdictWhy
		} else {
			out.VerdictWhy = "destroyed; the verdict is for the record that destroyed it: " + out.VerdictWhy
		}
	default:
		last, found, err := ledger.LastContributor(addr)
		if err != nil {
			return fmt.Errorf("why: %w", err)
		}
		if found {
			if i := at(last.ID); i != nil {
				out.Verdict, out.VerdictWhy = verdictOfRecord(out.Records[*i])
			} else {
				out.Verdict, out.VerdictWhy = madeUnderAnotherStack(st, "set its current value")
			}
			return nil
		}
		// Nothing holds a current value: every create was approved but
		// none has applied. The newest record is the latest decision.
		out.Verdict, out.VerdictWhy = verdictOfRecord(out.Records[0])
		out.VerdictWhy = "no current value: no record touching it has applied yet. The verdict is for the newest record: " + out.VerdictWhy
	}
	return nil
}

// madeUnderAnotherStack is the verdict when what the subject holds now
// came from a proposal that is not st's own, which is not in records. A
// shared ledger can hold one from before a destroy was held to its own
// stack (UBI-333). Saying nothing would leave the verdict to a record
// that did not decide it. No tool shows that proposal, so the text says
// where a person finds it: only a git-local ledger is ever shared, and
// there each proposal is a file.
func madeUnderAnotherStack(st *servedStack, did string) (string, string) {
	return verdictNotReverifiable, fmt.Sprintf("the change that %s was not made under stack %s, so it is not in these records and they do not show who approved it. No tool shows it. Its proposal is one of the files in proposals/ of this stack's ledger, where the person who runs this server can read it", did, st.Name)
}

// matchAttribute finds attribute among the current attributes: one leaf,
// or every leaf under an object path. A leading "config." is the
// plan's way of writing a path and is accepted when the path itself is
// not an attribute. So is a key that is quoted and need not be.
func matchAttribute(attrs []whyServedAttribute, attribute string) []whyServedAttribute {
	find := func(path string) []whyServedAttribute {
		path, err := attrpath.Canonical(path)
		if err != nil {
			return nil
		}
		var m []whyServedAttribute
		for _, a := range attrs {
			if attrpath.Within(a.Path, path) {
				m = append(m, a)
			}
		}
		return m
	}
	if m := find(attribute); len(m) > 0 {
		return m
	}
	if rest, ok := strings.CutPrefix(attribute, "config."); ok {
		return find(rest)
	}
	return nil
}

func buildServedRecord(ledger *core.Ledger, st *servedStack, p *core.Proposal, addr *core.Address) (whyServedRecord, error) {
	rec := whyServedRecord{
		Proposal:   p.ID,
		Kind:       p.Kind,
		Summary:    p.Intent.Summary,
		ResolvedAt: p.Resolution.ResolvedAt,
	}
	if a := p.Acceptance; a != nil {
		rec.AcceptedAt = a.AcceptedAt
		rec.Acceptance = &whyServedAcceptance{Method: a.Method, Approvers: a.Approvers, RenderedHash: a.RenderedHash,
			Platform: a.Platform, PRNumber: a.PRNumber, MergeSHA: a.MergeSHA, ReviewComment: a.ReviewComment}
		if rec.Acceptance.Approvers == nil {
			rec.Acceptance.Approvers = []string{}
		}
		c, err := checkAcceptance(ledger, p)
		if err != nil {
			return rec, fmt.Errorf("why: %w", err)
		}
		rec.Check, rec.CheckDetail, rec.Outcome = checkOf(c), c.Note, c.Outcome
	}

	sources, err := servedSources(ledger, p, addr)
	if err != nil {
		return rec, err
	}
	rec.Sources = sources

	if p.Kind == core.KindDriftAdopt || p.Kind == core.KindDriftRevert {
		if actors := core.AttributedActors(p); len(actors) > 0 {
			rec.Attribution = &whyServedAttrib{Actors: actors}
		} else if reason, backend := core.UnattributedNote(p); reason != "" {
			rec.Attribution = &whyServedAttrib{UnattributedReason: reason, Backend: backend}
		}
	}

	var attempts []*core.ApplyRecord
	if p.Kind == core.KindChange || p.Kind == core.KindDriftRevert {
		attempts, err = ledger.ApplyAttempts(p.ID)
		if err != nil {
			return rec, fmt.Errorf("why: %w", err)
		}
		if len(attempts) > 0 {
			rec.Applied = &whyServedApplied{Outcome: proposalOutcome(p, attempts), Attempts: len(attempts), Runs: servedRuns(p, attempts), Steps: servedSteps(attempts, addr)}
			if last := attempts[len(attempts)-1]; last.Summary != nil {
				rec.Applied.FinishedAt = last.Summary.FinishedAt
			}
		}
	}

	changes, others, err := servedChanges(p, addr, attempts)
	if err != nil {
		return rec, fmt.Errorf("why: %w", err)
	}
	rec.Changes = changes
	if p.Settings != nil {
		diffs, err := p.Settings.Diffs()
		if err != nil {
			return rec, fmt.Errorf("why: %w", err)
		}
		rec.Settings = slices.DeleteFunc(diffs, core.SettingDiff.Unchanged)
	}
	if addr != nil {
		rec.OtherResources = &others
	}

	if rec.WrongPlace, err = wrongPlaces(ledger, p.ID); err != nil {
		return rec, fmt.Errorf("why: %w", err)
	}
	rec.WrongPlace = slices.DeleteFunc(rec.WrongPlace, func(w wrongPlaceJSON) bool { return addr != nil && w.Address != addr.String() })

	rec.Dialogue = servedDialogue(st.at, p)
	return rec, nil
}

// checkOf names verify's decision about one acceptance. An unrecognized
// method is failed, as countFailedAcceptance already counts it.
func checkOf(c acceptanceCheckJSON) string {
	switch {
	case c.OK && c.Method == "local":
		return checkConvenience
	case c.OK:
		return checkVerified
	case c.RemovedMethod:
		return checkRemovedMethod
	case c.Inconclusive:
		return checkInconclusive
	default:
		return checkFailed
	}
}

func verdictOfRecord(r whyServedRecord) (string, string) {
	if r.Acceptance == nil {
		return verdictUnapproved, fmt.Sprintf("proposal %s is in the ledger without an acceptance", r.Proposal)
	}
	who := strings.Join(r.Acceptance.Approvers, ", ")
	if who == "" {
		who = "an approver the method does not name"
	}
	verdict, why := verdictOfAcceptance(r, who)
	if r.Kind == core.KindDriftAdopt {
		why = "this was changed outside ubx, and not by it. What the verdict is about is keeping it: " + why
	}
	return verdict, why
}

func verdictOfAcceptance(r whyServedRecord, who string) (string, string) {
	switch r.Check {
	case checkVerified:
		return verdictApproved, fmt.Sprintf("approved by %s via %s; %s", who, r.Acceptance.Method, r.CheckDetail)
	case checkFailed:
		return verdictFailed, fmt.Sprintf("the acceptance of %s does not re-check: %s", r.Proposal, r.CheckDetail)
	default:
		return verdictNotReverifiable, fmt.Sprintf("approved by %s via %s, which cannot be checked again from the ledger: %s", who, methodLabel(r.Acceptance.Method), r.CheckDetail)
	}
}

func verdictRank(v string) int {
	switch v {
	case verdictFailed:
		return 0
	case verdictUnapproved:
		return 1
	case verdictNotReverifiable:
		return 2
	default:
		return 3
	}
}

func weakestVerdict(records []whyServedRecord, decided map[int]bool) (string, string) {
	idx := make([]int, 0, len(decided))
	for i := range decided {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	verdict, detail := verdictApproved, ""
	for n, i := range idx {
		v, d := verdictOfRecord(records[i])
		if n == 0 || verdictRank(v) < verdictRank(verdict) {
			verdict, detail = v, d
		}
	}
	return verdict, detail
}

// withoutCredentials is s as why returns it. A promotion recorded before
// UBI-340 can have credentials in base, the source stack's store address.
func withoutCredentials(s core.IntentSource) core.IntentSource {
	s.Base = core.LedgerName(s.Base)
	return s
}

// servedSources lists p's sources: its document-level intent.sources,
// then the resource-level sources on its creates, modifies and destroys
// (for addr only, when addr is given). A blueprint source on a restore
// entry is marked as carried forward from the head the restore restored.
func servedSources(ledger *core.Ledger, p *core.Proposal, addr *core.Address) ([]whyServedSource, error) {
	var out []whyServedSource
	restoredHead := ""
	for _, s := range p.Intent.Sources {
		if s.Kind == core.IntentSourceRestore && restoredHead == "" {
			restoredHead = s.Ref
		}
		out = append(out, whyServedSource{IntentSource: withoutCredentials(s)})
	}
	add := func(a core.Address, sources []core.IntentSource) error {
		if addr != nil && a != *addr {
			return nil
		}
		for _, s := range sources {
			src := whyServedSource{Address: a.String(), IntentSource: withoutCredentials(s)}
			if s.Kind == "blueprint" && restoredHead != "" {
				cf, err := carriedForward(ledger, p.ID, restoredHead, a, s)
				if err != nil {
					return err
				}
				src.CarriedForward = cf
			}
			out = append(out, src)
		}
		return nil
	}
	for _, raw := range p.Delta.Creates {
		var node struct {
			Stack   string              `json:"stack"`
			Type    string              `json:"type"`
			Name    string              `json:"name"`
			Sources []core.IntentSource `json:"sources"`
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			continue
		}
		if err := add(core.Address{Stack: node.Stack, Type: node.Type, Name: node.Name}, node.Sources); err != nil {
			return nil, err
		}
	}
	for _, m := range p.Delta.Modifies {
		if err := add(m.Target, m.Sources); err != nil {
			return nil, err
		}
	}
	for _, d := range p.Delta.Destroys {
		if err := add(d.Address, d.Sources); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// carriedForward works out where a restore got a blueprint source from.
// Restore folds provenance from the head it restores (FoldSourcesAt), so
// the same fold, asked which entry it read the sources from, names the
// origin. When that origin is itself a restore, the walk follows it back,
// so From names the entry that recorded the blueprint call. A source the
// fold does not reproduce is still marked as carried, without a From.
func carriedForward(ledger *core.Ledger, restoreID, head string, addr core.Address, s core.IntentSource) (*whyCarriedForward, error) {
	cf := &whyCarriedForward{ByRestore: restoreID, RestoredHead: head}
	for depth := 0; depth < maxCarriedForwardDepth; depth++ {
		sources, from, found, err := ledger.SourcesOriginAt(head, addr)
		if err != nil {
			if errors.Is(err, core.ErrProposalNotFound) {
				break
			}
			return nil, fmt.Errorf("why: %w", err)
		}
		if !found || from == nil || !containsSource(sources, s) {
			break
		}
		cf.From = from.ID
		next := ""
		for _, is := range from.Intent.Sources {
			if is.Kind == core.IntentSourceRestore {
				next = is.Ref
				break
			}
		}
		if next == "" || next == head {
			break
		}
		head = next
	}
	if cf.From != "" {
		cf.Note = fmt.Sprintf("carried forward by restore %s from ledger head %s; the blueprint call that produced it was recorded by %s, before blueprints were removed in ADR 0008. This restore did not run a blueprint", restoreID, cf.RestoredHead, cf.From)
	} else {
		cf.Note = fmt.Sprintf("carried forward by restore %s from ledger head %s; this restore did not run a blueprint", restoreID, cf.RestoredHead)
	}
	return cf, nil
}

func containsSource(sources []core.IntentSource, s core.IntentSource) bool {
	for _, c := range sources {
		if c.Kind == s.Kind && c.Ref == s.Ref && c.Declaration == s.Declaration {
			return true
		}
	}
	return false
}

// servedDialogue reports p's captured `ubx chat` conversation, if its
// intent.sources names one, and returns it only when it is inside root
// and still matches the content_hash the proposal recorded.
func servedDialogue(at ledgerPlace, p *core.Proposal) *whyServedDialogue {
	for _, s := range p.Intent.Sources {
		if s.Kind != core.SourceKindDialogue {
			continue
		}
		d := &whyServedDialogue{Ref: s.Ref}
		if !filepath.IsLocal(s.Ref) {
			d.Status = dialogueOutsideRoot
			d.Detail = "the recorded ref is not a path inside the stack root, so it is not read"
			return d
		}
		if at.remote() { // no directory, and the one that ubx runs in is not the stack's
			d.Status = dialogueMissing
			d.Detail = "the proposal names this file, and a stack whose ledger is in a remote store has no root that it could be in"
			return d
		}
		data, err := os.ReadFile(filepath.Join(at.dir, s.Ref))
		switch {
		case os.IsNotExist(err):
			d.Status = dialogueMissing
			d.Detail = "the proposal names this file and it is not in the stack root"
			return d
		case err != nil:
			d.Status = dialogueUnreadable
			d.Detail = err.Error()
			return d
		}
		if s.ContentHash == "" {
			d.Status = dialogueNoContentHash
			d.Detail = "the source records no content_hash, so the file cannot be shown to be the conversation the proposal was made from"
			return d
		}
		sum := sha256.Sum256(data)
		if got := "sha256:" + hex.EncodeToString(sum[:]); got != s.ContentHash {
			d.Status = dialogueHashMismatch
			d.Detail = fmt.Sprintf("the file hashes to %s, not the %s the proposal recorded: it changed after the proposal was made", got, s.ContentHash)
			return d
		}
		var dlg resolver.Dialogue
		if err := json.Unmarshal(data, &dlg); err != nil {
			d.Status = dialogueUnreadable
			d.Detail = "not a captured dialogue: " + err.Error()
			return d
		}
		d.Status = dialogueRead
		d.Conversation = &dlg
		return d
	}
	return nil
}
