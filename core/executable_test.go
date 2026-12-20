package core

import (
	"errors"
	"strings"
	"testing"
)

// ADR 0009 part 3's method table, and part 2 for loopback, against
// CheckExecutable directly. The end-to-end cases, through apply with a
// real approval page, are in cli/mcp_apply_verify_test.go.
func TestCheckExecutable_MethodTable(t *testing.T) {
	l := Open(t.TempDir())
	hash, stored, err := l.StageRender(sampleProposal())
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) == 0 {
		t.Fatal("nothing staged")
	}

	cases := []struct {
		name     string
		a        *Acceptance
		wantTier string
		wantErr  string
	}{
		{"loopback, render intact", &Acceptance{Method: MethodLoopback, RenderedHash: hash}, AcceptanceTierLoopback, ""},
		{"local", &Acceptance{Method: MethodLocal}, AcceptanceTierConvenience, ""},
		{"loopback, no rendered_hash", &Acceptance{Method: MethodLoopback}, "", "carries no rendered_hash"},
		{"loopback, malformed rendered_hash", &Acceptance{Method: MethodLoopback, RenderedHash: "abc"}, "", "is not a 64-character hash"},
		{"loopback, render missing", &Acceptance{Method: MethodLoopback, RenderedHash: strings.Repeat("0", 64)}, "", "no such render is stored"},
		{"pr_merge", &Acceptance{Method: "pr_merge"}, "", RemovedAcceptanceMethod("pr_merge")},
		{"pr_review", &Acceptance{Method: "pr_review"}, "", RemovedAcceptanceMethod("pr_review")},
		{"unknown", &Acceptance{Method: "crypto"}, "", `acceptance method is "crypto"`},
		{"empty", &Acceptance{}, "", "acceptance method is empty"},
		{"nil", nil, "", "has no acceptance"},
	}
	for _, c := range cases {
		p := sampleProposal()
		p.ID = strings.Repeat("c", 64)
		p.Acceptance = c.a
		tier, err := l.CheckExecutable(p)
		if c.wantErr == "" {
			if err != nil || tier != c.wantTier {
				t.Errorf("%s: tier %q err %v, want tier %q", c.name, tier, err, c.wantTier)
			}
			continue
		}
		if !errors.Is(err, ErrAcceptanceNotExecutable) || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err %v, want ErrAcceptanceNotExecutable saying %q", c.name, err, c.wantErr)
		}
		if tier != "" {
			t.Errorf("%s: refused but returned tier %q", c.name, tier)
		}
	}
}
