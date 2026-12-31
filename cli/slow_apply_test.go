package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/internal/testclock"
)

// UBI-368. An apply takes as long as the provider needs. Its clock moves only
// when a test moves it. core/executor/limits_test.go has the rest of the limits.

func (h *changeHarness) movable() *testclock.Clock {
	c := testclock.New()
	h.served.clock = c
	return c
}

// idle reports whether this server applies nothing for st.
func (st *servedStack) idle() bool {
	st.applies.mu.Lock()
	defer st.applies.mu.Unlock()
	return st.applies.running == nil
}

// slowly applies b and c, and returns when the provider has been asked for b.
func slowly(t *testing.T, ctx context.Context, g *changeHarness, hash string) (changeGate, <-chan applyAnswer) {
	t.Helper()
	gate := newChangeGate(t)
	answer := applying(ctx, g.session, hash)
	gate.hasBegun(t)
	return gate, answer
}

func attemptsOf(t *testing.T, l *core.Ledger, hash string) []*core.ApplyRecord {
	t.Helper()
	attempts, err := l.ApplyAttempts(hash)
	if err != nil {
		t.Fatal(err)
	}
	return attempts
}

// TestSlowApply: a create that takes an hour is applied, and so is the one that
// comes after it.
func TestSlowApply(t *testing.T) {
	g := newApplyGate(t)
	hash, clock := g.planApproved(t, bAndC("create", "one")), g.movable()
	gate, answer := slowly(t, context.Background(), g.changeHarness, hash)
	clock.Move(time.Hour)
	gate.open(t)
	requireOutcome(t, answerOf(t, answer), outcomeApplied)
	if n := len(gate.asked(t)); n != 2 {
		t.Errorf("the provider was asked for %d changes", n)
	}
}

// TestSlowApply_NeverEnds: ubx gives up after 3 hours, and lets go of the lock.
func TestSlowApply_NeverEnds(t *testing.T) {
	g := newApplyGate(t)
	hash, clock := g.planApproved(t, bAndC("create", "one")), g.movable()
	gate, answer := slowly(t, context.Background(), g.changeHarness, hash)
	clock.Move(3*time.Hour - time.Second)
	select {
	case a := <-answer:
		t.Fatalf("it gave up already: %+v", a)
	case <-time.After(100 * time.Millisecond):
	}
	clock.Move(time.Second)
	a := answerOf(t, answer)
	requireOutcome(t, a, "failed")
	saysAll(t, "apply", a.text, []string{"ubx gave up waiting for the provider after 3 hours", "unknown_post_timeout", "payments.fake_widget.b may exist"})
	isGone(t, gate.asked(t)[0])
	saysAll(t, "the next one", g.applyError(t, hash), []string{"cannot be applied again", "payments.fake_widget.b may exist"})
}

// TestSlowApply_AReadThatHangs before the change is sent: the resource is not
// started, and nothing is unknown.
func TestSlowApply_AReadThatHangs(t *testing.T) {
	g := twoWidgets(t)
	hash, clock := g.planApproved(t, renameWidget("mine", "renamed")), g.movable()
	gate := changeGate{t.TempDir()}
	t.Setenv("FAKEPROVIDER_READ_GATE", gate.dir)
	answer := applying(context.Background(), g.session, hash)
	gate.hasBegun(t)
	clock.Move(2 * time.Minute)
	saysAll(t, "another call", g.applyError(t, hash), []string{"In progress: reading and planning payments.fake_widget.mine, for 2 minutes so far"})
	clock.Move(3 * time.Minute)
	requireOutcome(t, answerOf(t, answer), "refused")
	got := recordedApply(t, core.Open(g.root), hash)["mine"]
	if got != "pending, not started: starting the provider, reading and planning took longer than 5 minutes, and this attempt had not asked the provider to change this resource. Apply the change again to go on with it" {
		t.Errorf("the ledger has %q", got)
	}
	gate.open(t)
	if out := g.apply(t, hash); out.Outcome != outcomeApplied {
		t.Errorf("the next one: %+v", out)
	}
}

