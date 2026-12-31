package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// applies is what one server knows of the applies of one stack. It lets one
// run at a time: a ledger in a remote store has no apply lock
// (core.ApplyLocker), and an apply whose call was cancelled goes on for as long
// as the provider needs. What runs in another process it does not know.
type applies struct {
	mu      sync.Mutex
	running *runningApply
	last    *runningApply // the one that ended last
	count   int           // of calls and applies, which numbers them in the order they began
}

// runningApply is one apply, from before it takes the apply lock.
type runningApply struct {
	hash   string
	number int
	clock  executor.Clock
	began  time.Time
	kinds  map[string]resourceOpKind

	mu        sync.Mutex
	resources map[string]*inProgress // by address

	// ended is closed when the apply has let go of the lock. The rest is set
	// before that, and is what the call that ran it returned.
	ended     chan struct{}
	out       any
	err       error
	cancelled bool // that call was cancelled, so it may have left resources out
}

// inProgress is what happens to a resource now.
type inProgress struct {
	doing string
	since time.Time
	sent  bool
}

// arrive numbers a call.
func (a *applies) arrive() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.count++
	return a.count
}

// begin makes p the running apply. If there is one, it returns that instead.
func (a *applies) begin(p *core.Proposal, clock executor.Clock) (r *runningApply, mine bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.beginLocked(p, clock)
}

// beginFor is begin for a call. If an apply of p that answers the call has ended
// already, it returns that one: it can begin and end before the call gets here, and
// then nothing is running that says so.
func (a *applies) beginFor(call int, p *core.Proposal, clock executor.Clock) (r *runningApply, mine bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last != nil && a.last.hash == p.ID && a.last.answers(call) {
		return a.last, false
	}
	return a.beginLocked(p, clock)
}

func (a *applies) beginLocked(p *core.Proposal, clock executor.Clock) (r *runningApply, mine bool) {
	if a.running != nil {
		return a.running, false
	}
	a.count++
	a.running = &runningApply{hash: p.ID, number: a.count, clock: clock, began: clock.Now(), kinds: addressOpKinds(p),
		resources: map[string]*inProgress{}, ended: make(chan struct{})}
	return a.running, true
}

// end says that r has ended, with what its call returns. Whoever waits for it
// may begin.
func (a *applies) end(r *runningApply, out any, err error, cancelled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r.out, r.err, r.cancelled = out, err, cancelled
	a.running, a.last = nil, r
	close(r.ended)
}

// answers reports whether what r returned is the answer to call too. r has ended.
func (r *runningApply) answers(call int) bool { return r.number > call && !r.cancelled }

// turn is the caller's to apply p, or what an apply of p returned that began
// after the caller's call did: two calls that wait for the same apply to end
// lead to one more, not two. It waits for a running apply of the same
// proposal, holding no lock, for as long as the call may wait. An apply of
// another proposal refuses the call at once.
func (st *servedStack) turn(ctx context.Context, p *core.Proposal, call int, wait *callWait) (mine, other *runningApply, err error) {
	for {
		r, free := st.applies.beginFor(call, p, executor.ClockOf(ctx))
		if free {
			return r, nil, nil
		}
		if r.hash != p.ID {
			return nil, nil, fmt.Errorf("not applied: %w, of proposal %s, and only one runs at a time. This call changed nothing, and nothing is wrong. %s. Call apply again %s, with the same proposal_hash",
				core.ErrApplyRunning, r.hash, r.progress(), r.callAgain())
		}
		select {
		case <-r.ended:
		case <-wait.over():
			wait.expired = true
		case <-ctx.Done():
		case <-st.set.stopping:
		}
		if ctx.Err() != nil { // also if the other one has ended: nobody is there to hear what this would do
			return nil, nil, fmt.Errorf("not applied: this call was cancelled while it waited for an earlier apply of this proposal to end, and changed nothing: %w", ctx.Err())
		}
		select {
		case <-st.set.stopping:
			return nil, nil, errServerStopping
		default:
		}
		select {
		case <-r.ended:
		default:
			return nil, nil, fmt.Errorf("not applied by this call, which changed nothing: an earlier apply of this proposal is still running. Nothing is wrong, some resources take long. %s. "+
				"Call apply again %s, with the same proposal_hash: that goes on with what is left, or says that the change is applied", r.progress(), r.callAgain())
		}
		if r.answers(call) {
			return nil, r, nil
		}
	}
}

// watch follows what happens to each resource (executor.WithProgress).
func (r *runningApply) watch(ev executor.ProgressEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now, kind := r.clock.Now(), r.kinds[ev.Address]
	is := r.resources[ev.Address]
	switch {
	case ev.Kind == "error" && is != nil && !is.sent:
		delete(r.resources, ev.Address) // it is not going to be sent
	case ev.Kind != "transition":
	case ev.State == string(core.ResourcePending):
		r.resources[ev.Address] = &inProgress{doing: "reading and planning", since: now}
	case ev.State == string(core.ResourceInFlight):
		r.resources[ev.Address] = &inProgress{doing: map[resourceOpKind]string{opCreate: "creating", opModify: "modifying", opDestroy: "destroying"}[kind], since: now, sent: true}
	case ev.State == string(core.ResourceUnknownPostTimeout) && kind != opCreate && is != nil:
		is.doing = "reading back the result of " + is.doing
	default:
		delete(r.resources, ev.Address)
	}
}

// progress says what the apply is doing now.
func (r *runningApply) progress() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock.Now()
	var all []string
	for addr, is := range r.resources {
		all = append(all, fmt.Sprintf("%s %s, for %s so far", is.doing, addr, inWords(now.Sub(is.since))))
	}
	if len(all) == 0 {
		return "No resource is being changed at this moment: it is starting a provider or reading"
	}
	slices.Sort(all)
	return "In progress: " + strings.Join(all, "; ")
}

// callAgain is when it is worth another call: soon at first, and less often the
// longer the apply has been running.
func (r *runningApply) callAgain() string {
	switch took := r.clock.Now().Sub(r.began); {
	case took < 5*time.Minute:
		return "in a minute"
	case took < 30*time.Minute:
		return "in 5 minutes"
	default:
		return "in 15 minutes"
	}
}

// inWords is d as a person says it.
func inWords(d time.Duration) string {
	of := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch hours, minutes := int(d.Hours()), int(d.Minutes())%60; {
	case d < time.Minute:
		return of(int(d.Seconds()), "second")
	case hours == 0:
		return of(minutes, "minute")
	case minutes == 0:
		return of(hours, "hour")
	default:
		return of(hours, "hour") + " " + of(minutes, "minute")
	}
}

var errServerStopping = errors.New("not applied: this server is stopping, and this call changed nothing")

// callWait is how long one call of apply waits, for a human's answer and for an
// earlier apply together. Its time begins with the first wait.
type callWait struct {
	set     *servedStacks
	timer   <-chan time.Time
	stop    func() bool
	expired bool // timer has said so, which it does once
}

func (w *callWait) over() <-chan time.Time {
	if w.expired {
		over := make(chan time.Time)
		close(over)
		return over
	}
	if w.timer == nil {
		w.timer, w.stop = w.set.startTimer(answerWait)
	}
	return w.timer
}

func (w *callWait) done() {
	if w.stop != nil {
		w.stop()
	}
}
