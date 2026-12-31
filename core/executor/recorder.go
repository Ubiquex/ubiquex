package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/ubiquex/ubiquex/core"
)

// recorder is the single point of contact for every piece of state a
// shipChange walk shares across node goroutines (UBI-67 session 2) --
// rec.Resources, resultsByAddr, and the three outcome counters. Every
// method takes recorder's own mutex for its whole body, so two nodes'
// own recordTransition/recordError/persist calls (or any direct
// ResourceApply field write) can never interleave with each other, nor
// with a persist() call's own json.Marshal walking every node's
// *ResourceApply -- session 1's own empirically-proven finding (5 of 8
// concurrently-appended resource entries silently lost, plus repeated
// race-detector failures on rec.Resources and on a sibling ra's own
// fields read mid-mutation) is what this exists to make structurally
// impossible, not merely less likely.
//
// rec.Resources itself is never appended to during a concurrent walk --
// shipChange pre-allocates one *core.ResourceApply per node, in
// changeNodesOf's own topo order, before any goroutine starts (see
// shipChange's own doc comment) -- so the slice's own length/order is
// fixed and race-free by construction; only the ResourceApply values it
// points at, resultsByAddr, and the counters are mutated during the
// walk, and only ever through this type.
//
// shipDriftRevert (still fully serial -- drift_revert proposals are out
// of this ticket's scope, ubiquex-knowledge/docs/engine/executor.md's own "Serial execution in
// delta order" section) constructs one too, rather than a second,
// lock-free code path existing for the identical operations: an
// uncontended mutex lock/unlock is negligible overhead, and one
// mechanism instead of two that could quietly drift apart is worth that
// cost.
type recorder struct {
	mu  sync.Mutex
	l   *core.Ledger
	rec *core.ApplyRecord

	resultsByAddr map[string]json.RawMessage

	// readSecrets is ReadSecrets' function, for a secret that a modify turns
	// out to need (sendAgain).
	readSecrets func(names []string) error

	resourcesApplied      int64
	resourcesFailed       int64
	resourcesStillUnknown int64

	stale bool
}

// newRecorder builds a recorder over rec, seeded with seed (a caller-
// owned map -- copied, never aliased, so a caller's own subsequent
// mutation of its own seed map after this call can never race with the
// recorder's internal one).
func newRecorder(l *core.Ledger, rec *core.ApplyRecord, seed map[string]json.RawMessage, readSecrets func([]string) error) *recorder {
	m := make(map[string]json.RawMessage, len(seed))
	for k, v := range seed {
		m[k] = v
	}
	return &recorder{l: l, rec: rec, resultsByAddr: m, readSecrets: readSecrets}
}

// notingPool notes in the apply record which program each provider is that it
// hands out, if the provider can say.
type notingPool struct {
	ApplierPool
	rcd *recorder
}

func (n notingPool) Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error) {
	app, config, err := n.ApplierPool.Get(ctx, source, version)
	if p, ok := app.(interface{ Program() *core.ProviderProgram }); err == nil && ok && p.Program() != nil {
		n.rcd.mu.Lock()
		defer n.rcd.mu.Unlock()
		if n.rcd.rec.ProviderPrograms == nil {
			n.rcd.rec.ProviderPrograms = map[string]core.ProviderProgram{}
		}
		n.rcd.rec.ProviderPrograms[source] = *p.Program()
	}
	return app, config, err
}

// markStale notes that a resource was not what its change was approved for.
func (r *recorder) markStale() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stale = true
}

func (r *recorder) sawStale() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stale
}

// persist durably saves the current record -- the exact
// l.SaveApplyProgress(rec) call every ship*Node function already made
// directly before this session; now the one and only place that ever
// does, so a concurrent call from a sibling node's own goroutine can
// never overlap with it.
func (r *recorder) persist() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.l.SaveApplyProgress(r.rec); err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	return nil
}

