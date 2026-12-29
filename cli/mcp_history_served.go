package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// The served history tool (UBI-306; ADR 0005, design in
// ubiquex-knowledge/plans/cli-to-mcp-migration.md §5). What has happened
// in one served stack, newest first, in pages.
//
// It returns only the named stack's proposals: one git-local ledger can hold
// several stacks', and the others in it are not served
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md,
// 2026-12-20 amendment). It marks an acceptance whose method no longer
// exists. And it says what became of each proposal, and of each resource in
// it, so that what has happened in a stack can be told from one answer
// (UBI-349).

type historyServedInput struct {
	Stack  string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many proposals to return, newest first (default 50, maximum 500)"`
	Before string `json:"before,omitempty" jsonschema:"optional: a full 64-character proposal id from this stack's history. Returns the proposals older than it, not including it. To page back, pass the id of the last entry of the previous answer"`
}

// historyServedToolDescription is everything the model knows about what
// history covers. Its claims are in TestMCP_DescriptionClaimsAreTested.
const historyServedToolDescription = "List what has happened in a served stack: its proposals, newest first, each with its id, kind, summary and outcome, " +
	"and who accepted it, when and by what method. " +
	"An entry is a change somebody approved, not one that happened: outcome says whether it did. applied: all of it took effect. partially_applied: some of it did. " +
	"failed: it was tried and nothing in it is known to have taken effect. refused: ubx stopped before changing anything. not_applied: it was approved and no apply has been run. " +
	"unfinished: an apply began and recorded no end. recorded: an adoption or adopted drift, which only writes down what was already there, or settings, a change of the stack's own settings, which touches no resource. " +
	"restored on an entry is the proposal that a restore takes the stack back to; it has none if the entry is no restore. outcome says of a restore, too, whether it took effect. " +
	"creates, changes and terminates count what it set out to do. resources is what became of each one: its address, op, outcome, and the error, cut short, if it did not take effect; " +
	"there, unknown means the provider was asked and ubx cannot tell whether it was done. The last such outcome in the ledger counts, whatever an earlier attempt gave. " +
	"apply_finished_at is when its last apply ended. words explains the outcomes in the answer. " +
	"If the resources of a page do not fit in one answer, resources_omitted counts the ones left out of an entry; its outcome covers them. " +
	"Use this for questions about the past. state reports only what the stack holds now: a resource that was created and later destroyed is gone from state, " +
	"while its proposals stay here, so a stack with no resources can still have a history. " +
	"Returns only the named stack's proposals, and total counts only those. " +
	"Returns at most limit entries. truncated is true when the stack has older proposals than the last one returned; to get them, call again with before set to that entry's id. " +
	"total is always the stack's whole history, whatever before and limit are. " +
	"accepted_via is the acceptance method as recorded; removed_method marks one that no longer exists, kept as history. " +
	"This answers what has happened by itself. Only for more about one entry, pass an id to why: whether its approval still holds, which this does not check, what the proposal changed, with the values before and after, and every step and error of its applies. " +
	"Reads the stack's ledger only; it never contacts a provider and writes nothing."

func registerServedHistoryTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "history",
		Description: historyServedToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in historyServedInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(ctx, in.Stack)
		if err != nil {
			return nil, nil, err
		}
		if in.Before != "" && !core.IsHash(in.Before) {
			return nil, nil, fmt.Errorf("before must be a full 64-character proposal id, as history returns it, got %q", in.Before)
		}
		ledger, closeLedger, err := st.openLedgerToFold(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("history: %w", err)
		}
		defer closeLedger()
		chain, err := ledger.Chain()
		if err != nil {
			return nil, nil, fmt.Errorf("history: %w", err)
		}
		out, err := servedHistory(ledger, chain, st.Name, in.Before, historyToolLimit(in.Limit))
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})
}

// servedHistory is one page of stack's history out of chain (oldest
// first, every stack the ledger holds).
// Total and Truncated are about this stack alone, and Truncated is about
// what is older than this page, so on the last page it is false however
// many newer proposals before skipped.
//
// before is looked up only among the stack's own proposals. An id that is
// another stack's and one that is nobody's therefore take the same path
// to the same refusal, which must not say which it was: the other stack
// is not served, and that it has a given proposal is its own history.
func servedHistory(ledger *core.Ledger, chain []*core.Proposal, stack, before string, limit int) (*historyJSON, error) {
	var own []*core.Proposal
	end := -1
	for _, p := range chain {
		if p.Stack != stack {
			continue
		}
		if p.ID == before {
			end = len(own)
		}
		own = append(own, p)
	}
	page := own
	if before != "" {
		if end < 0 {
			return nil, fmt.Errorf("before %s is not in stack %s's history. Pass the id of an entry history returned for this stack, or leave before out to start from the newest", before, stack)
		}
		page = own[:end]
	}
	out := historyToJSON(page, limit)
	out.Total = stackProposalCount(chain, stack)
	for i := range out.Entries {
		out.Entries[i].RemovedMethod = core.RemovedAcceptanceMethod(out.Entries[i].AcceptedVia) != ""
	}
	if err := historyOutcomes(ledger, page, &out); err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	return &out, nil
}

