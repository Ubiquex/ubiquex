package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-367. A cancelled apply finishes and records the resource it is changing,
// and starts no other. core/executor/cancel_test.go has the rest of the rule.

// changeGate holds every change the fake provider is asked for until open.
type changeGate struct{ dir string }

func newChangeGate(t *testing.T) changeGate {
	t.Helper()
	g := changeGate{t.TempDir()}
	t.Setenv("FAKEPROVIDER_APPLY_GATE", g.dir)
	return g
}

func (g changeGate) open(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(g.dir, "open"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// asked has the process id of the provider for each change it was asked for.
func (g changeGate) asked(t *testing.T) (pids []int) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, "begun"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, line := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(line)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it does not happen: %s", what)
		}
	}
}

func (g changeGate) hasBegun(t *testing.T) (provider int) {
	t.Helper()
	eventually(t, "a change is asked for", func() bool { return len(g.asked(t)) > 0 })
	return g.asked(t)[0]
}

func isGone(t *testing.T, pid int) {
	t.Helper()
	eventually(t, fmt.Sprintf("process %d ends", pid), func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}

// recordedApply is what the ledger says of each resource in the last apply of hash,
// once that has ended.
func recordedApply(t *testing.T, l *core.Ledger, hash string) map[string]string {
	t.Helper()
	var last *core.ApplyRecord
	eventually(t, "the apply is recorded", func() bool {
		attempts, err := l.ApplyAttempts(hash)
		if err != nil || len(attempts) == 0 {
			return false
		}
		last = attempts[len(attempts)-1]
		return last.Summary != nil
	})
	out := map[string]string{}
	for _, ra := range last.Resources {
		st, _ := ra.LastState()
		out[ra.Address.Name] = string(st)
		for _, e := range ra.Errors {
			out[ra.Address.Name] += ", " + e.Message
		}
	}
	return out
}

func requireApply(t *testing.T, got map[string]string, begun, waiting, why string) {
	t.Helper()
	want := "pending, not started: " + why + ", and this attempt had not asked the provider to change this resource. Apply the change again to go on with it"
	if len(got) != 2 || got[begun] != "applied" || got[waiting] != want {
		t.Errorf("the ledger has %v", got)
	}
}

const whyStopped = "the client went away, or ubx mcp was told to stop"

func bAndC(op, name string) obj {
	c := obj{"type": "fake_widget", "name": "c", "op": op, "config": obj{"name": name + "-c"}, "depends_on": []any{widgetBAddr}}
	return change(op+" b and c", obj{"type": "fake_widget", "name": "b", "op": op, "config": obj{"name": name + "-b"}}, c)
}

// TestApplyCancelled: the client gives up while the first of two resources is
// changed. That one ends as applied, the second was never sent, and the next
// apply does only the second. Until the first has ended, it is refused.
func TestApplyCancelled(t *testing.T) {
	for name, tt := range map[string]struct {
		plan  func(t *testing.T, g *applyGate) string
		first string
	}{
		"create": {func(t *testing.T, g *applyGate) string { return g.planApproved(t, bAndC("create", "one")) }, "b"},
		"modify": {func(t *testing.T, g *applyGate) string {
			g.apply(t, g.planApproved(t, bAndC("create", "one")))
			return g.planApproved(t, bAndC("modify", "two"))
		}, "b"},
		"destroy": {func(t *testing.T, g *applyGate) string {
			g.apply(t, g.planApproved(t, bAndC("create", "one")))
			return g.planApproved(t, destroyBAndC)
		}, "c"},
		"restore": {func(t *testing.T, g *applyGate) string {
			to := ledgerHead(t, g.root)
			g.apply(t, g.planApproved(t, bAndC("create", "one")))
			p := g.planRestore(t, to)
			g.approveAll(t, p)
			return p.ProposalHash
		}, "c"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			hash := tt.plan(t, g)
			second := map[string]string{"b": "c", "c": "b"}[tt.first]
			gate, check := newChangeGate(t), nothingLeft(t)

			ctx, cancel := context.WithCancel(context.Background())
			answer := applying(ctx, g.session, hash)
			provider := gate.hasBegun(t)
			cancel()
			if a := answerOf(t, answer); a.err == nil {
				t.Fatalf("%+v", a)
			}
			before := snapshot(t, g.root)
			saysAll(t, "another apply", g.applyError(t, hash), []string{"not applied: another apply of this stack is running", "This call changed nothing",
				"It may be an earlier call of yours: one that was cancelled, or that your client gave up on, still finishes the resource it was changing. Call apply again shortly, with the same proposal_hash"})
			if got := changed(before, snapshot(t, g.root)); len(got) > 0 || len(gate.asked(t)) != 1 {
				t.Errorf("the refused one changed %v, and the provider was asked for %d changes", got, len(gate.asked(t)))
			}

			gate.open(t)
			requireApply(t, recordedApply(t, core.Open(g.root), hash), tt.first, second, "this apply was cancelled")
			isGone(t, provider)
			check()
			if n := len(gate.asked(t)); n != 1 {
				t.Errorf("the provider was asked for %d changes", n)
			}

			out := g.apply(t, hash)
			if out.Outcome != outcomeApplied || len(gate.asked(t)) != 2 {
				t.Errorf("the next one: %s, %d changes: %+v", out.Outcome, len(gate.asked(t)), out.ApplyRecord)
			}
		})
	}
}

