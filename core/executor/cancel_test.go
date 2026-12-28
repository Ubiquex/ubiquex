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

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// UBI-367. A cancelled apply finishes and records the resources whose change
// it has sent, and starts no other.

// obedient is a provider whose calls end when their context does, as a real
// one's do. The fakeApplier behind it looks at no context.
type obedient struct {
	*fakeApplier
	onSend    func()          // the provider has the request, and has done nothing yet
	onRead    func(id string) // before a read
	afterRead func(id string)
	onCheck   func()              // the last thing before a change is sent: CheckApply, or the plan of a destroy
	readErr   func() error        // instead of a read
	sent      atomic.Int64        // changes asked for
	refuse    func(n int64) error // instead of the nth change
}

func (o *obedient) ReadResource(ctx context.Context, schema any, typeName string, current json.RawMessage) (json.RawMessage, error) {
	if o.onRead != nil {
		id, _ := extractID(current)
		o.onRead(id)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.readErr != nil {
		if err := o.readErr(); err != nil {
			return nil, err
		}
	}
	state, err := o.fakeApplier.ReadResource(ctx, schema, typeName, current)
	if o.afterRead != nil {
		id, _ := extractID(current)
		o.afterRead(id)
	}
	return state, err
}

func (o *obedient) Schema(ctx context.Context) (any, map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return o.fakeApplier.Schema(ctx)
}

func (o *obedient) CheckApply(ctx context.Context, schema any, typeName string, prior, planned json.RawMessage) (map[string]core.SecretUse, error) {
	if o.onCheck != nil {
		o.onCheck()
	}
	return o.fakeApplier.CheckApply(ctx, schema, typeName, prior, planned)
}

func (o *obedient) PlanResourceChange(ctx context.Context, schema any, typeName string, prior, proposed json.RawMessage) (json.RawMessage, []byte, error) {
	if o.onCheck != nil {
		o.onCheck()
	}
	return o.fakeApplier.PlanResourceChange(ctx, schema, typeName, prior, proposed)
}

func (o *obedient) ApplyResourceChange(ctx context.Context, schema any, typeName string, prior, planned json.RawMessage, private []byte) (json.RawMessage, json.RawMessage, error) {
	n := o.sent.Add(1)
	if o.onSend != nil {
		o.onSend()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if o.refuse != nil {
		if err := o.refuse(n); err != nil {
			return nil, nil, err
		}
	}
	return o.fakeApplier.ApplyResourceChange(ctx, schema, typeName, prior, planned, private)
}

type cancelled struct {
	*sharedAddress
	o      *obedient
	ctx    context.Context
	cancel context.CancelCauseFunc
}

func newCancelled(t *testing.T) *cancelled {
	fastReadBacks(t)
	w := &sharedAddress{t, core.Open(t.TempDir()), newFakeApplier()}
	c := &cancelled{sharedAddress: w, o: &obedient{fakeApplier: w.fake}}
	c.ctx, c.cancel = context.WithCancelCause(context.Background())
	return c
}

func (c *cancelled) ship(ctx context.Context, p *core.Proposal) *core.ApplyRecord {
	c.Helper()
	rec, err := Ship(ctx, c.l, SingleApplierPool(c.o, nil), "", p)
	if err != nil {
		c.Fatal(err)
	}
	return rec
}

func widgets(op string, names ...string) resolver.IntentFile {
	var in resolver.IntentFile
	for i, name := range names {
		r := resolver.ResourceIntent{Type: "fake_widget", Name: name, Op: op, Config: json.RawMessage(`{"value":"` + op + `"}`)}
		if i > 0 && op != "destroy" {
			r.DependsOn = []string{widget(names[i-1]).String()}
		}
		if op == "destroy" {
			in.Destroys = append(in.Destroys, widget(name).String())
		} else {
			in.Resources = append(in.Resources, r)
		}
	}
	return in
}

func widget(name string) core.Address {
	return core.Address{Stack: "payments", Type: "fake_widget", Name: name}
}

// states is what rec says of each resource: its last state, and "not started"
// if that is why.
func states(rec *core.ApplyRecord) map[string]string {
	out := map[string]string{}
	for _, ra := range rec.Resources {
		st, _ := ra.LastState()
		out[ra.Address.Name] = string(st)
		if n := len(ra.Errors); n > 0 && strings.HasPrefix(ra.Errors[n-1].Message, "not started: this apply was cancelled, and this attempt had not asked") {
			out[ra.Address.Name] += ", not started"
		}
	}
	return out
}

func (c *cancelled) wants(rec *core.ApplyRecord, outcome string, want map[string]string) {
	c.Helper()
	if got := states(rec); rec.Summary == nil || rec.Summary.Outcome != outcome || fmt.Sprint(got) != fmt.Sprint(want) {
		b, _ := json.Marshal(rec)
		c.Errorf("%v, want %s %v\n%s", got, outcome, want, b)
	}
}

// TestCancelledShip_FinishesWhatItHasSent: of two resources, the second waits
// for the first. The next Ship asks only for the second.
func TestCancelledShip_FinishesWhatItHasSent(t *testing.T) {
	const applied, waits = "applied", "pending, not started"
	for _, op := range []string{"create", "modify", "destroy"} {
		t.Run(op, func(t *testing.T) {
			c := newCancelled(t)
			first, second := "a", "b"
			if op != "create" {
				c.applies(c.accept(c.resolve(widgets("create", "a", "b"))))
			}
			if op == "destroy" {
				first, second = "b", "a" // the dependent goes first
			}
			p := c.accept(c.resolve(widgets(op, "a", "b")))
			c.o.onSend = func() { c.cancel(nil) }
			c.wants(c.ship(c.ctx, p), "partially_applied", map[string]string{first: applied, second: waits})
			if n := c.o.sent.Load(); n != 1 {
				t.Fatalf("%d changes sent", n)
			}
			c.wants(c.ship(context.Background(), p), "applied", map[string]string{first: applied, second: applied})
			if n := c.o.sent.Load(); n != 2 {
				t.Errorf("%d changes sent", n)
			}
			if _, err := Ship(context.Background(), c.l, SingleApplierPool(c.o, nil), "", p); !errors.Is(err, ErrAlreadyApplied) {
				t.Errorf("the change is not finished: %v", err)
			}
		})
	}
}

// TestCancelledShip_Revert: the same for a drift_revert, which goes through its
// resources one after the other.
func TestCancelledShip_Revert(t *testing.T) {
	c := newCancelled(t)
	adoptFake(t, c.l, c.fake, widget("a"), "one")
	adoptFake(t, c.l, c.fake, widget("b"), "one")
	p := acceptRevert(t, c.l, "payments", driftFake(t, c.l, c.fake, widget("a"), "two"), driftFake(t, c.l, c.fake, widget("b"), "two"))
	c.o.onSend = func() { c.cancel(nil) }
	c.wants(c.ship(c.ctx, p), "partially_applied", map[string]string{"a": "applied", "b": "pending, not started"})
	c.wants(c.ship(context.Background(), p), "applied", map[string]string{"a": "applied", "b": "applied"})
	if n := c.o.sent.Load(); n != 2 {
		t.Errorf("%d changes sent", n)
	}
}

// TestCancelledShip_FinishesAllInProgress: several are changed at once.
func TestCancelledShip_FinishesAllInProgress(t *testing.T) {
	c := newCancelled(t)
	in := widgets("create", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l")
	for i := range in.Resources {
		in.Resources[i].DependsOn = nil
	}
	p := c.accept(c.resolve(in))
	all := make(chan struct{})
	var there atomic.Int64
	c.o.onSend = func() {
		if there.Add(1) == int64(maxParallelShipNodes) {
			c.cancel(nil)
			close(all)
		}
		<-all
	}
	rec := c.ship(c.ctx, p)
	if rec.Summary.ResourcesApplied != int64(maxParallelShipNodes) || rec.Summary.ResourcesStillUnknown != 0 || int(c.o.sent.Load()) != maxParallelShipNodes {
		t.Errorf("%d sent: %+v", c.o.sent.Load(), rec.Summary)
	}
	if again := c.ship(context.Background(), p); again.Summary.Outcome != "applied" || int(c.o.sent.Load()) != len(in.Resources) {
		t.Errorf("%d sent: %+v", c.o.sent.Load(), again.Summary)
	}
}

// TestCancelledShip_BeforeAnythingIsSent: wherever it is cancelled before that,
// nothing is asked for and nothing is unknown.
func TestCancelledShip_BeforeAnythingIsSent(t *testing.T) {
	t.Run("before it begins", func(t *testing.T) {
		c := newCancelled(t)
		p := acceptChange(t, c.l, "payments", []json.RawMessage{changeCreateJSON(t, widget("a"), `{"value":"a","pw":{"$secret":{"name":"one"}}}`)})
		c.cancel(nil)
		read := false
		_, err := Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p, ReadSecrets(func([]string) error { read = true; return nil }))
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nothing was applied: this apply was cancelled before it began") {
			t.Errorf("%v", err)
		}
		if attempts, _ := c.l.ApplyAttempts(p.ID); len(attempts) != 0 || c.o.sent.Load() != 0 || read {
			t.Errorf("%d attempts, %d sent, secrets read: %v", len(attempts), c.o.sent.Load(), read)
		}
	})
	t.Run("while the secrets are read", func(t *testing.T) {
		c := newCancelled(t)
		p := acceptChange(t, c.l, "payments", []json.RawMessage{changeCreateJSON(t, widget("a"), `{"value":"a","pw":{"$secret":{"name":"one"}}}`)})
		_, err := Ship(c.ctx, c.l, SingleApplierPool(c.o, nil), "", p, ReadSecrets(func([]string) error { c.cancel(nil); return nil }))
		if attempts, _ := c.l.ApplyAttempts(p.ID); !errors.Is(err, context.Canceled) || len(attempts) != 0 {
			t.Errorf("%d attempts, %v", len(attempts), err)
		}
	})
	for _, op := range []string{"create", "modify", "destroy"} {
		t.Run(op+", at the last check", func(t *testing.T) {
			c := newCancelled(t)
			if op != "create" {
				c.applies(c.accept(c.resolve(widgets("create", "a"))))
			}
			p := c.accept(c.resolve(widgets(op, "a")))
			c.o.onCheck = func() { c.cancel(nil) }
			c.wants(c.ship(c.ctx, p), "failed", map[string]string{"a": "pending, not started"})
			if n := c.o.sent.Load(); n != 0 {
				t.Errorf("%d changes sent", n)
			}
			c.wants(c.ship(context.Background(), p), "applied", map[string]string{"a": "applied"})
		})
	}
	t.Run("destroy, before what was read is compared", func(t *testing.T) {
		c := newCancelled(t)
		c.applies(c.accept(c.resolve(widgets("create", "a"))))
		p := c.accept(c.resolve(widgets("destroy", "a")))
		reads := 0
		c.o.onRead = func(id string) {
			if reads++; reads == 2 {
				c.fake.setState(id, json.RawMessage(`{"id":"`+id+`","value":"somebody's"}`))
			}
		}
		c.o.afterRead = func(string) {
			if reads == 2 {
				c.cancel(nil)
			}
		}
		rec := c.ship(c.ctx, p)
		c.wants(rec, "failed", map[string]string{"a": "pending, not started"})
	})
	for _, op := range []string{"modify", "destroy"} {
		for n := 1; n <= 4; n++ {
			t.Run(fmt.Sprintf("%s, at read %d", op, n), func(t *testing.T) {
				c := newCancelled(t)
				c.applies(c.accept(c.resolve(widgets("create", "a"))))
				p := c.accept(c.resolve(widgets(op, "a")))
				reads := 0
				c.o.onRead = func(string) {
					if reads++; reads == n {
						c.cancel(nil)
					}
				}
				rec := c.ship(c.ctx, p)
				if reads < n {
					c.wants(rec, "applied", map[string]string{"a": "applied"})
					return
				}
				if c.o.sent.Load() == 1 { // the read was one that settles what was sent
					c.wants(rec, "applied", map[string]string{"a": "applied"})
					return
				}
				c.wants(rec, "failed", map[string]string{"a": "pending, not started"})
				if got := outcomes(rec.Resources[0]); strings.Contains(got, OutcomePresentDrifted) || strings.Contains(got, OutcomeAlreadyAbsent) {
					t.Errorf("it says %q of a read that was cancelled", got)
				}
				c.wants(c.ship(context.Background(), p), "applied", map[string]string{"a": "applied"})
			})
		}
	}
}

// TestCancelledShip_ReadsBack: what settles a change is done too, also when the
// provider's answer is an error, or takes several reads.
func TestCancelledShip_ReadsBack(t *testing.T) {
	for _, op := range []string{"modify", "destroy"} {
		t.Run(op, func(t *testing.T) {
			c := newCancelled(t)
			c.applies(c.accept(c.resolve(widgets("create", "a"))))
			p := c.accept(c.resolve(widgets(op, "a")))
			c.o.onSend = func() {
				c.cancel(nil)
				failures := 2
				c.o.readErr = func() error {
					if failures--; failures >= 0 {
						return errors.New("throttled")
					}
					return nil
				}
			}
			if op == "modify" {
				c.o.refuse = func(int64) error { return errors.New("connection reset") }
				rec := c.ship(c.ctx, p)
				if st := states(rec)["a"]; st != "failed" || outcomes(rec.Resources[0]) != "inconclusive inconclusive failed" {
					t.Errorf("%s %q", st, outcomes(rec.Resources[0]))
				}
				return
			}
			rec := c.ship(c.ctx, p)
			c.wants(rec, "applied", map[string]string{"a": "applied"})
			if got := outcomes(rec.Resources[0]); got != "present_matches inconclusive inconclusive destroyed" {
				t.Errorf("%q", got)
			}
		})
	}
}

// TestCancelledShip_AFailedDestroyIsLookedUp: the provider's error does not say
// whether the resource is gone.
func TestCancelledShip_AFailedDestroyIsLookedUp(t *testing.T) {
	c := newCancelled(t)
	c.applies(c.accept(c.resolve(widgets("create", "a"))))
	p := c.accept(c.resolve(widgets("destroy", "a")))
	c.o.onSend = func() { c.cancel(nil) }
	c.o.refuse = func(int64) error { return errors.New("connection reset") }
	rec := c.ship(c.ctx, p)
	if got := outcomes(rec.Resources[0]); got != "present_matches failed" {
		t.Errorf("%q, %v", got, states(rec))
	}
}

// TestCancelledShip_SaysWhyOfEach: also of one that waited for a resource that
// was not started, or that failed.
func TestCancelledShip_SaysWhyOfEach(t *testing.T) {
	for _, fails := range []bool{false, true} {
		c := newCancelled(t)
		p := c.accept(c.resolve(widgets("create", "a", "b", "c")))
		c.o.onSend = func() { c.cancel(nil) }
		first := "applied"
		if fails {
			c.o.refuse = func(int64) error { return errors.New("connection reset") }
			first = "unknown_post_timeout"
		}
		rec := c.ship(c.ctx, p)
		got := states(rec)
		if got["a"] != first || got["b"] != "pending, not started" || got["c"] != "pending, not started" {
			t.Errorf("fails %v: %v", fails, got)
		}
	}
}

// TestCancelledShip_NoMoreTries of a create that failed because what it needs
// is not visible yet. A try that is under way is finished.
func TestCancelledShip_NoMoreTries(t *testing.T) {
	notVisible := &TerminalError{Err: errors.New("NoSuchEntity: a cannot be found")}
	for _, tt := range []struct {
		name   string
		at     int64 // the call during which it is cancelled; the first is for a
		fails  int64 // the calls up to this one fail
		state  string
		detail string
	}{
		{"during the first try", 2, 9, "unknown_post_timeout", "not tried again: this apply was cancelled"},
		{"during a later try", 3, 9, "unknown_post_timeout", "not tried again: this apply was cancelled"},
		{"during a later try that works", 3, 2, "applied", "dependency became visible, retry succeeded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newCancelled(t)
			p := c.accept(c.resolve(widgets("create", "a", "b")))
			c.o.onSend = func() {
				if c.o.sent.Load() == tt.at {
					c.cancel(nil)
				}
			}
			c.o.refuse = func(n int64) error {
				if n > 1 && n <= tt.fails {
					return notVisible
				}
				return nil
			}
			rec := c.ship(c.ctx, p)
			b := resourceIn(t, rec, widget("b"))
			if st, _ := b.LastState(); string(st) != tt.state || b.Reconciliation[len(b.Reconciliation)-1].Detail != tt.detail || c.o.sent.Load() != tt.at {
				t.Errorf("%s after %d calls: %+v", st, c.o.sent.Load(), b.Reconciliation)
			}
		})
	}
}

