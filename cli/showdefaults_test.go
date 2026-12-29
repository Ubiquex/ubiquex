package cli

import (
	"strings"
	"testing"
)

// TestResolveShowDefaults: the plan's defaults are shown, unless a flag says
// otherwise, and the two flags don't go together.
func TestResolveShowDefaults(t *testing.T) {
	for flag, want := range map[string]bool{"": true, "--show-defaults": true, "--hide-defaults": false} {
		cmd := newPlanCmd()
		if flag != "" {
			if err := cmd.ParseFlags([]string{flag}); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := resolveShowDefaults(cmd); err != nil || got != want {
			t.Errorf("%q: %v, %v", flag, got, err)
		}
	}
	cmd := newPlanCmd()
	if err := cmd.ParseFlags([]string{"--show-defaults", "--hide-defaults"}); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveShowDefaults(cmd); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("both: %v", err)
	}
}
