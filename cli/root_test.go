package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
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

// TestRemovedCommands: ADR 0005 took these out with nothing left in their
// place, so cobra answers for them like any other unknown word, and no
// help text sends anyone to them.
func TestRemovedCommands(t *testing.T) {
	removed := []string{"destroy", "propose"}
	for _, name := range removed {
		_, err := runUbx(t, nil, name, "payments.fake_widget.primary")
		if want := `unknown command "` + name + `" for "ubx"`; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("ubx %s: got %v, want %s", name, err, want)
		}
	}

	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		text := strings.Join(strings.Fields(cmd.Short+" "+cmd.Long+" "+cmd.Example+" "+cmd.Flags().FlagUsages()), " ")
		for _, name := range removed {
			if strings.Contains(text, "ubx "+name) {
				t.Errorf("the help of %q names ubx %s", cmd.CommandPath(), name)
			}
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd())
}