// TestSlowApply_CalledAgain: the client gives up during a slow create and calls
// apply again. That call waits for the first, and then creates the second
// resource. The slow one is created once.
func TestSlowApply_CalledAgain(t *testing.T) {
	for _, store := range []string{"local", "remote"} {
		t.Run(store, func(t *testing.T) {
			var h *changeHarness
			ledger := func() *core.Ledger { return core.Open(h.root) }
			if store == "local" {
				h = newChangeHarness(t)
			} else {
				roots, _ := remoteStacks(t, "payments")
				h = newChangeHarnessForRoots(t, roots["payments"])
				ledger = func() *core.Ledger {
					s, _, err := openRemoteLedgerStore(context.Background(), "payments")
					if err != nil {
						t.Fatal(err)
					}
					return core.OpenStore(s)
				}
			}
			hash, clock := h.planApproved(t, bAndC("create", "one")), h.movable()
			ctx, giveUp := context.WithCancel(context.Background())
			gate, first := slowly(t, ctx, h, hash)
			giveUp()
			answerOf(t, first)

			w := h.timed()
			second := applying(context.Background(), h.session, hash)
			w.hasBegun(t)
			clock.Move(time.Hour)
			gate.open(t)
			requireOutcome(t, answerOf(t, second), outcomeApplied)
			attempts := attemptsOf(t, ledger(), hash)
			if n := len(gate.asked(t)); n != 2 || len(attempts) != 2 {
				t.Fatalf("the provider was asked for %d changes in %d applies", n, len(attempts))
			}
			for i, want := range []string{"b applied, c pending", "b applied, c applied"} {
				var got []string
				for _, ra := range attempts[i].Resources {
					st, _ := ra.LastState()
					got = append(got, ra.Address.Name+" "+string(st))
				}
				if strings.Join(got, ", ") != want {
					t.Errorf("apply %d: %v", i+1, got)
				}
			}
		})
	}
}

// TestSlowApply_WhatIsInProgress: a call that can't go on says what is being
// done and for how long, and when to call again, and changes nothing. For the
// same proposal it waits first. For another one it does not.
func TestSlowApply_WhatIsInProgress(t *testing.T) {
	g := newApplyGate(t)
	hash, other := g.planApproved(t, bAndC("create", "one")), g.planApproved(t, createWidget("d"))
	clock := g.movable()
	gate, first := slowly(t, context.Background(), g.changeHarness, hash)
	before, w := snapshot(t, g.root), g.timed()
	g.resetLaunches(t)
	var passed time.Duration
	for _, tt := range []struct {
		after     time.Duration
		took, say string
	}{
		{20 * time.Second, "20 seconds", "in a minute"},
		{12 * time.Minute, "12 minutes", "in 5 minutes"},
		{time.Hour + time.Minute, "1 hour 1 minute", "in 15 minutes"},
	} {
		clock.Move(tt.after - passed)
		passed = tt.after
		again := applying(context.Background(), g.session, hash)
		w.hasBegun(t)
		w.expire <- time.Time{}
		requireRefused(t, answerOf(t, again), "not applied by this call, which changed nothing: an earlier apply of this proposal is still running. Nothing is wrong",
			"In progress: creating payments.fake_widget.b, for "+tt.took+" so far. Call apply again "+tt.say+", with the same proposal_hash")
		requireRefused(t, answerOf(t, applying(context.Background(), g.session, other)), "not applied: another apply of this stack is running, of proposal "+hash,
			"This call changed nothing, and nothing is wrong", "In progress: creating payments.fake_widget.b, for "+tt.took+" so far. Call apply again "+tt.say)
		w.hasNotBegun(t)
	}
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 || len(gate.asked(t)) != 1 {
		t.Errorf("they changed %v, started %d providers, and %d changes were asked for", got, g.launches(t), len(gate.asked(t)))
	}
	gate.open(t)
	requireOutcome(t, answerOf(t, first), outcomeApplied)
	if out := g.apply(t, other); out.Outcome != outcomeApplied {
		t.Errorf("the other one: %+v", out)
	}
}