// TestApplyCancelled_BeforeTheFirst: the client gives up while the provider
// starts, which it never does. The apply ends at once.
func TestApplyCancelled_BeforeTheFirst(t *testing.T) {
	g := newApplyGate(t)
	hash := g.planApproved(t, bAndC("create", "one"))
	works, err := os.ReadFile(g.providerPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.providerPath(), []byte("#!/bin/sh\necho launch >> '"+g.launchLog+"'\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.resetLaunches(t)
	gate, before, check := newChangeGate(t), snapshot(t, g.root), nothingLeft(t)

	ctx, cancel := context.WithCancel(context.Background())
	answer := applying(ctx, g.session, hash)
	eventually(t, "the provider is started", func() bool { return g.launches(t) == 1 })
	cancel()
	answerOf(t, answer)
	h := g.served.byName["payments"]
	eventually(t, "the apply ends", h.applying.TryLock)
	h.applying.Unlock()
	check()
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 || len(gate.asked(t)) != 0 {
		t.Errorf("it changed %v, and asked for %d changes", got, len(gate.asked(t)))
	}

	if err := os.WriteFile(g.providerPath(), works, 0o755); err != nil {
		t.Fatal(err)
	}
	gate.open(t)
	if out := g.apply(t, hash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}

// TestApplyCancelled_WithTheServer: the same if the client goes away, or the
// server is stopped, and the server ends only after that.
func TestApplyCancelled_WithTheServer(t *testing.T) {
	for _, how := range []string{"the client goes", "the server is stopped"} {
		t.Run(how, func(t *testing.T) {
			g := newApplyGate(t)
			hash := g.planApproved(t, bAndC("create", "one"))
			gate, check := newChangeGate(t), nothingLeft(t)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			session, hangUp, ended := g.overPipes(t, ctx)
			answer := applying(context.Background(), session, hash)
			provider := gate.hasBegun(t)
			if how == "the client goes" {
				hangUp()
			} else {
				stop()
			}
			select {
			case err := <-ended:
				t.Fatalf("the server ended before the change did: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			gate.open(t)
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the server does not stop")
			}
			attempts, err := core.Open(g.root).ApplyAttempts(hash)
			if err != nil || len(attempts) != 1 || attempts[0].Summary == nil {
				t.Fatalf("it ended before the ledger had the result: %v, %v", attempts, err)
			}
			requireApply(t, recordedApply(t, core.Open(g.root), hash), "b", "c", whyStopped)
			hangUp()
			answerOf(t, answer)
			isGone(t, provider)
			check()
		})
	}
}

// TestApplyCancelled_RemoteStore: a remote store has no apply lock, so the
// server keeps the next call out itself. What the store was opened with lasts
// until the result is recorded.
func TestApplyCancelled_RemoteStore(t *testing.T) {
	roots, _ := remoteStacks(t, "payments")
	h := newChangeHarnessForRoots(t, roots["payments"])
	hash := h.planApproved(t, bAndC("create", "one"))
	open := openRemoteLedgerStore
	var opened []context.Context
	openRemoteLedgerStore = func(ctx context.Context, ref string) (*ledgerstore.Store, func() error, error) {
		opened = append(opened, ctx)
		return open(ctx, ref)
	}
	gate := newChangeGate(t)
	ctx, cancel := context.WithCancel(context.Background())
	answer := applying(ctx, h.session, hash)
	provider := gate.hasBegun(t)
	cancel()
	answerOf(t, answer)
	saysAll(t, "another apply", h.applyError(t, hash), []string{"another apply of this stack is running", "Call apply again shortly"})
	if len(opened) == 0 || opened[0].Err() != nil {
		t.Errorf("the store was opened %d time(s), with a context that is over", len(opened))
	}
	gate.open(t)
	isGone(t, provider)
	eventually(t, "the apply ends", h.served.byName["payments"].applying.TryLock)
	h.served.byName["payments"].applying.Unlock()
	s, _, err := open(context.Background(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	requireApply(t, recordedApply(t, core.OpenStore(s), hash), "b", "c", "this apply was cancelled")
	if out := h.apply(t, hash); out.Outcome != outcomeApplied || len(gate.asked(t)) != 2 {
		t.Errorf("the next one: %+v", out)
	}
}

// TestApplyCancelled_TimeLimit: the text has the time that applies.
// TestShip_Deadline is about what happens then.
func TestApplyCancelled_TimeLimit(t *testing.T) {
	if applyTimeout != 5*time.Minute {
		t.Errorf("the description says 5 minutes, and it is %s", applyTimeout)
	}
}

// realServer is `ubx mcp` as a client starts it: a process, in a process group
// of its own.
type realServer struct {
	cmd     *exec.Cmd
	session *mcp.ClientSession
	stdin   io.Closer
	outputs []io.Closer
	stderr  *bytes.Buffer
	ended   chan error
}

func startRealServer(t *testing.T, binary, root string) *realServer {
	t.Helper()
	s := &realServer{cmd: exec.Command(binary, "mcp", "--serve", root), stderr: &bytes.Buffer{}, ended: make(chan error, 1)}
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd.Stderr = s.stderr
	stdin, err := s.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	fromServer, stdout, err := os.Pipe() // cmd.Wait would close its own
	if err != nil {
		t.Fatal(err)
	}
	s.cmd.Stdout = stdout
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stdout.Close()
	go func() { s.ended <- s.cmd.Wait() }()
	t.Cleanup(func() { s.cmd.Process.Kill(); fromServer.Close() })
	s.stdin, s.outputs = stdin, []io.Closer{fromServer}
	s.session, err = mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil).Connect(context.Background(), &mcp.IOTransport{Reader: fromServer, Writer: stdin}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, s.stderr)
	}
	return s
}

func (s *realServer) signal(t *testing.T, pid int, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(pid, sig); err != nil {
		t.Fatal(err)
	}
}

// TestApplyCancelled_RealProcess: however a client stops `ubx mcp` during a
// create, short of SIGKILL, it exits by itself and without an error once the
// result is in the ledger. It leaves no provider running.
func TestApplyCancelled_RealProcess(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "ubx")
	if out, err := exec.Command("go", "build", "-o", binary, "../cmd/ubx").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for how, stop := range map[string]func(t *testing.T, s *realServer, giveUp func()){
		"SIGTERM":              func(t *testing.T, s *realServer, _ func()) { s.signal(t, s.cmd.Process.Pid, syscall.SIGTERM) },
		"SIGINT":               func(t *testing.T, s *realServer, _ func()) { s.signal(t, s.cmd.Process.Pid, syscall.SIGINT) },
		"its stdin is closed":  func(t *testing.T, s *realServer, _ func()) { s.stdin.Close() },
		"SIGTERM to the group": func(t *testing.T, s *realServer, _ func()) { s.signal(t, -s.cmd.Process.Pid, syscall.SIGTERM) },
		"it writes to a client that has gone, then its stdin is closed": func(t *testing.T, s *realServer, _ func()) {
			for _, c := range s.outputs {
				c.Close()
			}
			go s.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "stacks", Arguments: obj{}})
			time.Sleep(100 * time.Millisecond)
			s.stdin.Close()
		},
		"all of it, and nobody reads what it writes": func(t *testing.T, s *realServer, giveUp func()) {
			giveUp()
			s.stdin.Close()
			for _, c := range s.outputs {
				c.Close()
			}
			for range 3 {
				s.signal(t, -s.cmd.Process.Pid, syscall.SIGTERM)
				s.signal(t, -s.cmd.Process.Pid, syscall.SIGINT)
				time.Sleep(20 * time.Millisecond)
			}
		},
	} {
		t.Run(how, func(t *testing.T) {
			root, _ := servedFixtureStack(t)
			ensureFakeProviderStateDir(t)
			gate := newChangeGate(t)
			s := startRealServer(t, binary, root)
			var p planJSON
			callToolJSON(t, s.session, "plan", planArgs("payments", bAndC("create", "one")), &p)
			form, _ := approvalForm(t, p)
			if status, body := postApproval(t, p.ApprovalURL, form, nil); status != http.StatusSeeOther {
				t.Fatalf("approving: %d\n%s", status, body)
			}
			ctx, giveUp := context.WithCancel(context.Background())
			defer giveUp()
			applying(ctx, s.session, p.ProposalHash)
			provider := gate.hasBegun(t)
			stop(t, s, giveUp)
			select {
			case err := <-s.ended:
				t.Fatalf("it ended before the change did: %v\n%s", err, s.stderr)
			case <-time.After(200 * time.Millisecond):
			}
			gate.open(t)
			select {
			case err := <-s.ended:
				if err != nil {
					t.Errorf("it ended with %v\n%s", err, s.stderr)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("it does not end")
			}
			attempts, err := core.Open(root).ApplyAttempts(p.ProposalHash)
			if err != nil || len(attempts) != 1 || attempts[0].Summary == nil {
				t.Fatalf("it ended before the ledger had the result: %v, %v", attempts, err)
			}
			got := recordedApply(t, core.Open(root), p.ProposalHash)
			if got["b"] != "applied" || !strings.HasPrefix(got["c"], "pending, not started: ") || len(gate.asked(t)) != 1 {
				t.Errorf("the ledger has %v, and the provider was asked for %d changes", got, len(gate.asked(t)))
			}
			isGone(t, provider)
		})
	}
}