// TestCancelledShip_DoesNotWaitOut a pause between two tries or two reads.
func TestCancelledShip_DoesNotWaitOut(t *testing.T) {
	c := newCancelled(t)
	eventualConsistencyBackoffSchedule = []time.Duration{time.Hour, time.Hour}
	p := c.accept(c.resolve(widgets("create", "a", "b")))
	c.o.refuse = func(n int64) error {
		if n > 1 {
			time.AfterFunc(20*time.Millisecond, func() { c.cancel(nil) })
			return &TerminalError{Err: errors.New("a cannot be found")}
		}
		return nil
	}
	c.ship(c.ctx, p)

	// Nor one between reads that look into what an earlier attempt sent.
	d := newOneChange(t, "destroy")
	eventualConsistencyBackoffSchedule = []time.Duration{time.Hour, time.Hour}
	d.interrupted()
	d.h.readErr = func(string) error { return errors.New("throttled") }
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	rec, err := Ship(ctx, d.l, d.pool, "", d.p)
	if err != nil {
		t.Fatal(err)
	}
	ra := resourceIn(t, rec, d.addr)
	last := ra.Transitions[len(ra.Transitions)-1]
	if last.State != core.ResourceStillUnknown || last.Detail != "this apply was cancelled before a read-back gave a conclusive answer" {
		t.Errorf("%+v", last)
	}
	d.h.readErr = nil
	if st, _ := d.ship().LastState(); st != core.ResourceApplied {
		t.Errorf("the next one: %s", st)
	}
}

