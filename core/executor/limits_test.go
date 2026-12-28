package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/internal/testclock"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-368. What has been sent may take as long as the provider needs, up to 3
// hours. What comes before has 5 minutes, for each resource. The clock moves
// only when a test moves it.

const tooSlowToStart = "not started: starting the provider, reading and planning took longer than 5 minutes, and this attempt had not asked"

type timed struct {
	*cancelled
	clock *testclock.Clock
}

func newTimed(t *testing.T) *timed {
	c := &timed{newCancelled(t), testclock.New()}
	c.ctx = WithClock(c.ctx, c.clock)
	return c
}

// ready is a change of a and b, which are there already unless it creates them.
func (c *timed) ready(op string, apart bool) *core.Proposal {
	c.Helper()
	of := func(op string) resolver.IntentFile {
		in := widgets(op, "a", "b")
		for i := range in.Resources {
			if apart {
				in.Resources[i].DependsOn = nil
			}
		}
		return in
	}
	if op == "revert" {
		for _, name := range []string{"a", "b"} {
			adoptFake(c.T, c.l, c.fake, widget(name), "one")
		}
		return acceptRevert(c.T, c.l, "payments", driftFake(c.T, c.l, c.fake, widget("a"), "two"), driftFake(c.T, c.l, c.fake, widget("b"), "two"))
	}
	if op != "create" {
		c.applies(c.accept(c.resolve(of("create"))))
	}
	return c.accept(c.resolve(of(op)))
}

func lastError(ra *core.ResourceApply) string {
	if len(ra.Errors) == 0 {
		return ""
	}
	return ra.Errors[len(ra.Errors)-1].Message
}

var everyOp = []string{"create", "modify", "destroy", "revert"}

// TestLimits_ASlowChangeIsApplied: each takes almost 3 hours, and the apply has
// no limit as a whole.
func TestLimits_ASlowChangeIsApplied(t *testing.T) {
	for _, op := range everyOp {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, false)
			c.o.onSend = func() { c.clock.Move(3*time.Hour - time.Second) }
			c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
			if n := c.o.sent.Load(); n != 2 {
				t.Errorf("%d changes sent", n)
			}
			if n := c.clock.Waiting(); n != 0 {
				t.Errorf("%d timers left", n)
			}
		})
	}
}

// TestLimits_AChangeThatNeverEnds is given up after 3 hours, and then ubx finds
// out what it can, as after any other error.
func TestLimits_AChangeThatNeverEnds(t *testing.T) {
	for op, want := range map[string]string{
		"create":  "unknown_post_timeout",
		"modify":  "failed",
		"destroy": "failed",
		"revert":  "failed",
	} {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, false)
			c.o.onSend = func() { c.clock.Move(3 * time.Hour) }
			rec := c.ship(c.ctx, p)
			ra := rec.Resources[0]
			if st, _ := ra.LastState(); string(st) != want || lastError(ra) != "ubx gave up waiting for the provider after 3 hours: context canceled" {
				t.Errorf("%s, %q", st, lastError(ra))
			}
		})
	}
}

// TestLimits_ReadBack: the reads after a change that was given up have 5
// minutes, and no more.
func TestLimits_ReadBack(t *testing.T) {
	for _, op := range []string{"modify", "destroy"} {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, false)
			c.o.onSend = func() {
				c.clock.Move(3 * time.Hour)
				c.o.onRead = func(string) { c.clock.Move(5 * time.Minute) }
			}
			ra := c.ship(c.ctx, p).Resources[0]
			last := ra.Transitions[len(ra.Transitions)-1]
			if last.State != core.ResourceStillUnknown || last.Detail != "reading it back took longer than 5 minutes before a read-back gave a conclusive answer" {
				t.Errorf("%+v", last)
			}
		})
	}
}

// TestLimits_AReadThatHangs before a change is sent: that resource is recorded
// as not started, and the others go on.
func TestLimits_AReadThatHangs(t *testing.T) {
	for _, op := range []string{"modify", "revert"} {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, true)
			state, _, err := c.l.FoldState(widget("a"))
			if err != nil {
				t.Fatal(err)
			}
			id, _ := extractID(state)
			c.o.onRead = func(read string) {
				if read == id {
					c.clock.Move(5 * time.Minute)
				}
			}
			maxParallelShipNodes = 1
			t.Cleanup(func() { maxParallelShipNodes = maxParallelFromEnv() })
			rec := c.ship(c.ctx, p)
			a, b := resourceIn(t, rec, widget("a")), resourceIn(t, rec, widget("b"))
			if st, _ := a.LastState(); st != core.ResourcePending || !strings.HasPrefix(lastError(a), tooSlowToStart) || a.Errors[0].Classification != core.ErrorRetryable {
				t.Errorf("a: %s, %+v", st, a.Errors)
			}
			if st, _ := b.LastState(); st != core.ResourceApplied || c.o.sent.Load() != 1 {
				t.Errorf("b: %s, %+v, %d sent", st, b.Errors, c.o.sent.Load())
			}
			c.o.onRead = nil
			c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
		})
	}
}