// TestSlowApply_TwoWaitingCalls lead to one apply, also if that fails. Neither
// holds a lock: a plan is made and approved meanwhile.
func TestSlowApply_TwoWaitingCalls(t *testing.T) {
	for _, outcome := range []string{outcomeApplied, "failed"} {
		t.Run(outcome, func(t *testing.T) {
			g := newApplyGate(t)
			hash := g.planApproved(t, bAndC("create", "one"))
			check := nothingLeft(t)
			ctx, giveUp := context.WithCancel(context.Background())
			gate, first := slowly(t, ctx, g.changeHarness, hash)
			giveUp()
			answerOf(t, first)
			if outcome == "failed" {
				t.Setenv("FAKEPROVIDER_APPLY_MODE", "diagnostic-error")
			}
			w := g.timed()
			two, three := applying(context.Background(), g.session, hash), applying(context.Background(), g.session, hash)
			w.hasBegun(t)
			w.hasBegun(t)
			g.planApproved(t, createWidget("d"))
			gate.open(t)
			a, b := answerOf(t, two), answerOf(t, three)
			if attempts := attemptsOf(t, core.Open(g.root), hash); len(attempts) != 2 || len(gate.asked(t)) != 2 {
				t.Errorf("%d applies, %d changes", len(attempts), len(gate.asked(t)))
			}
			if a.isError || a.err != nil || a != b {
				t.Errorf("they return\n%+v\n%+v", a, b)
			}
			if outcome == outcomeApplied {
				requireOutcome(t, a, outcomeApplied)
			} else {
				saysAll(t, "both", a.text, []string{"payments.fake_widget.c may exist"})
			}
			check()
		})
	}
}

// TestSlowApply_TheOtherWasCancelled: two calls wait for the human, and the one
// that then applies the change is cancelled. The other goes on with the rest.
func TestSlowApply_TheOtherWasCancelled(t *testing.T) {
	for range 20 {
		g := newApplyGate(t)
		p := g.plan(t, bAndC("create", "one"))
		form, _ := approvalForm(t, p)
		gate, w := newChangeGate(t), g.timed()
		ctx, giveUp := context.WithCancel(context.Background())
		one, two := applying(ctx, g.session, p.ProposalHash), applying(context.Background(), g.session, p.ProposalHash)
		w.hasBegun(t)
		w.hasBegun(t)
		g.submitForm(t, p, form)
		gate.hasBegun(t)
		giveUp()
		answerOf(t, one)
		// The server may hear of that a moment later.
		time.Sleep(50 * time.Millisecond)
		gate.open(t)
		requireOutcome(t, answerOf(t, two), outcomeApplied)
		if n := len(gate.asked(t)); n != 2 {
			t.Errorf("the provider was asked for %d changes", n)
		}
		if len(attemptsOf(t, core.Open(g.root), p.ProposalHash)) == 2 {
			return
		}
		// The cancelled call was the one that waited.
	}
	t.Error("it was never the one that applied")
}

// TestSlowApply_ACancelledWait applies nothing.
func TestSlowApply_ACancelledWait(t *testing.T) {
	g := newApplyGate(t)
	hash := g.planApproved(t, bAndC("create", "one"))
	ctx, giveUp := context.WithCancel(context.Background())
	gate, first := slowly(t, ctx, g.changeHarness, hash)
	giveUp()
	answerOf(t, first)
	w := g.timed()
	ctx, giveUp = context.WithCancel(context.Background())
	second := applying(ctx, g.session, hash)
	w.hasBegun(t)
	giveUp()
	answerOf(t, second)
	gate.open(t)
	eventually(t, "the first ends", g.served.byName["payments"].idle)
	time.Sleep(50 * time.Millisecond)
	if attempts := attemptsOf(t, core.Open(g.root), hash); len(attempts) != 1 || len(gate.asked(t)) != 1 {
		t.Errorf("%d applies, %d changes", len(attempts), len(gate.asked(t)))
	}
}