// TestCancelledShip_KeepsAnEarlierUnknown: an attempt that starts nothing does
// not say that nothing was asked before.
func TestCancelledShip_KeepsAnEarlierUnknown(t *testing.T) {
	c := newOneChange(t, "modify")
	c.interrupted()
	ctx, cancel := context.WithCancel(context.Background())
	c.pool.ApplierPool = &cancellingPool{ApplierPool: c.pool.ApplierPool, cancel: cancel}
	rec, err := Ship(ctx, c.l, c.pool, "", c.p)
	if err != nil {
		t.Fatal(err)
	}
	c.wants(resourceIn(t, rec, c.addr), core.ResourceStillUnknown, "")
	c.wants(c.ship(), core.ResourceApplied, "applied")
}

// cancellingPool cancels when a resource gets its provider. Before that, Ship
// has asked for it once, to learn what is sensitive.
type cancellingPool struct {
	ApplierPool
	gets   int
	cancel func()
}

func (p *cancellingPool) Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error) {
	if p.gets++; p.gets == 2 {
		p.cancel()
	}
	return p.ApplierPool.Get(ctx, source, version)
}

// TestCancelledShip_RecordsWhatItChangedElsewhere: attaching changed the role,
// and that is recorded as after any apply.
func TestCancelledShip_RecordsWhatItChangedElsewhere(t *testing.T) {
	c := newCancelled(t)
	p := c.accept(c.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{
		{Type: "fake_widget", Name: "role", Op: "create", Config: json.RawMessage(`{"value":"role","attachment_count":0}`)},
		{Type: "fake_attachment", Name: "att", Op: "create", Config: json.RawMessage(`{"value":"att","role_id":{"$ref":{"to":"payments.fake_widget.role.id"}}}`)},
	}}))
	c.o.onSend = func() {
		if c.o.sent.Load() == 2 {
			c.cancel(nil)
		}
	}
	c.ship(c.ctx, p)
	state, _, err := c.l.FoldState(roleAddr)
	if err != nil || !strings.Contains(string(state), `"attachment_count":1`) {
		t.Errorf("%s, %v", state, err)
	}
}

