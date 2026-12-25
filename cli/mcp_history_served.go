package cli

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// The served history tool (UBI-306; ADR 0005, design in
// ubiquex-knowledge/plans/cli-to-mcp-migration.md §5). What has happened
// in one served stack, newest first, in pages.
//
// It differs from `ubx history --json` in three ways. It returns only the
// named stack's proposals: one git-local ledger can hold several stacks',
// and the others in it are not served
// (ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md,
// 2026-12-20 amendment). It returns a page at a time. And it marks an
// acceptance whose method no longer exists.

type historyServedInput struct {
	Stack  string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many proposals to return, newest first (default 50, maximum 500)"`
	Before string `json:"before,omitempty" jsonschema:"optional: a full 64-character proposal id from this stack's history. Returns the proposals older than it, not including it. To page back, pass the id of the last entry of the previous answer"`
}

// historyServedToolDescription is everything the model knows about what
// history covers. Its claims are in TestMCP_DescriptionClaimsAreTested.
const historyServedToolDescription = "List what has happened in a served stack: its proposals, newest first, each with its id, kind, summary, " +
	"how many resources it creates, changes and terminates, and who accepted it, when and by what method. " +
	"Use this for questions about the past. state reports only what the stack holds now: a resource that was created and later destroyed is gone from state, " +
	"while its proposals stay here, so a stack with no resources can still have a history. " +
	"Returns only the named stack's proposals, and total counts only those. " +
	"Returns at most limit entries. truncated is true when the stack has older proposals than the last one returned; to get them, call again with before set to that entry's id. " +
	"total is always the stack's whole history, whatever before and limit are. " +
	"accepted_via is the acceptance method as recorded; removed_method marks one that no longer exists, kept as history. " +
	"This lists acceptances without re-checking them: pass an id to why to learn whether an approval still holds, and what the proposal changed, with the values before and after. " +
	"Reads the stack's ledger only; it never contacts a provider and writes nothing."

func registerServedHistoryTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "history",
		Description: historyServedToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in historyServedInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(in.Stack)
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
		out, err := servedHistory(chain, st.Name, in.Before, historyToolLimit(in.Limit))
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})
}

// servedHistory is one page of stack's history out of chain (oldest
// first, every stack the ledger holds). The entries are `ubx history --json`'s;
// Total and Truncated are about this stack alone, and Truncated is about
// what is older than this page, so on the last page it is false however
// many newer proposals before skipped.
//
// before is looked up only among the stack's own proposals. An id that is
// another stack's and one that is nobody's therefore take the same path
// to the same refusal, which must not say which it was: the other stack
// is not served, and that it has a given proposal is its own history.
func servedHistory(chain []*core.Proposal, stack, before string, limit int) (*historyJSON, error) {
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
	out := historyToJSONLimited(page, limit)
	out.Total = stackProposalCount(chain, stack)
	for i := range out.Entries {
		out.Entries[i].RemovedMethod = core.RemovedAcceptanceMethod(out.Entries[i].AcceptedVia) != ""
	}
	return &out, nil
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
