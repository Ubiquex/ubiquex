package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// wrongPlaceJSON is one core.Misplaced.
type wrongPlaceJSON struct {
	Proposal  string   `json:"proposal"`
	Address   string   `json:"address"`
	Path      string   `json:"path"`      // as recorded
	MeantFor  []string `json:"meant_for"` // more than one if the ledger does not say which
	WentTo    string   `json:"went_to"`
	AppliedAt string   `json:"applied_at"`
	Detail    string   `json:"detail"`
}

// wrongPlaces is what core.MisplacedChanges says of these proposals, or of the
// whole ledger.
func wrongPlaces(l *core.Ledger, proposals ...string) ([]wrongPlaceJSON, error) {
	found, err := l.MisplacedChanges(proposals...)
	if err != nil {
		return nil, err
	}
	var out []wrongPlaceJSON
	for _, m := range found {
		does := "changed"
		if m.Removed {
			does = "removed"
		}
		detail := fmt.Sprintf("an older ubx recorded this as applied, but it %s %s, and the change was meant for %s", does, m.Took, m.Meant[0])
		if len(m.Meant) > 1 {
			detail = fmt.Sprintf("an older ubx recorded this as applied. It %s %s, and the change can have been meant for %s. The ledger does not say which", does, m.Took, strings.Join(m.Meant, " or for "))
		}
		out = append(out, wrongPlaceJSON{Proposal: m.Proposal, Address: m.Address.String(), Path: m.Path, MeantFor: m.Meant, WentTo: m.Took, AppliedAt: m.At, Detail: detail})
	}
	return out, nil
}

// renderWrongPlaces is what a person reads of them.
func renderWrongPlaces(out io.Writer, st func(hash string) string, places []wrongPlaceJSON, indent string) {
	if len(places) == 0 {
		return
	}
	fmt.Fprintf(out, "%swrong place: %d change(s) went to another attribute than they were meant for, or may have, because a key has a dot in it. `ubx scan` shows what is there now\n", indent, len(places))
	for _, w := range places {
		fmt.Fprintf(out, "%s  %s: %s in %s: %s\n", indent, w.Address, w.Path, st(w.Proposal), w.Detail)
	}
}