// TestLimits_AtEachStep before a change is sent.
func TestLimits_AtEachStep(t *testing.T) {
	for _, op := range everyOp {
		for _, step := range []string{"schema", "configure", "check"} {
			if op != "create" && step == "configure" {
				continue // part of each read
			}
			t.Run(op+", "+step, func(t *testing.T) {
				c := newTimed(t)
				p := c.ready(op, false)
				hangs := func() { c.clock.Move(5 * time.Minute) }
				switch step {
				case "schema":
					c.o.onSchema = hangs
				case "configure":
					c.o.onConfigure = hangs
				case "check":
					c.o.onCheck = hangs
				}
				rec := c.ship(c.ctx, p)
				ra := rec.Resources[0]
				why := tooSlowToStart
				if op == "destroy" && step == "schema" {
					why = "nothing was applied in this attempt"
				}
				if st, _ := ra.LastState(); st != core.ResourcePending || !strings.HasPrefix(lastError(ra), why) || c.o.sent.Load() != 0 {
					t.Errorf("%s, %q, %d sent", st, lastError(ra), c.o.sent.Load())
				}
			})
		}
	}
}

// TestLimits_ADestroyTargetThatHangs: every destroy target is read before
// anything is applied, so nothing is.
func TestLimits_ADestroyTargetThatHangs(t *testing.T) {
	c := newTimed(t)
	p := c.ready("destroy", false)
	c.o.onRead = func(string) { c.clock.Move(5 * time.Minute) }
	rec := c.ship(c.ctx, p)
	for _, ra := range rec.Resources {
		if st, _ := ra.LastState(); st != core.ResourcePending || !strings.Contains(lastError(ra), "nothing was applied in this attempt") ||
			!strings.HasSuffix(lastError(ra), ": starting the provider, reading and planning took longer than 5 minutes") {
			t.Errorf("%s, %q", st, lastError(ra))
		}
	}
	if c.o.sent.Load() != 0 {
		t.Error("it sent something")
	}

	// The read just before its own destroy.
	var reads atomic.Int32 // the first two are made at the same time
	c.o.onRead = func(string) {
		if reads.Add(1) > 2 {
			c.clock.Move(5 * time.Minute)
		}
	}
	rec = c.ship(c.ctx, p)
	b := resourceIn(t, rec, widget("b"))
	if st, _ := b.LastState(); st != core.ResourcePending || !strings.HasPrefix(lastError(b), tooSlowToStart) || c.o.sent.Load() != 0 {
		t.Errorf("%s, %q, %d sent", st, lastError(b), c.o.sent.Load())
	}
	c.o.onRead = nil
	c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
}

// slowPool needs a long time for its provider, or never starts it.
type slowPool struct {
	ApplierPool
	gets  int
	onGet func(n int)
}

func (p *slowPool) Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error) {
	p.gets++
	p.onGet(p.gets)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return p.ApplierPool.Get(ctx, source, version)
}

// TestLimits_AProviderThatDoesNotStart: for a create, starting it is the first
// thing. For what is there already, ubx first learns what is sensitive, and
// asks the same provider only once for that.
func TestLimits_AProviderThatDoesNotStart(t *testing.T) {
	for _, op := range everyOp {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, op != "destroy")
			pool := &slowPool{SingleApplierPool(c.o, nil), 0, func(int) { c.clock.Move(5 * time.Minute) }}
			maxParallelShipNodes = 1
			t.Cleanup(func() { maxParallelShipNodes = maxParallelFromEnv() })
			rec, err := Ship(c.ctx, c.l, pool, "", p)
			if err != nil {
				t.Fatal(err)
			}
			want, prefix := 3, tooSlowToStart // once to learn, and once for each
			switch op {
			case "create":
				want = 2
			case "destroy":
				prefix = "nothing was applied in this attempt"
			}
			for _, ra := range rec.Resources {
				if st, _ := ra.LastState(); st != core.ResourcePending || !strings.HasPrefix(lastError(ra), prefix) {
					t.Errorf("%s, %q", st, lastError(ra))
				}
			}
			if pool.gets != want || c.o.sent.Load() != 0 {
				t.Errorf("asked for the provider %d times, %d sent", pool.gets, c.o.sent.Load())
			}
		})
	}
}

