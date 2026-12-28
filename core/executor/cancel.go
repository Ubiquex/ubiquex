package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// What a cancelled apply does (UBI-367). Whoever cancels may have given up
// waiting or may want it to stop, and ubx can't tell which. So a resource
// whose change has been sent to the provider is finished: the call goes on,
// its result is recorded, and so is what is read afterwards to settle it.
// Nothing else is sent.
//
// How long that takes is the provider's to say, which has limits of its own
// for each type (UBI-368). Only what comes before has a short limit, and each
// resource has it for itself. So a node function works with two contexts: ctx,
// the caller's, and ready, which is ctx with that limit and is used up to the
// moment before in_flight is recorded. What comes after that uses what
// finishing makes of ctx.

const (
	// readyLimit is for starting the provider, reading and planning, before a
	// change is sent, and for the reads after one that used up begunLimit.
	readyLimit = 5 * time.Minute
	// begunLimit is for a change that has been sent. It is there only so that
	// a provider that never answers doesn't keep the apply lock for good.
	begunLimit = 3 * time.Hour
)

var (
	errNotReady = fmt.Errorf("starting the provider, reading and planning took longer than %.0f minutes", readyLimit.Minutes())
	errNotRead  = fmt.Errorf("reading it back took longer than %.0f minutes", readyLimit.Minutes())
	errNoAnswer = fmt.Errorf("ubx gave up waiting for the provider after %.0f hours", begunLimit.Hours())
)

// Clock is what the limits of an apply are measured with.
type Clock interface {
	Now() time.Time
	// AfterFunc is time.AfterFunc. It returns the timer's Stop.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

type clockKey struct{}

// WithClock gives ctx another clock, so that a test can let hours pass.
func WithClock(ctx context.Context, c Clock) context.Context {
	return context.WithValue(ctx, clockKey{}, c)
}

// ClockOf is the clock ctx has, the real one if nobody gave it another.
func ClockOf(ctx context.Context) Clock {
	if c, ok := ctx.Value(clockKey{}).(Clock); ok {
		return c
	}
	return realClock{}
}

// WithLimit is ctx, ended after d by the clock ctx has, with why as its cause.
func WithLimit(ctx context.Context, d time.Duration, why error) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := ClockOf(ctx).AfterFunc(d, func() { cancel(why) })
	return ctx, func() { stop(); cancel(nil) }
}

// GettingReady is ctx for what has to happen before a change can be sent. If
// that takes too long, context.Cause says so.
func GettingReady(ctx context.Context) (context.Context, context.CancelFunc) {
	return WithLimit(ctx, readyLimit, errNotReady)
}

// finishing is ctx for what follows sending a change. Neither cancelling ctx
// nor its deadline ends it.
func finishing(ctx context.Context) (context.Context, context.CancelFunc) {
	return WithLimit(context.WithoutCancel(ctx), begunLimit, errNoAnswer)
}

// settling is begun for the reads that find out what became of a change. If
// the change itself used up all the time, they get a little of their own.
func settling(begun context.Context) (context.Context, context.CancelFunc) {
	if begun.Err() == nil {
		return begun, func() {}
	}
	return WithLimit(context.WithoutCancel(begun), readyLimit, errNotRead)
}

// failedWith is what the apply record says of err, the error of a change that
// was sent. If ubx gave up on it, err only says that the call was cancelled.
func failedWith(begun context.Context, err error) string {
	if begun.Err() != nil {
		return whyEnded(begun) + ": " + err.Error()
	}
	return err.Error()
}

// tryAgain waits for d before another try of a create that has begun, and
// reports whether there is one. There is none if the apply was cancelled. If
// only the time to start resources is over, what has begun is finished.
func tryAgain(ctx, begun context.Context, d time.Duration) bool {
	return pause(ctx, d) || errors.Is(context.Cause(ctx), context.DeadlineExceeded) && pause(begun, d)
}

// whyEnded says why ctx is over. Whoever cancels it can give the reason as its
// cause.
func whyEnded(ctx context.Context) string {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, context.DeadlineExceeded):
		return "the time for this apply ran out"
	case errors.Is(cause, context.Canceled):
		return "this apply was cancelled"
	default:
		return cause.Error()
	}
}

// notStarted is what the apply record says of a resource that was not begun
// because ctx was over.
func notStarted(ctx context.Context) string {
	return "not started: " + whyEnded(ctx) + ", and this attempt had not asked the provider to change this resource. Apply the change again to go on with it"
}

// notBegun is Ship's error if ctx is over before the attempt is recorded.
func notBegun(ctx context.Context) error {
	switch {
	case ctx.Err() == nil:
		return nil
	case errors.Is(context.Cause(ctx), errNotReady):
		return &endedError{"ship: nothing was applied: " + whyEnded(ctx), ctx.Err()}
	}
	return &endedError{"ship: nothing was applied: " + whyEnded(ctx) + " before it began", ctx.Err()}
}

type endedError struct {
	says string
	err  error
}

func (e *endedError) Error() string { return e.says }
func (e *endedError) Unwrap() error { return e.err }

// pause waits for d, and reports whether ctx is still good afterwards.
func pause(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// unsettled is what a transition to still_unknown says after read-backs that
// did not settle what became of a change.
func unsettled(ctx context.Context) string {
	if ctx.Err() != nil {
		return whyEnded(ctx) + " before a read-back gave a conclusive answer"
	}
	return "reconciliation exhausted its retry budget without a conclusive answer"
}

// asked reports whether rec asked a provider for a change.
func asked(rec *core.ApplyRecord) bool {
	for _, ra := range rec.Resources {
		for _, t := range ra.Transitions {
			if t.State == core.ResourceInFlight {
				return true
			}
		}
	}
	return false
}
