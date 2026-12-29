package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHead_IsNeverEmptyWhileItMoves: whoever reads it while another proposal is
// approved gets the old one or the new one. Without a head a ledger is empty.
func TestHead_IsNeverEmptyWhileItMoves(t *testing.T) {
	g := newGitLedgerStore(t.TempDir())
	ctx := context.Background()
	heads := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	if err := g.AdvanceHead(ctx, "", heads[0]); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if head, err := g.Head(ctx); err != nil || head == "" {
				t.Errorf("the head is %q, %v", head, err)
				return
			}
		}
	}()
	for i := range 1000 {
		if err := g.AdvanceHead(ctx, heads[i%2], heads[(i+1)%2]); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	<-done
	left, err := os.ReadDir(filepath.Dir(g.headPath()))
	if err != nil || len(left) != 1 {
		t.Errorf("it left %v, %v", left, err)
	}
}

// TestHead_ThroughASymlink moves the head of the ledger that it points to, if
// there is one already or not.
func TestHead_ThroughASymlink(t *testing.T) {
	ctx := context.Background()
	for what, first := range map[string]string{"a head": strings.Repeat("a", 64), "none yet": ""} {
		owner, other := newGitLedgerStore(t.TempDir()), newGitLedgerStore(t.TempDir())
		for _, g := range []*gitLedgerStore{owner, other} {
			if err := os.MkdirAll(filepath.Dir(g.headPath()), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if first != "" {
			if err := owner.AdvanceHead(ctx, "", first); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(owner.headPath(), other.headPath()); err != nil {
			t.Fatal(err)
		}
		next := strings.Repeat("b", 64)
		if err := other.AdvanceHead(ctx, first, next); err != nil {
			t.Fatal(err)
		}
		if head, err := owner.Head(ctx); err != nil || head != next {
			t.Errorf("%s: the ledger that it points to has the head %q, %v", what, head, err)
		}
		if info, err := os.Lstat(other.headPath()); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: it is no link any more: %v, %v", what, info, err)
		}
	}
}