// TestLimits_ForEachResource: every one takes 4 minutes before its change is
// sent, and 4 more for that.
func TestLimits_ForEachResource(t *testing.T) {
	for _, op := range everyOp {
		t.Run(op, func(t *testing.T) {
			c := newTimed(t)
			p := c.ready(op, false)
			start := c.clock.Now()
			c.o.onCheck = func() { c.clock.Move(4 * time.Minute) }
			c.o.onSend = c.o.onCheck
			c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
			if took := c.clock.Now().Sub(start); took != 16*time.Minute {
				t.Errorf("it took %s", took)
			}
		})
	}
}

// TestLimits_WaitingForASlot is not part of a resource's 5 minutes: only so
// many are changed at once, and those can take hours.
func TestLimits_WaitingForASlot(t *testing.T) {
	maxParallelShipNodes = 1
	t.Cleanup(func() { maxParallelShipNodes = maxParallelFromEnv() })
	c := newTimed(t)
	p := c.ready("create", true)
	c.o.onSend = func() { c.clock.Move(time.Hour) }
	c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
}

// TestLimits_LooksIntoAnEarlierChange: that is a read before anything is sent,
// so it has 5 minutes too. The change stays unknown.
func TestLimits_LooksIntoAnEarlierChange(t *testing.T) {
	for _, op := range []string{"modify", "destroy"} {
		t.Run(op, func(t *testing.T) {
			c := newOneChange(t, op)
			c.interrupted()
			clock := testclock.New()
			c.h.readErr = func(string) error { clock.Move(5 * time.Minute); return context.Canceled }
			rec, err := Ship(WithClock(context.Background(), clock), c.l, c.pool, "", c.p)
			if err != nil {
				t.Fatal(err)
			}
			ra := resourceIn(t, rec, c.addr)
			last := ra.Transitions[len(ra.Transitions)-1]
			if last.State != core.ResourceStillUnknown || last.Detail != "starting the provider, reading and planning took longer than 5 minutes before a read-back gave a conclusive answer" {
				t.Errorf("%+v", last)
			}
		})
	}
}

// TestLimits_ADataSourceThatHangs: those are read before the attempt is
// recorded, and nothing is.
func TestLimits_ADataSourceThatHangs(t *testing.T) {
	c := newTimed(t)
	c.fake.setState("theirs", json.RawMessage(theirState))
	in := widgets("create", "a")
	in.DataSources = readLogs.DataSources
	p := c.accept(c.resolve(in))
	c.o.onRead = func(string) { c.clock.Move(5 * time.Minute) }
	_, err := Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p)
	if err == nil || err.Error() != "ship: nothing was applied: starting the provider, reading and planning took longer than 5 minutes" {
		t.Errorf("%v", err)
	}
	if attempts, _ := c.l.ApplyAttempts(p.ID); len(attempts) != 0 || c.o.sent.Load() != 0 {
		t.Errorf("%d attempts, %d sent", len(attempts), c.o.sent.Load())
	}
	c.o.onRead = nil
	c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied"})
}

// TestLimits_ReadingWhatTheChangeAffected: that comes after the result is
// recorded, and doesn't keep the lock.
func TestLimits_ReadingWhatTheChangeAffected(t *testing.T) {
	c := newTimed(t)
	p := c.accept(c.resolve(widgets("create", "a", "b", "c"))) // b needs a, and c needs b
	reads := 0
	c.o.onRead = func(string) { reads++; c.clock.Move(5 * time.Minute) }
	c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied", "c": "applied"})
	if reads != 1 {
		t.Errorf("after one read that hangs there were %d more", reads-1)
	}
}

// overdue is a context whose deadline passes when done is closed.
type overdue struct {
	context.Context
	done chan struct{}
}

