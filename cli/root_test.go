package cli

import (
	"strings"
	"testing"
)

func TestNewRootCmd_HasVersionSubcommand(t *testing.T) {
	root := NewRootCmd()
	cmd, _, err := root.Find([]string{"version"})
	if err != nil {
		t.Fatalf("find version cmd: %v", err)
	}
	if cmd.Name() != "version" {
		t.Fatalf("got %q, want %q", cmd.Name(), "version")
	}
}

// removedCommands are what ADR 0005 took out.
var removedCommands = []string{"destroy", "propose", "restore", "alias", "terminate", "blame", "history", "addresses", "why", "status"}

// TestRemovedCommands: nothing is left in their place, so cobra answers for
// them like any other unknown word. TestTexts_NameOnlyWhatExists sees to it
// that nothing sends anyone to them.
func TestRemovedCommands(t *testing.T) {
	for _, name := range removedCommands {
		_, err := runUbx(t, nil, name, "payments.fake_widget.primary")
		if want := `unknown command "` + name + `" for "ubx"`; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("ubx %s: got %v, want %s", name, err, want)
		}
	}
}
