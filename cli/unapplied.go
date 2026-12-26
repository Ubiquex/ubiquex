package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// writeUnappliedCreatesNote says, on the receipt of a plan, that an approved
// change creates the same address and has not been applied (UBI-348). It is
// not a refusal: this plan may be meant to replace that one.
func writeUnappliedCreatesNote(w io.Writer, st *styler, unapplied []core.UnappliedCreate) {
	if len(unapplied) == 0 {
		return
	}
	fmt.Fprintln(w, "  "+st.Yellow("already approved, and not applied yet:"))
	for _, u := range unapplied {
		fmt.Fprintf(w, "    %s is created by proposal %s too\n", u.Address, st.Hash(u.ProposalID))
	}
	fmt.Fprintln(w, st.Dim("    whichever is applied first, the other is then refused"))
	fmt.Fprintln(w)
}

// unappliedCreatesNext is the same for the next string of the plan tool.
func unappliedCreatesNext(unapplied []core.UnappliedCreate) string {
	if len(unapplied) == 0 {
		return ""
	}
	var each []string
	for _, u := range unapplied {
		each = append(each, u.Address+" by proposal "+u.ProposalID)
	}
	return "Tell the human that an approved change that has not been applied yet already creates some of this: " + strings.Join(each, "; ") +
		". Whichever is applied first, the other is then refused. "
}