const (
	// historyMaxResourceBytes is how much of one answer the entries'
	// resources may take, as JSON.
	historyMaxResourceBytes = 48 << 10
	// historyMaxErrorBytes is how much of an error an entry repeats.
	historyMaxErrorBytes = 300
)

// historyOutcomes fills in what became of each entry of out, which are the
// newest of page's proposals, newest first.
func historyOutcomes(ledger *core.Ledger, page []*core.Proposal, out *historyJSON) error {
	out.Words = words{}
	left := historyMaxResourceBytes
	for i := range out.Entries {
		e, p := &out.Entries[i], page[len(page)-1-i]
		attempts, err := ledger.ApplyAttempts(p.ID)
		if err != nil {
			return err
		}
		e.Outcome = proposalOutcome(p, attempts)
		e.Restored = p.RestoredFrom()
		out.Words.add(e.Outcome)
		if n := len(attempts); n > 0 && attempts[n-1].Summary != nil {
			e.ApplyFinishedAt = attempts[n-1].Summary.FinishedAt
		}
		for _, target := range proposalTargets(p) {
			r := historyResourceJSON{Address: target.addr.String(), Op: target.op, Outcome: changeOutcome(p.Kind, attempts, target.addr)}
			r.Error = lastError(attempts, target.addr, r.Outcome, historyMaxErrorBytes)
			b, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if len(b) > left {
				e.ResourcesOmitted++
				continue
			}
			left -= len(b)
			e.Resources = append(e.Resources, r)
			out.Words.add(r.Outcome)
		}
	}
	return nil
}

// historyToolLimit applies history's default and ceiling.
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

type historyEntryJSON struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
	// Outcome, ApplyFinishedAt, Resources and ResourcesOmitted are what became of
	// it.
	Outcome          string                `json:"outcome,omitempty"`
	ApplyFinishedAt  string                `json:"apply_finished_at,omitempty"`
	Resources        []historyResourceJSON `json:"resources,omitempty"`
	ResourcesOmitted int                   `json:"resources_omitted,omitempty"`
	// Restored is the proposal that a restore takes the stack back to.
	Restored    string   `json:"restored,omitempty"`
	ResolvedAt  string   `json:"resolved_at"`
	Creates     int64    `json:"creates"`
	Changes     int64    `json:"changes"`
	Terminates  int64    `json:"terminates"`
	Accepted    bool     `json:"accepted"`
	AcceptedAt  string   `json:"accepted_at,omitempty"`
	AcceptedBy  []string `json:"accepted_by,omitempty"`
	AcceptedVia string   `json:"accepted_via,omitempty"`
	// RemovedMethod marks an AcceptedVia that names a method that no
	// longer exists (pr_merge, pr_review; UBI-300), under the name
	// `ubx verify --json` uses for it.
	RemovedMethod bool `json:"removed_method,omitempty"`
}

// historyResourceJSON is one resource a proposal sets out to change, and
// what became of that.
type historyResourceJSON struct {
	Address string `json:"address"`
	Op      string `json:"op"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

type historyJSON struct {
	Format int `json:"format"`
	// Words explains the outcomes that are not plain on their own.
	Words   words              `json:"words,omitempty"`
	Entries []historyEntryJSON `json:"entries"`
	// Total is how many proposals the stack has, whatever the page holds.
	// Truncated says that there are older ones than the last entry: an
	// unbounded chain dumped into a model's context is a real cost with no
	// ceiling, and a silently short list would read as a complete history.
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
}

// historyToJSON is chain, oldest first, as entries, newest first, and at
// most limit of them if limit is not 0. Total counts the whole chain, never
// the emitted subset, so a truncated payload still reports how much history
// exists.
func historyToJSON(chain []*core.Proposal, limit int) historyJSON {
	emit := len(chain)
	if limit > 0 && limit < emit {
		emit = limit
	}
	payload := historyJSON{
		Format:    jsonFormatVersion,
		Entries:   make([]historyEntryJSON, 0, emit),
		Total:     len(chain),
		Truncated: emit < len(chain),
	}
	for i := len(chain) - 1; i >= 0 && len(payload.Entries) < emit; i-- {
		p := chain[i]
		entry := historyEntryJSON{
			ID:         p.ID,
			Kind:       string(p.Kind),
			Summary:    p.Intent.Summary,
			ResolvedAt: p.Resolution.ResolvedAt,
			Creates:    p.BlastRadius.Creates,
			Changes:    p.BlastRadius.Modifies,
			Terminates: p.BlastRadius.Destroys,
		}
		if p.Acceptance != nil {
			entry.Accepted = true
			entry.AcceptedAt = p.Acceptance.AcceptedAt
			entry.AcceptedBy = p.Acceptance.Approvers
			entry.AcceptedVia = p.Acceptance.Method
		}
		payload.Entries = append(payload.Entries, entry)
	}
	return payload
}