// TestTurn: whose turn it is, without a provider.
func TestTurn(t *testing.T) {
	p := &core.Proposal{ID: "p"}
	expired := func(time.Duration) (<-chan time.Time, func() bool) { return noTime(0) }
	never := func(time.Duration) (<-chan time.Time, func() bool) { return nil, func() bool { return true } }
	newStack := func(timer func(time.Duration) (<-chan time.Time, func() bool)) *servedStack {
		return &servedStack{set: &servedStacks{startTimer: timer, stopping: make(chan struct{})}}
	}
	ctx := context.Background()

	t.Run("the other apply was cancelled, so this one goes on", func(t *testing.T) {
		st := newStack(never)
		call := st.applies.arrive()
		r, _ := st.applies.begin(p, testclock.New())
		go st.applies.end(r, "half", nil, true)
		mine, other, err := st.turn(ctx, p, call, &callWait{set: st.set})
		if mine == nil || other != nil || err != nil {
			t.Errorf("%v, %v, %v", mine, other, err)
		}
	})
	t.Run("the other apply began later, so this one has its result", func(t *testing.T) {
		st := newStack(never)
		call := st.applies.arrive()
		r, _ := st.applies.begin(p, testclock.New())
		go st.applies.end(r, "all", errors.New("why"), false)
		mine, other, err := st.turn(ctx, p, call, &callWait{set: st.set})
		if mine != nil || other == nil || err != nil || other.out != "all" || other.err.Error() != "why" {
			t.Errorf("%v, %v, %v", mine, other, err)
		}
	})
	t.Run("the other apply began later and has ended already", func(t *testing.T) {
		st := newStack(never)
		call := st.applies.arrive()
		r, _ := st.applies.begin(p, testclock.New())
		st.applies.end(r, "all", errors.New("why"), false)
		mine, other, err := st.turn(ctx, p, call, &callWait{set: st.set})
		if mine != nil || other != r || err != nil {
			t.Errorf("%v, %v, %v", mine, other, err)
		}
		// It is the answer to no call that comes after it, and to none for another
		// proposal.
		for name, c := range map[string]struct {
			p    *core.Proposal
			call int
		}{"a later call": {p, st.applies.arrive()}, "another proposal": {&core.Proposal{ID: "q"}, call}} {
			mine, other, err := st.turn(ctx, c.p, c.call, &callWait{set: st.set})
			if mine == nil || other != nil || err != nil {
				t.Fatalf("%s: %v, %v, %v", name, mine, other, err)
			}
			st.applies.end(mine, nil, nil, true)
		}
	})
	t.Run("the other apply was cancelled and has ended already", func(t *testing.T) {
		st := newStack(never)
		call := st.applies.arrive()
		r, _ := st.applies.begin(p, testclock.New())
		st.applies.end(r, "half", nil, true)
		if mine, other, err := st.turn(ctx, p, call, &callWait{set: st.set}); mine == nil || other != nil || err != nil {
			t.Errorf("%v, %v, %v", mine, other, err)
		}
	})
	t.Run("the other apply began earlier, so this one tries again", func(t *testing.T) {
		st := newStack(never)
		r, _ := st.applies.begin(p, testclock.New())
		call := st.applies.arrive()
		go st.applies.end(r, "half", nil, false)
		mine, other, err := st.turn(ctx, p, call, &callWait{set: st.set})
		if mine == nil || other != nil || err != nil {
			t.Errorf("%v, %v, %v", mine, other, err)
		}
	})
	t.Run("a wait that is over stays over", func(t *testing.T) {
		st := newStack(expired)
		st.applies.begin(p, testclock.New())
		wait := &callWait{set: st.set, expired: true}
		_, _, err := st.turn(ctx, p, st.applies.arrive(), wait)
		if err == nil || !strings.Contains(err.Error(), "still running") || wait.timer != nil {
			t.Errorf("%v", err)
		}
	})
	t.Run("the server stops", func(t *testing.T) {
		st := newStack(never)
		st.applies.begin(p, testclock.New())
		close(st.set.stopping)
		if _, _, err := st.turn(ctx, p, st.applies.arrive(), &callWait{set: st.set}); !errors.Is(err, errServerStopping) {
			t.Errorf("%v", err)
		}
	})
	t.Run("a cancelled call takes no turn that is free", func(t *testing.T) {
		st := newStack(never)
		r, _ := st.applies.begin(p, testclock.New())
		st.applies.end(r, nil, nil, false)
		r, _ = st.applies.begin(p, testclock.New())
		gone, cancel := context.WithCancel(ctx)
		cancel()
		st.applies.end(r, nil, nil, true)
		st.applies.running = r // it has just ended
		if mine, _, err := st.turn(gone, p, st.applies.arrive(), &callWait{set: st.set}); mine != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("%v, %v", mine, err)
		}
	})
}