func (o *overdue) Done() <-chan struct{} { return o.done }
func (o *overdue) Err() error {
	select {
	case <-o.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// TestLimits_TimeToStart: no resource is started after the caller's deadline,
// and what has begun is finished, with the tries that a create gets.
func TestLimits_TimeToStart(t *testing.T) {
	ctxs := map[string]func(c *timed) (context.Context, func()){
		"WithLimit": func(c *timed) (context.Context, func()) {
			ctx, done := WithLimit(c.ctx, time.Minute, context.DeadlineExceeded)
			t.Cleanup(done)
			return ctx, func() { c.clock.Move(time.Hour) }
		},
		"a deadline": func(c *timed) (context.Context, func()) {
			ctx := &overdue{Context: c.ctx, done: make(chan struct{})}
			return ctx, func() { close(ctx.done) }
		},
	}
	for name, limited := range ctxs {
		for _, op := range everyOp {
			t.Run(name+", "+op, func(t *testing.T) {
				c := newTimed(t)
				p := c.ready(op, false)
				ctx, passes := limited(c)
				c.o.onSend = passes
				rec := c.ship(ctx, p)
				var started, waiting *core.ResourceApply
				for _, ra := range rec.Resources {
					if st, _ := ra.LastState(); st == core.ResourceApplied {
						started = ra
					} else {
						waiting = ra
					}
				}
				if started == nil || waiting == nil || c.o.sent.Load() != 1 || !strings.HasPrefix(lastError(waiting), "not started: the time for this apply ran out, and") {
					t.Fatalf("%v, %d sent", states(rec), c.o.sent.Load())
				}
				c.o.onSend = nil
				c.wants(c.ship(c.ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
			})
		}
		t.Run(name+", a create that is tried again", func(t *testing.T) {
			c := newTimed(t)
			p := c.ready("create", false)
			ctx, passes := limited(c)
			c.o.refuse = func(n int64) error {
				switch n {
				case 2:
					passes()
					return &TerminalError{Err: errors.New("a cannot be found")}
				case 3:
					return &TerminalError{Err: errors.New("a cannot be found")}
				}
				return nil
			}
			c.wants(c.ship(ctx, p), "applied", map[string]string{"a": "applied", "b": "applied"})
		})
	}
}

// fullStore is a ledger store that takes no more apply records after some.
type fullStore struct {
	core.LedgerStore
	left int
}

func (s *fullStore) WriteApply(ctx context.Context, id string, attempt int64, data []byte) error {
	if s.left--; s.left < 0 {
		return errors.New("ExpiredToken: the security token is expired")
	}
	return s.LedgerStore.WriteApply(ctx, id, attempt, data)
}

// TestLedgerCannotBeWritten: after a change was sent, what came of it is in the
// error, because the ledger may not have it. Before that, nothing is sent.
func TestLedgerCannotBeWritten(t *testing.T) {
	for _, tt := range []struct {
		writes int // that work
		sent   int64
		want   string
	}{
		{2, 0, "ship: write apply record: ExpiredToken: the security token is expired. So the provider was not asked to change payments.fake_widget.a"},
		{3, 1, `ship: write apply record: ExpiredToken: the security token is expired. The ledger may not have what became of the changes that were sent, so keep this: payments.fake_widget.a is applied, and the provider finds it by {"id":"`},
	} {
		t.Run(fmt.Sprint(tt.writes), func(t *testing.T) {
			bucket := memblob.OpenBucket(nil)
			defer bucket.Close()
			store := &fullStore{ledgerstore.New(bucket), 1000}
			c := newTimed(t)
			c.l = core.OpenStore(store)
			p := c.accept(c.resolve(widgets("create", "a")))
			store.left = tt.writes
			_, err := Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p)
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) || c.o.sent.Load() != tt.sent {
				t.Fatalf("%d sent: %v", c.o.sent.Load(), err)
			}
			if tt.sent == 0 && err.Error() != tt.want { // it was not sent, so nothing is said of what became of it
				t.Errorf("%v", err)
			}
			store.left = 1000
			_, err = Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p)
			if again := errors.Is(err, ErrCreateResultUnknown); again != (tt.sent == 1) {
				t.Errorf("the next one: %v", err)
			}
		})
	}
}

// TestLedgerCannotBeWritten_NothingIsSent: whichever write is the first that
// fails, a change the ledger doesn't say was sent isn't.
func TestLedgerCannotBeWritten_NothingIsSent(t *testing.T) {
	for _, op := range everyOp {
		t.Run(op, func(t *testing.T) {
			refused := false
			for writes := range 20 {
				bucket := memblob.OpenBucket(nil)
				defer bucket.Close()
				store := &fullStore{ledgerstore.New(bucket), 1000}
				c := newTimed(t)
				c.l = core.OpenStore(store)
				p := c.ready(op, false)
				c.o.onSend = func() {
					attempts, err := c.l.ApplyAttempts(p.ID)
					if err != nil || len(attempts) != 1 || !asked(attempts[0]) {
						t.Errorf("with %d writes: sent, and the ledger does not say so: %v", writes, err)
					}
				}
				store.left = writes
				_, err := Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p)
				if err == nil {
					break
				}
				if strings.Contains(err.Error(), "So the provider was not asked to change") {
					refused = true
				}
			}
			if !refused {
				t.Error("no write that failed kept a change from being sent")
			}
		})
	}
}