// TestShip_Deadline: a call that is still running when the time is up is given
// up, as it was before, and nothing else starts. The record says why, as it
// does for a cause that the caller gives.
func TestShip_Deadline(t *testing.T) {
	c := newCancelled(t)
	p := c.accept(c.resolve(widgets("create", "a", "b")))
	ctx, cancel := context.WithTimeout(c.ctx, 50*time.Millisecond)
	defer cancel()
	c.o.onSend = func() {
		c.cancel(nil) // which gives it no more time
		time.Sleep(100 * time.Millisecond)
	}
	rec := c.ship(ctx, p)
	if got := states(rec); got["a"] != "unknown_post_timeout" || c.o.sent.Load() != 1 {
		t.Errorf("%v", got)
	}

	tooLate, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	left, leave := context.WithCancelCause(context.Background())
	for want, tt := range map[string]struct {
		ctx context.Context
		end func()
	}{
		"not started: the time for this apply ran out, and": {tooLate, func() { <-tooLate.Done() }},
		"not started: the client left, and":                 {left, func() { leave(errors.New("the client left")) }},
	} {
		c := newCancelled(t)
		p := c.accept(c.resolve(widgets("create", "a", "b")))
		c.o.refuse = func(int64) error { tt.end(); return nil } // after a went through
		rec := c.ship(tt.ctx, p)
		b := resourceIn(t, rec, widget("b"))
		if rec.Summary.ResourcesApplied != 1 || len(b.Errors) != 1 || !strings.HasPrefix(b.Errors[0].Message, want) || b.Errors[0].Classification != core.ErrorRetryable {
			t.Errorf("%+v, want %s", b.Errors, want)
		}
	}
}
