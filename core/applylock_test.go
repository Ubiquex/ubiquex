//go:build darwin || linux

package core

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const holdLockEnv = "UBX_TEST_HOLD_APPLY_LOCK"

// TestMain makes this binary the other process of the tests below: it takes
// the apply lock of a ledger, says so, and holds it until it is killed.
func TestMain(m *testing.M) {
	if dir := os.Getenv(holdLockEnv); dir != "" {
		if _, _, err := Open(dir).LockApply(); err != nil {
			os.Stdout.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("held\n")
		select {}
	}
	os.Exit(m.Run())
}

func lockApply(t *testing.T, l *Ledger) (release func()) {
	t.Helper()
	_, release, err := l.LockApply()
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// TestLockApply_OneAtATime: whichever way the ledger was opened, and a view
// that holds the lock already is no second apply.
func TestLockApply_OneAtATime(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	locked, release, err := l.LockApply()
	if err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string]*Ledger{"the same ledger": l, "a view of it": l.Operation(), "another open": Open(dir)} {
		if _, _, err := other.LockApply(); !errors.Is(err, ErrApplyRunning) || !strings.Contains(err.Error(), "process ") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, inner, err := locked.LockApply(); err != nil {
		t.Errorf("the holder: %v", err)
	} else {
		inner()
	}
	if _, _, err := Open(dir).LockApply(); !errors.Is(err, ErrApplyRunning) {
		t.Errorf("the holder's own second release gave the lock away: %v", err)
	}
	lockApply(t, Open(t.TempDir()))()

	// Reading and accepting go on.
	if _, err := l.Chain(); err != nil {
		t.Error(err)
	}
	adoptForTest(t, l, Address{Stack: "payments", Type: "fake_widget", Name: "a"}, json.RawMessage(`{"id":"1"}`))

	release()
	lockApply(t, Open(dir))()
	if b, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || strings.Count(string(b), ".ubx/apply.lock") != 1 {
		t.Errorf(".gitignore: %q, %v", b, err)
	}
}

// TestLockApply_DiesWithItsProcess: a killed process leaves the file, and no
// lock, so the next apply starts at once.
func TestLockApply_DiesWithItsProcess(t *testing.T) {
	dir := t.TempDir()
	holder := exec.Command(os.Args[0])
	holder.Env = append(os.Environ(), holdLockEnv+"="+dir)
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill() })
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "held\n" {
		t.Fatalf("the other process says %q, %v", line, err)
	}
	if _, _, err := Open(dir).LockApply(); !errors.Is(err, ErrApplyRunning) {
		t.Fatalf("held by another process: %v", err)
	}
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	if b, err := os.ReadFile(filepath.Join(dir, ".ubx", "apply.lock")); err != nil || len(b) == 0 {
		t.Errorf("the file is gone: %q, %v", b, err)
	}
	lockApply(t, Open(dir))()
}

// TestLockApply_AProviderDoesNotInheritIt: a program that was started during
// an apply and outlives it does not keep the next one out.
func TestLockApply_AProviderDoesNotInheritIt(t *testing.T) {
	dir := t.TempDir()
	release := lockApply(t, Open(dir))
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	release()
	lockApply(t, Open(dir))()
}