// TestRunningApply_Progress: what is said of a resource at each step.
func TestRunningApply_Progress(t *testing.T) {
	clock := testclock.New()
	const b = "payments.fake_widget.b"
	step := func(state core.ResourceState) executor.ProgressEvent {
		return executor.ProgressEvent{Address: b, Kind: "transition", State: string(state)}
	}
	failed := executor.ProgressEvent{Address: b, Kind: "error"}
	const nothing = "No resource is being changed at this moment: it is starting a provider or reading"
	for _, tt := range []struct {
		kind   resourceOpKind
		events []executor.ProgressEvent
		want   string
	}{
		{opCreate, nil, nothing},
		{opCreate, []executor.ProgressEvent{step("pending")}, "In progress: reading and planning " + b + ", for 1 minute so far"},
		{opCreate, []executor.ProgressEvent{step("pending"), failed}, nothing},
		{opCreate, []executor.ProgressEvent{step("pending"), step("in_flight")}, "In progress: creating " + b + ", for 1 minute so far"},
		{opModify, []executor.ProgressEvent{step("pending"), step("in_flight")}, "In progress: modifying " + b + ", for 1 minute so far"},
		{opDestroy, []executor.ProgressEvent{step("pending"), step("in_flight"), {Address: b, Kind: "reconcile_attempt"}}, "In progress: destroying " + b + ", for 2 minutes so far"},
		{opDestroy, []executor.ProgressEvent{step("in_flight"), step("unknown_post_timeout")}, "In progress: reading back the result of destroying " + b + ", for 2 minutes so far"},
		{opModify, []executor.ProgressEvent{step("in_flight"), failed, step("unknown_post_timeout")}, "In progress: reading back the result of modifying " + b + ", for 3 minutes so far"},
		{opCreate, []executor.ProgressEvent{step("in_flight"), failed, step("unknown_post_timeout")}, nothing},
		{opModify, []executor.ProgressEvent{step("in_flight"), step("applied")}, nothing},
		{opModify, []executor.ProgressEvent{step("pending"), step("still_unknown")}, nothing},
	} {
		r := &runningApply{clock: clock, kinds: map[string]resourceOpKind{b: tt.kind}, resources: map[string]*inProgress{}}
		for _, ev := range tt.events {
			r.watch(ev)
			clock.Move(time.Minute)
		}
		if got := r.progress(); got != tt.want {
			t.Errorf("%v: %q, want %q", tt.events, got, tt.want)
		}
	}
	for d, want := range map[time.Duration]string{0: "0 seconds", time.Second: "1 second", 59 * time.Second: "59 seconds", 119 * time.Second: "1 minute",
		time.Hour: "1 hour", 2*time.Hour + 30*time.Minute: "2 hours 30 minutes"} {
		if got := inWords(d); got != want {
			t.Errorf("%s: %q", d, got)
		}
	}
	r := &runningApply{clock: clock, began: clock.Now()}
	for _, tt := range []struct {
		took time.Duration
		want string
	}{{4*time.Minute + 59*time.Second, "in a minute"}, {5 * time.Minute, "in 5 minutes"}, {29 * time.Minute, "in 5 minutes"}, {30 * time.Minute, "in 15 minutes"}} {
		clock.Move(tt.took - clock.Now().Sub(r.began))
		if got := r.callAgain(); got != tt.want {
			t.Errorf("after %s: %q", tt.took, got)
		}
	}
}

// shipping runs `ubx ship` with a clock, and does not wait for it.
func shipping(g *applyGate, clock executor.Clock, args ...string) <-chan applyAnswer {
	out := make(chan applyAnswer, 1)
	go func() {
		root, printed := NewRootCmd(), &bytes.Buffer{}
		root.SetOut(printed)
		root.SetErr(printed)
		root.SetIn(strings.NewReader(""))
		root.SetArgs(append([]string{"ship", "--ledger", g.root}, args...))
		err := root.ExecuteContext(executor.WithClock(context.Background(), clock))
		out <- applyAnswer{text: printed.String(), err: err}
	}()
	return out
}

