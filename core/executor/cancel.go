package executor

import (
	"context"
	"errors"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// What a cancelled apply does (UBI-367). Whoever cancels may have given up
// waiting or may want it to stop, and ubx can't tell which. So a resource
// whose change has been sent to the provider is finished: the call goes on,
// its result is recorded, and so is what is read afterwards to settle it.
// Nothing else is sent.
//
// ctx is therefore used for everything up to the moment before in_flight is
// recorded, and what finishing makes of it for everything after that.

// finishing is ctx for what follows sending a change. Cancelling ctx does not
// end it. The deadline of ctx still does: without one, a provider that never
// answers would keep the apply, and its lock, for good.
func finishing(ctx context.Context) (context.Context, context.CancelFunc) {
	begun := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(begun, deadline)
	}
	return begun, func() {}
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
	if ctx.Err() == nil {
		return nil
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
