package cli

import (
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
)

// clearJSON is one core.RecordedInClear.
type clearJSON struct {
	Address  string `json:"address"`
	Path     string `json:"path"`
	Proposal string `json:"proposal"`
}

func recordedInClear(l *core.Ledger) ([]clearJSON, error) {
	found, err := l.RecordedInClear()
	if err != nil {
		return nil, err
	}
	var out []clearJSON
	for _, f := range found {
		out = append(out, clearJSON{Address: f.Address.String(), Path: f.Path, Proposal: f.Proposal})
	}
	return out, nil
}

// warnRecordedInClear tells a person which secrets they have to rotate.
func warnRecordedInClear(errOut io.Writer, l *core.Ledger) {
	found, err := recordedInClear(l)
	if err != nil {
		fmt.Fprintf(errOut, "warning: %v\n", err)
		return
	}
	if len(found) == 0 {
		return
	}
	fmt.Fprintf(errOut, "warning: this ledger's files hold the value of a sensitive attribute in clear. ubx does not show it, and it can't be taken out. Rotate it if you have not since:\n")
	for _, f := range found {
		fmt.Fprintf(errOut, "  %s: %s (from proposal %s)\n", f.Address, f.Path, displayHash(f.Proposal, false))
	}
}
