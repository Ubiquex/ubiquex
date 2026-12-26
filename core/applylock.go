package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrApplyRunning means another apply of the stack is running.
var ErrApplyRunning = errors.New("another apply of this stack is running")

// ApplyLocker is a LedgerStore that can keep a second apply of its stack out
// for as long as the first one runs, however long that is (UBI-353).
// LockApply does not wait: it returns ErrApplyRunning if the lock is held.
//
// Lock cannot be used for this. It is for the moment an entry is written:
// its holder is waited for, and a remote store drops it after a fixed time,
// whether the holder is done or not.
//
// The remote store does not implement it. To keep a second apply out it
// would have to know that the first is still alive, and all it has is an
// object that says when to stop believing so.
type ApplyLocker interface {
	LockApply() (release func(), err error)
}

// LockApply begins an apply. It returns an Operation view of l that holds
// the stack's apply lock until release is called, or ErrApplyRunning, at
// once, if another apply holds it, in this process or another. Read what
// the apply is decided on through the view, after this has returned: what
// was read before may have been changed by the apply that has just ended.
//
// Nothing that only reads takes the lock, nor does accepting a change. What
// describes a resource as somebody read it takes it to be accepted
// (LockForAcceptance).
//
// A view that holds the lock already is returned as it is. So is one whose
// store is no ApplyLocker, without a lock: there, two applies can still run
// at once.
func (l *Ledger) LockApply() (locked *Ledger, release func(), err error) {
	if l.applying {
		return l, func() {}, nil
	}
	locked, release = l.Operation(), func() {}
	if store, ok := l.store.(ApplyLocker); ok {
		if release, err = store.LockApply(); err != nil {
			return nil, nil, err
		}
		locked.applying = true
	}
	return locked, release, nil
}

// LockApply holds an flock(2) on .ubx/apply.lock. The kernel drops it when
// the process ends, however it ends, so there is no stale lock to recognise
// and nothing is guessed. The file stays and means nothing by itself. What
// is written in it only names the holder in the refusal.
//
// It keeps out every process on this machine that reaches the same
// directory, containers included, and other machines where the file system
// carries flock across (NFS on Linux does). It does not reach another clone
// of the repository. A file system without flock is an error here, and not
// an apply without a lock, and so is a system ubx is not released for that
// has none.
//
// Two things outlive the process, and the lock with it: a provider that
// ubx started and that is still working, and the change it was asked for.
// The next apply finds that change without a result in the apply record,
// and looks into it or refuses.
func (g *gitLedgerStore) LockApply() (release func(), err error) {
	path := g.applyLockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("lock the stack for an apply: %w", err)
	}
	// Opened anew every time, because an flock belongs to the open file: two
	// applies in one process keep each other out as two processes do. Go
	// opens it close-on-exec, so a provider does not inherit it.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("lock the stack for an apply: %w", err)
	}
	if held, err := flock(f); err != nil {
		defer f.Close()
		if held {
			holder := ""
			if b, rerr := os.ReadFile(path); rerr == nil && len(b) > 0 {
				holder = " (" + strings.TrimSpace(string(b)) + ")"
			}
			return nil, fmt.Errorf("%w%s", ErrApplyRunning, holder)
		}
		return nil, fmt.Errorf("lock the stack for an apply: %s: %w", path, err)
	}
	if err := ensureGitignored(g.dir, ".ubx/apply.lock"); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock the stack for an apply: %w", err)
	}
	host, _ := os.Hostname()
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(fmt.Sprintf("process %d on %s\n", os.Getpid(), host)), 0)
	}
	return func() { f.Close() }, nil
}
