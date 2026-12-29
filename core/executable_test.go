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

	page := []string{LoopbackApprover}
	cases := []struct {
		name     string
		a        *Acceptance
		wantTier string
		wantErr  string
	}{
		{"loopback, render intact", &Acceptance{Method: MethodLoopback, Approvers: page, RenderedHash: hash}, AcceptanceTierLoopback, ""},
		{"local", &Acceptance{Method: MethodLocal}, AcceptanceTierConvenience, ""},
		{"loopback, no rendered_hash", &Acceptance{Method: MethodLoopback, Approvers: page}, "", "carries no rendered_hash"},
		{"loopback, malformed rendered_hash", &Acceptance{Method: MethodLoopback, Approvers: page, RenderedHash: "abc"}, "", "is not a 64-character hash"},
		{"loopback, render missing", &Acceptance{Method: MethodLoopback, Approvers: page, RenderedHash: strings.Repeat("0", 64)}, "", "no such render is stored"},
		{"loopback that was local", &Acceptance{Method: MethodLoopback, Approvers: []string{"someone"}}, "", "so it was edited"},
		{"loopback with another approver too", &Acceptance{Method: MethodLoopback, Approvers: []string{LoopbackApprover, "someone"}, RenderedHash: hash}, "", "so it was edited"},
		{"local that was loopback", &Acceptance{Method: MethodLocal, Approvers: page, RenderedHash: hash}, "", "so it was edited"},
		{"local with a render", &Acceptance{Method: MethodLocal, Approvers: []string{"someone"}, RenderedHash: hash}, "", "so it was edited"},
		{"local from the page", &Acceptance{Method: MethodLocal, Approvers: page}, "", "so it was edited"},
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
