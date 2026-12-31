package cli

import (
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
)

// writeUnappliedNote says, on the receipt of a plan, that an approved change
// that has not been applied touches the same address (UBI-348, UBI-353). It
// is not a refusal: this plan may be meant to replace that one.
func writeUnappliedNote(w io.Writer, st *styler, unapplied []core.UnappliedChange) {
	if len(unapplied) == 0 {
		return
	}
	fmt.Fprintln(w, "  "+st.Yellow("already approved, and not applied yet:"))
	for _, u := range unapplied {
		tried := ""
		if u.ResultUnknown {
			tried = ", which was tried, with an unknown result"
		}
		fmt.Fprintf(w, "    %s: proposal %s is to %s it%s\n", u.Address, st.Hash(u.ProposalID), u.Op, tried)
	}
	fmt.Fprintln(w, st.Dim("    whichever is applied first, the other is then refused"))
	fmt.Fprintln(w)
}

// unappliedNext is the same for the next string of the plan tool.
func unappliedNext(unapplied []core.UnappliedChange) string {
	if len(unapplied) == 0 {
		return ""
	}
	var each []string
	for _, u := range unapplied {
		tried := ""
		if u.ResultUnknown {
			tried = " (tried, with an unknown result)"
		}
		each = append(each, fmt.Sprintf("proposal %s is to %s %s%s", u.ProposalID, u.Op, u.Address, tried))
	}
	return "Tell the human that approved changes that have not been applied yet touch some of the same resources: " + shortList(each, "; ", "history has") +
		". Whichever is applied first, the other is then refused. "
}

// renderEarlierCreates warns the person at the terminal about a create of
// something that may be there already, as the approval page does (UBI-353).
func renderEarlierCreates(out io.Writer, st *styler, inputs []core.ResolutionInput) {
	for _, in := range inputs {
		if in.IsEarlierCreate() {
			fmt.Fprintf(out, "%s %s may be there already: proposal %s asked for it to be created, and nobody knows whether that went through. Look for it at the provider before you approve. If it is there, this makes a second one\n",
				st.Yellow("warning:"), in.Resource, st.Hash(in.From))
		}
	}
}

// earlierCreatesNext is the same for the next string of the plan tool.
func earlierCreatesNext(inputs []core.ResolutionInput) string {
	var each []string
	for _, in := range inputs {
		if in.IsEarlierCreate() {
			each = append(each, in.Resource+" (proposal "+in.From+")")
		}
	}
	if len(each) == 0 {
		return ""
	}
	return "An earlier create of this may have gone through, and nobody knows: " + shortList(each, "; ", "the approval page has") +
		". Tell the human to look for it at the provider before they approve. If it is there, approving this plan makes a second one, and it has to be adopted instead, with `ubx scan --lookup` and `ubx accept`. "
}