// sending records that the provider is about to be asked for ra. If the ledger
// can't be written, nothing may be sent, and ra stays as it was.
func (r *recorder) sending(ctx context.Context, ra *core.ResourceApply) error {
	r.transition(ctx, ra, core.ResourceInFlight, "")
	err := r.persist()
	if err == nil {
		return nil
	}
	r.mutate(ra, func(ra *core.ResourceApply) { ra.Transitions = ra.Transitions[:len(ra.Transitions)-1] })
	return fmt.Errorf("%w. So the provider was not asked to change %s", err, ra.Address)
}

// transition mutates ra's own Transitions (recordTransition's existing
// behavior, unchanged) under the shared lock -- ra is exclusive to one
// node's own goroutine, but a DIFFERENT goroutine's concurrent persist()
// call walks every node's ra transitively via json.Marshal(rec), so this
// write must never happen unsynchronized against that read.
func (r *recorder) transition(ctx context.Context, ra *core.ResourceApply, state core.ResourceState, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	recordTransition(ctx, ra, state, detail)
}

// recordErr mirrors transition, for recordError's own existing behavior.
// Named recordErr, not error, to avoid shadowing the builtin interface
// name at every call site.
func (r *recorder) recordErr(ctx context.Context, ra *core.ResourceApply, message string, class core.ErrorClassification) {
	r.mu.Lock()
	defer r.mu.Unlock()
	recordError(ctx, ra, message, class)
}

// stopped records that this attempt ends at ra without asking the provider
// for anything, and why. If an earlier attempt did ask, and nobody knows
// what became of that, ra stays unknown: ending it at pending would say
// that nothing was asked, and the next attempt would believe it (UBI-350).
// The caller has recorded pending, or, for neverSent, failed.
//
// Once ctx is over, what could be retried failed because of that, so that is
// what it says.
func (r *recorder) stopped(ctx context.Context, ra *core.ResourceApply, hist resourceHistory, message string, class core.ErrorClassification) error {
	if class == core.ErrorRetryable && ctx.Err() != nil {
		message = notStarted(ctx)
	}
	r.recordErr(ctx, ra, message, class)
	if hist.unresolved() {
		r.transition(ctx, ra, core.ResourceStillUnknown, "an earlier attempt asked the provider for this change, and this one stopped before looking into what became of it")
		r.tally(core.ResourceStillUnknown)
	} else {
		r.tally(core.ResourceFailed)
	}
	return r.persist()
}

// answered records a create or a modify that the provider says it made, with what
// it said. If there is no state then the entry says why.
func (r *recorder) answered(ctx context.Context, ra *core.ResourceApply, a answer) {
	r.mutate(ra, func(ra *core.ResourceApply) {
		ra.ProviderResult, ra.Lookup, ra.StateMissing = a.state, a.lookup, a.missing
		if len(ra.Lookup) == 0 {
			ra.Lookup = core.DeriveLookupFromResult(a.state, nil)
		}
	})
	r.transition(ctx, ra, core.ResourceApplied, "")
	if a.missing != "" {
		emitProgress(ctx, ProgressEvent{Address: ra.Address.String(), Kind: "state_missing", Detail: ra.StateMissingSays()})
	}
}

// noOutput is what to record of err, which stopped a change that needs a value
// from another one.
func (r *recorder) noOutput(err error) string {
	says := fmt.Sprintf("resolve dependency output: %v", err)
	var missing *outputMissing
	if !errors.As(err, &missing) {
		return says
	}
	addr, _ := core.ParseAddress(missing.addr)
	if why, err := r.l.StateMissing(addr); err == nil && why != "" {
		return fmt.Sprintf("%s. %v. Then plan again what needs it", says, core.NoStateError(addr, why))
	}
	return says
}

