package cli

import (
	"fmt"
	"io"

	"github.com/ubiquex/ubiquex/core"
)

// settingsNotUsed is what a person or an agent is told once settings are
// recorded. ubx still reads .ubx/config for all of them (UBI-382).
const settingsNotUsed = "This version of ubx records them and does not use them yet: it still takes the stack's providers, its secrets and the rest from .ubx/config."

// writeSettings writes what the approval page says about the settings that p
// changes, if it changes any.
func writeSettings(out io.Writer, p *core.Proposal) error {
	if p.Settings == nil {
		return nil
	}
	lines, err := core.SettingsText(p.Settings, p.Stack)
	if err != nil {
		return err
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
	return nil
}