// TestShip_Limits: `ubx ship` goes by the same limits.
func TestShip_Limits(t *testing.T) {
	const ranOut = "pending, not started: the time for this apply ran out, and this attempt had not asked the provider to change this resource. Apply the change again to go on with it"
	for _, tt := range []struct {
		name, timeout string
		takes         time.Duration
		exit          int
		b, c          string
	}{
		{"an hour", "", time.Hour, 0, "applied", "applied"},
		{"an hour, --timeout 0", "0", time.Hour, 0, "applied", "applied"},
		{"an hour, --timeout 2h", "2h", time.Hour, 0, "applied", "applied"},
		{"an hour, --timeout 10m", "10m", time.Hour, 1, "applied", ranOut},
		{"for good", "", 3 * time.Hour, 1, "unknown_post_timeout, ubx gave up waiting for the provider after 3 hours", "pending, blocked"},
		{"for good, --timeout 10m", "10m", 3 * time.Hour, 1, "unknown_post_timeout, ubx gave up waiting for the provider after 3 hours", ranOut},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newApplyGate(t)
			hash, clock, gate := g.planApproved(t, bAndC("create", "one")), testclock.New(), newChangeGate(t)
			args := []string{hash}
			if tt.timeout != "" {
				args = append(args, "--timeout", tt.timeout)
			}
			answer := shipping(g, clock, args...)
			gate.hasBegun(t)
			clock.Move(tt.takes)
			if tt.takes < 3*time.Hour {
				gate.open(t)
			}
			a := answerOf(t, answer)
			got := recordedApply(t, core.Open(g.root), hash)
			if exitCode(a.err) != tt.exit || !strings.HasPrefix(got["b"], tt.b) || !strings.HasPrefix(got["c"], tt.c) {
				t.Errorf("status %d, the ledger has %v\n%s", exitCode(a.err), got, a.text)
			}
		})
	}

	t.Run("a read that hangs", func(t *testing.T) {
		for _, timeout := range []string{"0", "2m", "1h"} {
			g := twoWidgets(t)
			hash, clock, gate := g.planApproved(t, renameWidget("mine", "renamed")), testclock.New(), changeGate{t.TempDir()}
			t.Setenv("FAKEPROVIDER_READ_GATE", gate.dir)
			answer := shipping(g, clock, hash, "--timeout", timeout)
			gate.hasBegun(t)
			why, takes := "starting the provider, reading and planning took longer than 5 minutes", 5*time.Minute
			if timeout == "2m" {
				why, takes = "the time for this apply ran out", 2*time.Minute
			}
			clock.Move(takes)
			a := answerOf(t, answer)
			if got := recordedApply(t, core.Open(g.root), hash)["mine"]; exitCode(a.err) != 1 || !strings.HasPrefix(got, "pending, not started: "+why) {
				t.Errorf("--timeout %s: status %d, the ledger has %s", timeout, exitCode(a.err), got)
			}
			t.Setenv("FAKEPROVIDER_READ_GATE", "")
			if a := answerOf(t, shipping(g, clock, hash)); a.err != nil {
				t.Errorf("the next one: %v\n%s", a.err, a.text)
			}
		}
	})

	t.Run("negative", func(t *testing.T) {
		g := newApplyGate(t)
		hash := g.planApproved(t, bAndC("create", "one"))
		a := answerOf(t, shipping(g, testclock.New(), hash, "--timeout", "-1s"))
		if exitCode(a.err) != 2 || !strings.Contains(a.err.Error(), "--timeout must not be negative") || len(attemptsOf(t, core.Open(g.root), hash)) != 0 {
			t.Errorf("%v", a.err)
		}
	})
}

// TestLimits_TheTextsAreTrue: what the description and the help say, word for
// word. core/executor has the numbers, and its tests go by them.
func TestLimits_TheTextsAreTrue(t *testing.T) {
	ship, _, err := NewRootCmd().Find([]string{"ship"})
	if err != nil {
		t.Fatal(err)
	}
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	for what, tt := range map[string]struct {
		text  string
		wants []string
	}{
		"ubx ship --help": {flat(ship.Long), []string{
			"What has been sent to the provider may take as long as the provider needs",
			"ubx gives up on one resource after 3 hours, and its result is then unknown",
			"each resource has 5 minutes for starting the provider, reading and planning. One that needs longer is recorded as not started",
			"The whole has no limit, unless you set --timeout: then no resource is started after that time, and what has begun is finished",
		}},
		"ubx mcp --help": {flat(newMCPCmd().Long), []string{
			"An apply takes as long as the provider needs, and only after 3 hours does ubx give up on a change it has sent",
			"each resource has 5 minutes for starting the provider, reading and planning",
			"waits up to 45 seconds for the earlier one to end and goes on with the rest, or is told which resources are in progress, for how long already, and when to call again",
			"don't close the client while something is being created",
		}},
	} {
		saysAll(t, what, tt.text, tt.wants)
	}
	if f := ship.Flags().Lookup("timeout"); f.DefValue != "0s" || !strings.Contains(f.Usage, "start no resource after this time, and finish those that have begun") {
		t.Errorf("--timeout: %q, %q", f.DefValue, f.Usage)
	}
}