// neverSent records a change of which no request was sent (NotSentError), so it
// was not made: failed, unless an earlier attempt's call may have made it.
func (r *recorder) neverSent(ctx context.Context, ra *core.ResourceApply, hist resourceHistory, why error) error {
	if !hist.unresolved() {
		r.transition(ctx, ra, core.ResourceFailed, "no request to change anything was sent, so nothing was changed")
	}
	class := core.ErrorTerminal
	if errors.Is(why, context.Canceled) || errors.Is(why, context.DeadlineExceeded) {
		class = core.ErrorRetryable
	}
	return r.stopped(ctx, ra, hist, why.Error(), class)
}

// mutate runs fn (an arbitrary direct write to ra's own fields --
// ProviderResult, Lookup, Reconciliation) under the shared lock. Every
// such write in shipCreate/shipModifyNode/shipDestroyNode/reconcileLoop/
// reconcileDestroyLoop goes through this now, for the identical reason
// transition/recordErr do: a concurrent persist() elsewhere reads these
// same fields.
func (r *recorder) mutate(ra *core.ResourceApply, fn func(*core.ResourceApply)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(ra)
}

// tally increments the one outcome counter matching state -- the locked
// counterpart to tallyOutcome's own switch, called from the same call
// sites tallyOutcome already was.
func (r *recorder) tally(state core.ResourceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch state {
	case core.ResourceApplied:
		r.resourcesApplied++
	case core.ResourceFailed:
		r.resourcesFailed++
	case core.ResourceStillUnknown:
		r.resourcesStillUnknown++
	}
}

// counts returns the current outcome tallies -- read once, after every
// node has reached a terminal state (the scheduler's own join point),
// mirroring exactly what shipChange's local resourcesApplied/
// resourcesFailed/resourcesStillUnknown variables held directly before
// this session.
func (r *recorder) counts() (applied, failed, stillUnknown int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resourcesApplied, r.resourcesFailed, r.resourcesStillUnknown
}

// setResult records addr's own applied ProviderResult -- the locked
// counterpart of shipChange's own former "resultsByAddr[key] =
// ra.ProviderResult" line, called from the same completion point.
func (r *recorder) setResult(addr string, result json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resultsByAddr[addr] = result
}

// hasResult reports whether addr has a recorded (i.e. applied) result --
// the locked counterpart of shipChange's own former "resultsByAddr[dep]"
// membership check.
func (r *recorder) hasResult(addr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.resultsByAddr[addr]
	return ok
}

// snapshotResults returns a fresh, private copy of every result
// recorded so far -- taken once per node, synchronously, at the moment
// the scheduler decides that node's own dependencies are all resolved
// (so the entries this node's own config substitution needs are already
// final and will never change again) and dispatches its goroutine. The
// node's own goroutine then reads this COPY for the rest of its run
// (substituteComputed/substituteModificationComputed), needing no
// further synchronization at all -- simpler, and just as correct, as
// threading a locked accessor through every existing call site those two
// functions already have.
func (r *recorder) snapshotResults() map[string]json.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]json.RawMessage, len(r.resultsByAddr))
	for k, v := range r.resultsByAddr {
		m[k] = v
	}
	return m
}

// unsaved is err, which ended the attempt because the ledger could not be
// written, with what this attempt knows of the changes it had sent. The ledger
// may say no more of them than that they were asked for, and nobody else knows
// what came of it (UBI-368). Call it when nothing else runs.
func (r *recorder) unsaved(err error) error {
	if err == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var known []string
	for _, ra := range r.rec.Resources {
		sent := false
		for _, t := range ra.Transitions {
			sent = sent || t.State == core.ResourceInFlight
		}
		if !sent {
			continue
		}
		state, _ := ra.LastState()
		of := fmt.Sprintf("%s is %s", ra.Address, state)
		if state == core.ResourceApplied && len(ra.Lookup) > 0 {
			of += ", and the provider finds it by " + string(ra.Lookup)
		}
		known = append(known, of)
	}
	if len(known) == 0 {
		return err
	}
	return fmt.Errorf("%w. The ledger may not have what became of the changes that were sent, so keep this: %s", err, strings.Join(known, "; "))
}
