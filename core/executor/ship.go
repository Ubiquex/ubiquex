// Package executor implements ubiquex-knowledge/docs/engine/executor.md's failure-state machine:
// ubx ship's v1 scope, shipping accepted drift_revert proposals. This
// package is hermetic -- it depends only on core and its own Applier
// interface, never on package provider directly. Provider wiring (a
// concrete Applier backed by a real tfplugin client) is explicit
// next-slice work; this package is
// exercised here against a hermetic fake with scriptable failures, per
// ubiquex-knowledge/records/executor-adversarial.md's required-outcome program.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// Applier is core/executor's own minimal view of "something that can read
// a resource's live state and apply a change to it." ReadResource (via the
// embedded core.StateReader) is reused unchanged for both freshness
// verification (core.VerifyFreshness) and this package's own
// reconcile-by-query step; ApplyResourceChange is the one new capability
// the executor needs beyond what core.StateReader already defines for
// scanning.
type Applier interface {
	core.StateReader

	// ApplyResourceChange asks the provider to move resourceType's state
	// from priorState to plannedState, returning the provider's post-apply
	// attributes. result is unredacted -- callers wiring a real provider
	// (session 3) are responsible for running it through provider.Redact
	// before it's written anywhere persistent (ubiquex-knowledge/docs/engine/schema.md's apply-record
	// amendment); this package never inspects or redacts it itself, the
	// same core/provider zero-import boundary UBI-23 established.
	//
	// plannedPrivate is nil for every kind this codebase shipped before
	// UBI-30's own correction (create/modify's "no separate plan phase"
	// shortcut needs none, verified empirically, UBI-26/27) -- a destroy
	// is the one exception: shipDestroyNode always threads through the
	// real bytes a matching PlanResourceChange call produced. Found
	// empirically, not assumed (UBI-30's own live AWS finale): calling
	// ApplyResourceChange for a destroy with plannedPrivate left nil
	// silently no-ops against a real, complex SDKv2 provider -- it returns
	// success without actually invoking the resource's own Delete function
	// at all, since the provider's internal shim uses PlannedPrivate,
	// not just "PlannedState is null," to recognize a genuine destroy.
	//
	// An error satisfying errors.As(err, *TerminalError) is never retried
	// within one ship invocation (ubiquex-knowledge/docs/engine/executor.md's "terminal"
	// classification: the provider gave a real, structured answer). Any
	// other error is treated as "retryable" and triggers reconcile-by-query
	// rather than an immediate failure.
	//
	// lookup is UBI-63 session 2's own addition: the resource's own
	// lookup key (core.DeriveLookupFromResult's own {"id": ..., ...}
	// shape), computed by the implementation, which has a concrete
	// schema in scope here even though this interface's own
	// resourceSchema parameter stays intentionally opaque (any) -- the
	// same core/provider zero-import boundary result's own doc comment
	// already established. A create whose real schema has an "id" that
	// alone doesn't round-trip back into a working re-read (found live:
	// aws_iam_role_policy_attachment, whose own ReadResource needs
	// "role"/"policy_arn" present too) needs those extra fields captured
	// here, at the one place a concrete schema is actually available --
	// never re-derived later from an already-too-narrow stored value.
	// May be nil (a legitimate "nothing beyond the default derivation"
	// answer, or an implementation that hasn't been updated for this)
	// -- callers fall back to their own default derivation in that case.
	ApplyResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage, plannedPrivate []byte) (result json.RawMessage, lookup json.RawMessage, err error)

	// PlanResourceChange asks the provider to compute a real plan moving
	// resourceType's state from priorState toward proposedNewState,
	// returning the provider's own planned state and the opaque
	// plannedPrivate bytes a matching ApplyResourceChange call must carry
	// (UBI-30's own correction to ubiquex-knowledge/docs/engine/executor.md's original design --
	// see ApplyResourceChange's own doc comment above for why this call is
	// unconditionally required before a destroy's own Apply, not an
	// optional refinement).
	PlanResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, proposedNewState json.RawMessage) (plannedState json.RawMessage, plannedPrivate []byte, err error)

	// CheckApply reports what would stop ApplyResourceChange from sending
	// this request, such as a value of the wrong type, without asking the
	// provider for anything (UBI-350). It is called before in_flight is
	// recorded, so that a mistake ubx can find by itself is never recorded
	// as a call whose result is unknown.
	//
	// plannedState can hold references to declared secrets, which an
	// Applier replaces by their values on the way to the provider and
	// nowhere else (UBI-351). secrets is what this request sets from them,
	// for the apply record. It holds no value. Neither may an error, or a
	// result ApplyResourceChange returns.
	CheckApply(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage) (secrets map[string]core.SecretUse, err error)
}

// ApplierPool supplies an Applier for a given provider (source, version)
// pair, launching it lazily on first request and reusing it for every
// subsequent request with the identical pair, for the lifetime of one
// `ubx ship` invocation -- ubiquex-knowledge/docs/engine/executor.md's own "Amendment (2026-07-18,
// UBI-43): multi-provider stacks" client pool. This is the one thing
// shipChange's own combined topo-walk needed to become multi-provider
// capable (ubiquex-knowledge/docs/engine/executor.md's own finding, confirmed by reading the
// actual code: the walk itself never changes shape or order, only which
// client answers each step). core/executor never launches a provider
// itself -- the existing provider-import-free boundary Applier already
// establishes, unchanged -- a concrete implementation backed by
// provider.Acquire/provider.Launch lives in cli/, the one place that
// already bridges both packages for Applier itself.
//
// Get also returns config -- ubiquex-knowledge/docs/engine/executor.md's own session-3 addendum
// named this gap explicitly rather than leaving it silently unsolved: a
// single global providerConfig threaded through every node regardless of
// provider is correct only for a single-provider stack (AWS's own region
// config is never going to be the right thing to hand a Helm/Kubernetes
// provider's own Configure call). Each pool entry now carries its own
// resolved config alongside its own Applier -- shipChange's own per-node
// loop reads both together, the same single pool.Get call it already
// makes.
type ApplierPool interface {
	// Get returns the Applier for source@version and its own resolved
	// provider_config (ubiquex-knowledge/records/retired/architecture.md §Multi-provider stacks' own
	// per-provider configuration -- session 4's amendment). An error here
	// means the provider could not be launched at all (bad credentials, an
	// unreachable registry, a crashed handshake) -- shipChange classifies
	// this as a per-node terminal failure for every node needing that
	// specific provider, never a whole-walk abort (ubiquex-knowledge/docs/engine/executor.md's own
	// "Provider launch failure mid-walk" section,
	// ubiquex-knowledge/records/multi-provider-adversarial.md row 4).
	Get(ctx context.Context, source, version string) (Applier, json.RawMessage, error)
}

// SingleApplierPool wraps one already-launched Applier and its own fixed
// config into the trivial, always-succeeds ApplierPool a single-provider
// stack needs -- exactly today's `--provider`/`--source`/`--provider-config`
// CLI flow (ubiquex-knowledge/docs/engine/resolver.md's own staged retirement plan: single-provider
// stays fully functional, unchanged, once real `providers` config wiring
// lands). Get ignores its own source/version arguments entirely and always
// returns (app, config) -- there is only one provider in this pool, so
// there is nothing to route between.
func SingleApplierPool(app Applier, config json.RawMessage) ApplierPool {
	return singleApplierPool{app: app, config: config}
}

// declaredBy is the declared argument of core.Ledger.VerifyPlan for pool:
// what pool itself says if it has a Declares method, as the CLI's pool of a
// stack's declared providers does. The one provider of a SingleApplierPool
// is source. Any other pool cannot say, so nothing is assumed to be gone.
func declaredBy(pool ApplierPool, source string) func(string) bool {
	switch p := pool.(type) {
	case interface{ Declares(source string) bool }:
		return p.Declares
	case singleApplierPool:
		return func(s string) bool { return s == source }
	}
	return nil
}

type singleApplierPool struct {
	app    Applier
	config json.RawMessage
}

func (p singleApplierPool) Get(context.Context, string, string) (Applier, json.RawMessage, error) {
	return p.app, p.config, nil
}

// TerminalError wraps a provider error that must not be retried within a
// single ship invocation -- ubiquex-knowledge/docs/engine/executor.md's "terminal" classification: a
// real, structured diagnostic (e.g. Severity ERROR) from
// ApplyResourceChange, as opposed to a transient or ambiguous failure. A
// concrete Applier wiring a real provider.Client (next slice) constructs
// this from an ERROR-severity Diagnostic; this package's own hermetic fake
// provider constructs it directly to simulate
// ubiquex-knowledge/records/executor-adversarial.md's row 6b.
type TerminalError struct{ Err error }

func (e *TerminalError) Error() string { return e.Err.Error() }
func (e *TerminalError) Unwrap() error { return e.Err }

// NotSentError is an ApplyResourceChange error from before the provider was
// asked for anything, so the change was not made (UBI-350). An Applier may
// return it only when that is certain: it is recorded as failed, a failed
// create is created again, and if the first one did go through there are
// then two. Any error from the call itself is something else.
type NotSentError struct{ Err error }

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

func notSent(err error) bool {
	var e *NotSentError
	return errors.As(err, &e)
}

// applyErrorClassification classifies an error returned by
// Applier.ApplyResourceChange for the RECORD. It decides whether the
// attempt is worth repeating, and deliberately says nothing about whether
// the attempt had an effect (UBI-269).
//
// Those were one decision until this change, and conflating them turned a
// real, created SQS queue into a resource the ledger had never heard of.
// The provider created the queue, failed to serialize its own response,
// and returned an ERROR diagnostic. ubx read the diagnostic as proof
// nothing had happened and recorded a definite failure, so a re-ship would
// have created a second queue.
//
// A diagnostic answers "did the operation complete". It does not answer
// "does the resource exist". The taxonomy in ubiquex-knowledge/docs/engine/executor.md called a
// diagnostic "the provider itself said no" and ended the attempt at
// `failed` immediately, but the only justification it ever offered was
// about RETRY futility: a provider that has already said "this attribute
// is invalid" will not change its answer on an immediate retry with the
// same input. That reasoning is sound, and it is entirely about repeating
// the call. The claim about reality rode in alongside it, unargued,
// because ResourceFailed happened to mean both things.
//
// So the classification stays, and it keeps its real job: a terminal error
// is not retried within this ship invocation. What changes is that callers
// no longer treat it as a definite negative. Every one of them now records
// ResourceUnknownPostTimeout and asks reality, exactly as they already did
// for an ambiguous RPC. Reconciliation reads, it never re-applies, so
// routing a terminal error through it does not resurrect the retry this
// classification exists to prevent.
//
// Deliberately NOT attempted: deciding from the diagnostic itself whether
// a particular one is a safe definite negative. Some genuinely are (a
// validation rejection raised before the provider issued any remote call
// truly did nothing), but nothing in the wire shape distinguishes them --
// severity, summary, detail and attribute path are all provider-authored
// text, and pattern-matching provider prose is the wrong mechanism for
// deciding whether a real cloud resource exists. The costs are asymmetric:
// being wrongly unsure costs one read-back, and being wrongly sure costs a
// duplicate resource or a silent orphan.
//
// The genuinely knowable version of that distinction is structural and
// lives one layer up, in provider/provider.go: a failure to ENCODE the
// request never reached the provider and is a real definite negative,
// while everything from the gRPC call onward is not. Those encode sites
// return a NotSentError, which never gets as far as an unknown result.
func applyErrorClassification(err error) core.ErrorClassification {
	var terminal *TerminalError
	if errors.As(err, &terminal) {
		return core.ErrorTerminal
	}
	return core.ErrorRetryable
}

var (
	// ErrUnsupportedKind means Ship was asked to execute a proposal kind
	// other than drift_revert or change -- v1's only two shippable kinds
	// (ubiquex-knowledge/docs/engine/executor.md -- Scope, extended by the UBI-27 amendment).
	ErrUnsupportedKind = errors.New("ship: only drift_revert or change proposals can be shipped")

	// ErrNotAccepted means Ship was asked to execute a proposal that was
	// never accepted (no Acceptance recorded).
	ErrNotAccepted = errors.New("ship: proposal has not been accepted")

	// ErrAlreadyApplied means every resource in the proposal already
	// reached "applied" in a prior attempt -- the idempotency contract's
	// simplest case (ubiquex-knowledge/docs/engine/executor.md): Ship is a genuine no-op, and writes
	// no new apply record at all.
	ErrAlreadyApplied = errors.New("ship: proposal is already fully applied")

	// ErrDependencyCycle means a change proposal's own delta.creates/
	// .modifies depends_on edges form a cycle -- should already be
	// unreachable by the time a proposal is accepted (core/resolver's own
	// topoSort would have refused to resolve it), so this is ship.go's own
	// defense against a corrupt or hand-tampered proposal file, never a
	// real resolver output. Never silently broken or arbitrarily ordered.
	ErrDependencyCycle = errors.New("ship: circular dependency between resources in this proposal")

	// ErrDependencyNotApplied means a $computed marker names a dependency
	// address that hasn't reached applied yet -- should already be
	// unreachable given ship's own "never attempt a resource ahead of its
	// depends_on" precondition; a real occurrence means the resolved
	// config's own $computed targets don't match its depends_on edges (a
	// resolver bug or a tampered proposal), not something to guess past.
	ErrDependencyNotApplied = errors.New("ship: a $computed marker's dependency has not applied")

	// ErrDanglingDependency means a delta entry's own depends_on names an
	// address this proposal carries no entry for. Reached as a nil map
	// lookup dereferenced inside a topological sort before this existed,
	// which is the wrong failure for it whatever the cause: a panic names
	// a line in the sort and tells a reader nothing about which resource
	// or which dependency.
	ErrDanglingDependency = errors.New("ship: a dependency names an address this proposal does not carry")

	// ErrMalformedComputedMarker means a $computed marker's "from" pointer
	// isn't a well-formed "<stack>.<type>.<name>.<path>" address.
	ErrMalformedComputedMarker = errors.New("ship: malformed $computed marker")

	// ErrDependencyOutputMissing means a $computed marker's "from" path
	// doesn't exist anywhere in the dependency's own real applied result --
	// the schema promised it, but the provider's actual response doesn't
	// have it.
	ErrDependencyOutputMissing = errors.New("ship: dependency's applied output has no value at the referenced path")
)

// Retry/reconciliation budgets -- package vars, not constants, so tests can
// shrink them (same convention as core's lockWaitTimeout/lockRetryInterval).
var (
	// maxReconcileAttempts/reconcileRetryInterval are create/modify's own
	// reconcileLoop budget, unchanged -- a different problem from destroy's
	// own (below): a modify/create reconciles against a specific attribute
	// value, not presence itself, and this session's own live finding
	// (UBI-44/UBI-42) was specifically about destroy's absence-confirmation
	// lag, never measured or claimed here.
	maxReconcileAttempts   = 5
	reconcileRetryInterval = 20 * time.Millisecond

	// eventualConsistencyBackoffSchedule replaces a single fixed interval
	// for reconcile-by-query against a real cloud provider's own
	// asynchronous propagation lag -- originally destroy's own post-
	// destroy read-back (UBI-42, co-scoped with UBI-44's own universal
	// verification, below: SQS's own documented ~60-second deletion-
	// visibility lag, confirmed live, UBI-30's finale), and, since UBI-92,
	// also a dependent CREATE call that fails referencing a same-batch
	// dependency that just shipped (AWS IAM's own well-documented
	// eventual-consistency lag: CreateRole can return success before the
	// role is visible to a subsequent AttachRolePolicy call, found live,
	// UBI-92 -- symmetric to destroy's own "success doesn't mean
	// immediately observable" lesson, just on the create/read-visibility
	// side instead of the delete/absence side). One shared schedule for
	// both, deliberately -- the SAME real-world propagation-lag problem,
	// just observed from two different call shapes, not two independent
	// budgets to keep in sync by hand. A backoff schedule keeps the common
	// case (a synchronously-consistent provider -- confirmed live for GCP
	// Pub/Sub, UBI-44) resolving on the very first attempt, at essentially
	// zero added cost, while still reaching a real cloud's own slow tail:
	// ten steps summing to ~63.75s, comfortably past AWS's own ~60-second
	// figure.
	eventualConsistencyBackoffSchedule = []time.Duration{
		50 * time.Millisecond,
		200 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		5 * time.Second,
		10 * time.Second,
		15 * time.Second,
		15 * time.Second,
		15 * time.Second,
	}
	maxApplyAttemptsPerResource = 3
)

// noProgressBailoutThreshold (UBI-93) bounds how long
// retryCreateOnDependencyNotVisible keeps paying eventualConsistencyBackoffSchedule's
// own escalating waits against an IDENTICAL not-found diagnostic before
// concluding this isn't propagation lag at all. Real AWS IAM propagation
// lag resolves in low single-digit seconds (eventualConsistencyBackoffSchedule's
// own ~64s total is a safety margin for the slow tail, not the common
// case). A live repro (UBI-93, playground-15) ground out the FULL budget
// (~64s, all 10 attempts) against a role that had genuinely never been
// created under the identity this create referenced -- confirmed via
// CloudTrail: CreateRole succeeded, but under a provider-auto-generated
// name, because the referencing resource's own ubx_required value was a
// literal string that never matched it (ubiquex-knowledge/docs/engine/executor.md's UBI-93
// amendment has the full mechanism). No amount of waiting fixes a
// permanent identity mismatch, so past this threshold, with zero
// attempts having done anything but repeat the same failure, ubx stops
// spending the user's time and reports an honest "this does not appear
// to exist" instead. A package var, not a constant, so tests can shrink
// it the same way eventualConsistencyBackoffSchedule already is.
var noProgressBailoutThreshold = 10 * time.Second

// debugDelayAfterInFlight/debugDelayAfterApplySuccess, when non-zero, sleep
// for that long at two distinct points bracketing the one risky call this
// whole package exists to make safe: immediately after in_flight is
// durably persisted but before ApplyResourceChange is ever called (row 4,
// ubiquex-knowledge/records/executor-adversarial.md -- "never landed"), and immediately after
// ApplyResourceChange returns successfully but before the applied
// transition/result are persisted (row 5 -- "already landed"). These are
// deliberate verification seams, not production knobs -- same convention
// as this codebase's other UBX_*-prefixed test-only env vars
// (FAKEPROVIDER_MODE, UBX_CONFORMANCE_LIVE, UBX_GITHUB_API_BASE_URL): they
// make a real `kill -9` at either exact point reproducible on demand
// (UBI-26's live adversarial verification) rather than a matter of chance
// timing against a real network call. Both are zero (no delay -- the only
// behavior anyone running `ubx ship` for real ever sees) unless
// UBX_SHIP_DEBUG_DELAY_AFTER_INFLIGHT/UBX_SHIP_DEBUG_DELAY_AFTER_APPLY_SUCCESS
// is explicitly set to a parseable Go duration (e.g. "3s").
var (
	debugDelayAfterInFlight     = parseDebugDelay("UBX_SHIP_DEBUG_DELAY_AFTER_INFLIGHT")
	debugDelayAfterApplySuccess = parseDebugDelay("UBX_SHIP_DEBUG_DELAY_AFTER_APPLY_SUCCESS")

	// debugDelayBetweenChangeResources (UBI-27) sleeps once a node's own
	// real work is fully durably persisted (applied, failed, or blocked),
	// before that node's own completion is reported back to shipChange's
	// scheduler (UBI-67) -- a reliable, reproducible window for a real
	// `kill -9` to land exactly "after one resource applies for real, before
	// its own completion unblocks anything depending on it." Pre-UBI-67 this
	// meant "between one resource and the next" under a single serial walk;
	// under real concurrency there is no longer one single "next resource,"
	// but the seam's own purpose (a reproducible kill point right after one
	// node's own durable persistence) is unchanged. UBX_SHIP_DEBUG_DELAY_BETWEEN_RESOURCES,
	// same convention (zero/unset -- no delay -- in every real `ubx ship`).
	debugDelayBetweenChangeResources = parseDebugDelay("UBX_SHIP_DEBUG_DELAY_BETWEEN_RESOURCES")
)

// traceShipCreateConfig (UBI-123) writes planned (shipCreate's own
// already-decoded, substituted, and re-marshaled plannedState bytes) to
// stderr when UBX_SHIP_DEBUG_TRACE_CONFIG is set -- exactly what's about
// to be handed to ApplyResourceChange, after config-decode/
// substituteComputed/re-marshal but before the RPC boundary, tagged with
// the resource's own address. Same "zero in every real ubx ship, an
// explicit env var away for a real repro" convention as
// debugDelayAfterInFlight above -- a real, live-reported bug (a numeric
// config value allegedly shipping to real AWS with a different value than
// the resolved proposal recorded) needed a way to see EXACTLY what
// shipCreate is actually about to send, not what an earlier pipeline
// stage claims. Reads the env var fresh on every call, deliberately NOT
// cached in a package var the way debugDelayAfterInFlight/
// debugDelayAfterApplySuccess are: those are only ever exercised by a real
// `ubx` subprocess (killed mid-flight, UBI-26's own adversarial harness),
// started fresh with the env var already set; this one also needs to work
// from an in-process test (cli's own runUbx, which sets env vars via
// t.Setenv on an already-running test binary, after core/executor's
// package-level vars already finished initializing) -- see UBI-123's own
// investigation for why this distinction mattered (it turned out the
// value survives this encode path unchanged, confirmed with this exact
// trace point).
func traceShipCreateConfig(addr core.Address, planned json.RawMessage) {
	if os.Getenv("UBX_SHIP_DEBUG_TRACE_CONFIG") == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "ubx ship trace: %s: plannedState immediately before ApplyResourceChange: %s\n", addr, planned)
}

// maxParallelShipNodes bounds how many delta.creates/.modifies/.destroys
// nodes shipChange's own scheduler (UBI-67) runs concurrently -- never
// unbounded, since a real provider's own rate limits are real (this
// codebase already has a live-verified precedent for respecting a
// provider's own pace: eventualConsistencyBackoffSchedule's own escalating
// waits, UBI-42/44). A package var, not a constant, so tests can shrink
// it; overridable via UBX_SHIP_MAX_PARALLEL for a real run. Default (10)
// mirrors Terraform's own long-standing `-parallelism=10` default --
// ubiquex-knowledge/docs/engine/executor.md's own UBI-67 session 1 sketch named this as a
// defensible anchor, not independently re-derived here. A first-class
// `ubx ship --max-parallel` CLI flag is a small, explicitly named
// follow-up, not built this session -- the env var is a real, working
// knob in the meantime, the same seam class as every other UBX_*
// override in this file.
var maxParallelShipNodes = maxParallelFromEnv()

func maxParallelFromEnv() int {
	if v := os.Getenv("UBX_SHIP_MAX_PARALLEL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 10
}

func parseDebugDelay(envVar string) time.Duration {
	d, _ := time.ParseDuration(os.Getenv(envVar))
	return d
}

// Ship executes an accepted proposal -- drift_revert's delta.modifies, or
// (UBI-27, extended UBI-30) a change proposal's delta.creates,
// delta.modifies, and delta.destroys together -- dispatching to the
// shape-appropriate implementation. See ubiquex-knowledge/docs/engine/executor.md for the full
// state machine both share.
//
// pool is ubiquex-knowledge/docs/engine/executor.md's own "Amendment (2026-07-18, UBI-43):
// multi-provider stacks" client pool -- a change proposal's own combined
// walk (shipChange) routes each node to its own recorded provider (and
// that provider's own config, session 4's own amendment) via pool.Get;
// a drift_revert is single-provider by construction (it predates this
// whole concept, and core/scan.go never records a provider on its own
// Modification entries), so shipDriftRevert keeps taking one plain
// Applier and its own config, resolved from pool here, once, exactly as
// SingleApplierPool's own callers already expect. providerConfig no
// longer exists as a Ship-level parameter -- it comes exclusively from
// the pool now, per provider, never a single value assumed correct for
// every node.
//
// One apply of a stack runs at a time. Ship takes the stack's apply lock
// before it checks anything, or uses the one l holds already
// (core.Ledger.LockApply), and returns core.ErrApplyRunning if another apply
// has it (UBI-353).
//
// It refuses a change with a create whose result is unknown
// (core.UnknownCreates), because running it again would make a second
// resource if the first create went through, and nothing can look that up.
// CreateAgain says that a person has.
//
// It reads the declared secrets that the change sets something from, once,
// before anything is applied or recorded, and applies nothing if one is missing
// (ReadSecrets).
func Ship(ctx context.Context, l *core.Ledger, pool ApplierPool, providerSource string, p *core.Proposal, opts ...ShipOption) (*core.ApplyRecord, error) {
	switch p.Kind {
	case core.KindDriftRevert, core.KindChange:
	default:
		return nil, fmt.Errorf("%w: got %s", ErrUnsupportedKind, p.Kind)
	}
	var o shipOptions
	for _, opt := range opts {
		opt(&o)
	}
	l, release, err := l.LockApply()
	if err != nil {
		return nil, fmt.Errorf("ship: nothing was applied: %w", err)
	}
	defer release()
	tier, err := checkExecutable(l, p)
	if err != nil {
		return nil, err
	}
	if err := l.VerifyPlan(p, declaredBy(pool, providerSource)); err != nil {
		return nil, fmt.Errorf("ship: nothing was applied: %w", err)
	}
	if err := o.checkUnknownCreates(l, p); err != nil {
		return nil, fmt.Errorf("ship: nothing was applied: %w", err)
	}
	// With the provider's schema at hand the ledger can turn out to hold a
	// value in clear, which a plan made by an older ubx repeats. Such a plan
	// no longer says what the ledger does.
	if learned, err := learnSensitive(ctx, l, pool, providerSource, p); err != nil {
		return nil, fmt.Errorf("ship: nothing was applied: %w", err)
	} else if learned {
		if err := l.VerifyPlan(p, declaredBy(pool, providerSource)); err != nil {
			return nil, fmt.Errorf("ship: nothing was applied: %w", err)
		}
	}
	p = p.InFiles() // what was approved, with a value it has in clear
	if err := o.checkSecrets(l, p); err != nil {
		return nil, fmt.Errorf("ship: nothing was applied: %w", err)
	}
	switch p.Kind {
	case core.KindDriftRevert:
		app, providerConfig, err := pool.Get(ctx, providerSource, "")
		if err != nil {
			return nil, fmt.Errorf("ship: %w", err)
		}
		return shipDriftRevert(ctx, l, app, providerSource, providerConfig, p, tier, o.readSecrets)
	case core.KindChange:
		return shipChange(ctx, l, pool, providerSource, p, tier, o.readSecrets)
	default:
		return nil, fmt.Errorf("%w: got %s", ErrUnsupportedKind, p.Kind)
	}
}

// learnSensitive tells l what is sensitive in the resources p changes or
// destroys, and reports whether l now hides more than before. A provider that
// can't be started is left for the resources that need it to report.
func learnSensitive(ctx context.Context, l *core.Ledger, pool ApplierPool, providerSource string, p *core.Proposal) (learned bool, err error) {
	before, err := l.RecordedInClear()
	if err != nil {
		return false, err
	}
	byType := map[string][]string{}
	learn := func(addr core.Address, ref *core.ProviderRef) {
		if byType[addr.Type] != nil {
			return
		}
		source, version := (&changeNode{provider: ref}).providerOr(providerSource)
		app, _, err := pool.Get(ctx, source, version)
		if err != nil {
			return
		}
		sp, ok := app.(core.SensitivePlacer)
		if !ok {
			return
		}
		if _, schemas, err := app.Schema(ctx); err == nil {
			byType[addr.Type], _ = sp.SensitivePlaces(schemas[addr.Type], addr.Type)
		}
	}
	for _, m := range p.Delta.Modifies {
		learn(m.Target, m.Provider)
	}
	for _, d := range p.Delta.Destroys {
		learn(d.Address, d.Provider)
	}
	if err := l.LearnSensitive(byType); err != nil {
		return false, err
	}
	after, err := l.RecordedInClear()
	return len(after) > len(before), err
}

// ErrCreateResultUnknown refuses a change that would repeat a create which
// may have gone through.
var ErrCreateResultUnknown = errors.New("may exist already: an earlier attempt asked for it to be created, and nobody knows whether that went through")

// ShipOption is one of Ship's options.
type ShipOption func(*shipOptions)

type shipOptions struct {
	createAgain []core.Address
	readSecrets func(names []string) error
}

// ReadSecrets gives Ship the function that reads the declared secrets with
// these names for the pool's Appliers, which put the values into what they
// send. Ship holds no value itself. It calls read once, before anything is
// applied, with every name that the resources it has yet to apply are set
// from. If that returns an error, nothing is applied. It calls read again for
// a modify that has to send a secret it does not change (sendAgain), and an
// error then stops that modify alone. Several can run at a time. Without this
// option a change that refers to a secret is refused.
func ReadSecrets(read func(names []string) error) ShipOption {
	return func(o *shipOptions) { o.readSecrets = read }
}

func (o *shipOptions) checkSecrets(l *core.Ledger, p *core.Proposal) error {
	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		return err
	}
	needed, err := core.SecretsOf(p, func(addr core.Address) bool {
		return allAddressesApplied(attempts, []core.Address{addr})
	})
	if err != nil {
		return err
	}
	var names []string
	for _, of := range needed {
		names = append(names, of...)
	}
	if len(names) == 0 {
		return nil
	}
	if o.readSecrets == nil {
		return errors.New("the change needs a declared secret, and nothing here can read one")
	}
	slices.Sort(names)
	return o.readSecrets(slices.Compact(names))
}

// CreateAgain lets Ship create resources whose earlier create has an unknown
// result. Pass it only what a person has looked for at the provider and not
// found.
func CreateAgain(addrs ...core.Address) ShipOption {
	return func(o *shipOptions) { o.createAgain = append(o.createAgain, addrs...) }
}

func (o *shipOptions) checkUnknownCreates(l *core.Ledger, p *core.Proposal) error {
	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		return err
	}
	for _, addr := range core.UnknownCreates(p, attempts) {
		if !slices.Contains(o.createAgain, addr) {
			return fmt.Errorf("%s %w", addr, ErrCreateResultUnknown)
		}
	}
	return nil
}

// checkExecutable is ADR 0009's gate, run before any provider is reached
// or any apply record is written (core.Ledger.ReadForExecution). It checks
// the proposal as the ledger holds it, not as the caller passed it, and
// requires the caller's copy to hash to the same id, so what executes is
// exactly what the ledger holds and was approved. It returns the
// acceptance tier for the apply record.
func checkExecutable(l *core.Ledger, p *core.Proposal) (string, error) {
	if p.Acceptance == nil {
		return "", ErrNotAccepted
	}
	stored, tier, err := l.ReadForExecution(p.ID)
	if errors.Is(err, core.ErrProposalNotFound) {
		return "", ErrNotAccepted
	}
	if err != nil {
		return "", fmt.Errorf("ship: nothing was applied: %w", err)
	}
	if h, herr := core.Hash(p); herr != nil || h != stored.ID {
		return "", fmt.Errorf("ship: nothing was applied: %w: proposal %s as passed to ship does not match the ledger's copy, so it is not what was approved", core.ErrLedgerEntryAltered, p.ID)
	}
	return tier, nil
}

// shipDriftRevert executes an accepted drift_revert proposal's
// delta.modifies, one resource at a time in canonical (stack, type, name)
// order (ubiquex-knowledge/docs/engine/executor.md -- "Serial execution in delta order"), producing
// and sealing exactly one new core.ApplyRecord, chained to this proposal's
// own prior attempts (if any). This is Ship's own pre-UBI-27 body, renamed
// but otherwise unchanged -- see ubiquex-knowledge/docs/engine/executor.md for the full state
// machine this implements.
func shipDriftRevert(ctx context.Context, l *core.Ledger, app Applier, providerSource string, providerConfig json.RawMessage, p *core.Proposal, tier string, readSecrets func([]string) error) (*core.ApplyRecord, error) {
	if p.Acceptance == nil {
		return nil, ErrNotAccepted
	}

	modifies := sortedModifies(p.Delta.Modifies)

	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}

	if allAlreadyApplied(attempts, modifies) {
		return nil, ErrAlreadyApplied
	}

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	rec.AcceptanceTier = tier
	if err := l.SaveApplyProgress(rec); err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}

	startedAt := nowRFC3339()
	halted := false

	// drift_revert stays fully serial (out of UBI-67's scope, one
	// resource at a time, ubiquex-knowledge/docs/engine/executor.md's "Serial execution in delta
	// order") -- rcd is constructed anyway so this loop shares the exact
	// same recorder/reconcileLoop machinery shipChange's own concurrent
	// walk uses, rather than a second, lock-free copy of the identical
	// operations existing alongside it. An uncontended mutex here costs
	// nothing observable.
	rcd := newRecorder(l, rec, nil, readSecrets)

	for _, m := range modifies {
		ra := &core.ResourceApply{Address: m.Target}
		rec.Resources = append(rec.Resources, ra)
		hist := foldResourceHistory(attempts, m.Target)

		if hist.hasState && hist.lastState == core.ResourceApplied {
			rcd.transition(ctx, ra, core.ResourceApplied, "already applied in a prior attempt")
			rcd.tally(core.ResourceApplied)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		if halted {
			rcd.transition(ctx, ra, core.ResourcePending, "")
			if err := rcd.stopped(ctx, ra, hist, "a prior resource in this attempt failed freshness verification -- refusing remaining resources rather than proceeding past it", core.ErrorTerminal); err != nil {
				return nil, err
			}
			continue
		}

		// ubiquex-knowledge/docs/engine/executor.md -- "Redacted after values are declined, not
		// applied": the ledger holds a salted hash, not the real secret
		// material, so ubx can never construct a live apply from it. This
		// is checked before any read/freshness/apply work at all, and
		// declines the whole resource (never a partial apply of just the
		// non-redacted paths) -- ApplyResourceChange is a single whole-state
		// operation, not an independent per-attribute one.
		if paths := redactedAfterPaths(m); len(paths) > 0 {
			rcd.transition(ctx, ra, core.ResourcePending, "")
			if err := rcd.stopped(ctx, ra, hist, fmt.Sprintf(
				"declined: after value(s) at %s are redacted -- the ledger holds a salted hash, not the real secret material, and ubx will never construct a live apply from it; use `ubx revert-plan` for this resource's manual reconciliation steps instead",
				strings.Join(paths, ", ")), core.ErrorTerminal); err != nil {
				return nil, err
			}
			continue
		}

		lookup, haveLookup := lookupFor(p, m.Target)

		// Reconcile first if the last thing we know about this resource is
		// unresolved (in_flight/unknown_post_timeout/still_unknown from a
		// prior, possibly-crashed attempt) -- ubiquex-knowledge/docs/engine/executor.md's idempotency
		// contract: never a blind re-apply on top of an unresolved unknown.
		if hist.unresolved() {
			rcd.transition(ctx, ra, core.ResourcePending, "")
			if !haveLookup {
				if err := rcd.stopped(ctx, ra, hist, "no resolution.inputs lookup key recorded for this resource", core.ErrorTerminal); err != nil {
					return nil, err
				}
				continue
			}
			outcome := reconcileLoop(ctx, app, m.Target, lookup, m, nil, providerSource, providerConfig, rcd, ra, true)
			rcd.tally(outcome)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		rcd.transition(ctx, ra, core.ResourcePending, "")

		if hist.attemptsInFlight >= maxApplyAttemptsPerResource {
			rcd.recordErr(ctx, ra, fmt.Sprintf("retry budget exhausted after %d attempt(s)", hist.attemptsInFlight), core.ErrorTerminal)
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		if err := core.VerifyFreshness(ctx, app, l, m.Target, providerSource, providerConfig, p); err != nil {
			if errors.Is(err, core.ErrStaleObservation) {
				rcd.recordErr(ctx, ra, err.Error(), core.ErrorTerminal)
				halted = true
			} else {
				rcd.recordErr(ctx, ra, err.Error(), core.ErrorRetryable)
			}
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		if !haveLookup {
			rcd.recordErr(ctx, ra, "no resolution.inputs lookup key recorded for this resource", core.ErrorTerminal)
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		read, observed, err := readPrior(ctx, app, rcd.l, m.Target, providerSource, providerConfig, lookup)
		if err != nil {
			rcd.recordErr(ctx, ra, fmt.Sprintf("read prior state: %v", err), core.ErrorRetryable)
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}
		observed, again, err := rcd.sendAgain(p, m, read, observed)
		if err != nil {
			if err := rcd.cannotSendAgain(ctx, ra, hist, err); err != nil {
				return nil, err
			}
			continue
		}
		planned, err := core.ApplyAfter(observed, m)
		if err != nil {
			rcd.recordErr(ctx, ra, fmt.Sprintf("construct planned state: %v", err), core.ErrorTerminal)
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}
		_, resourceSchemas, err := app.Schema(ctx)
		if err != nil {
			rcd.recordErr(ctx, ra, fmt.Sprintf("fetch schema: %v", err), core.ErrorRetryable)
			rcd.tally(core.ResourceFailed)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		uses, err := app.CheckApply(ctx, resourceSchemas[m.Target.Type], m.Target.Type, observed, planned)
		if err != nil {
			if err := rcd.neverSent(ctx, ra, hist, err); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := rcd.checkAgain(ra, p, again, uses); err != nil {
			if err := rcd.cannotSendAgain(ctx, ra, hist, err); err != nil {
				return nil, err
			}
			continue
		}

		// THE invariant (ubiquex-knowledge/docs/engine/executor.md): in_flight is durably persisted
		// before the risky ApplyResourceChange call, never after.
		rcd.transition(ctx, ra, core.ResourceInFlight, "")
		if err := rcd.persist(); err != nil {
			return nil, fmt.Errorf("persist in_flight: %w", err)
		}
		if debugDelayAfterInFlight > 0 {
			time.Sleep(debugDelayAfterInFlight)
		}

		result, _, applyErr := app.ApplyResourceChange(ctx, resourceSchemas[m.Target.Type], m.Target.Type, observed, planned, nil)

		if applyErr == nil {
			if debugDelayAfterApplySuccess > 0 {
				time.Sleep(debugDelayAfterApplySuccess)
			}
			rcd.mutate(ra, func(ra *core.ResourceApply) { ra.ProviderResult = result })
			rcd.transition(ctx, ra, core.ResourceApplied, "")
			rcd.tally(core.ResourceApplied)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
			continue
		}

		if notSent(applyErr) {
			if err := rcd.neverSent(ctx, ra, hist, applyErr); err != nil {
				return nil, err
			}
			continue
		}

		// Any other failed apply, whether the provider answered with a structured
		// diagnostic or the RPC never resolved at all, leaves reality
		// unknown: ubiquex-knowledge/docs/engine/executor.md's ResourceUnknownPostTimeout, reality
		// is asked, not assumed. The classification still distinguishes the
		// two in the record, and still means "do not retry this within the
		// invocation" for a terminal one -- see applyErrorClassification
		// for why that is no longer the same statement as "it did not
		// happen" (UBI-269).
		rcd.recordErr(ctx, ra, applyErr.Error(), applyErrorClassification(applyErr))
		rcd.transition(ctx, ra, core.ResourceUnknownPostTimeout, "")
		if err := rcd.persist(); err != nil {
			return nil, err
		}
		outcome := reconcileLoop(ctx, app, m.Target, lookup, m, nil, providerSource, providerConfig, rcd, ra, false)
		rcd.tally(outcome)
		if err := rcd.persist(); err != nil {
			return nil, err
		}
	}

	resourcesApplied, resourcesFailed, resourcesStillUnknown := rcd.counts()
	return sealOutcome(l, rec, startedAt, resourcesApplied, resourcesFailed, resourcesStillUnknown, halted)
}

// readPrior reads addr before a change to it, and returns the read and the
// state to send the provider as the prior one. Where the provider gave no
// value for a sensitive attribute, prior has null, as the provider answered.
// For a modify, sendAgain fills that in.
func readPrior(ctx context.Context, app Applier, l *core.Ledger, addr core.Address, providerSource string, providerConfig, lookup json.RawMessage) (read *core.Observation, prior json.RawMessage, err error) {
	if read, err = core.ReadAndFingerprint(ctx, app, l, addr, providerSource, providerConfig, lookup); err != nil {
		return nil, nil, err
	}
	prior, err = read.Sendable()
	return read, prior, err
}

// sealOutcome computes a completed ship loop's overall outcome (applied |
// partially_applied | failed) and seals rec -- the shared tail both
// shipDriftRevert and shipChange use, so the outcome-classification rule
// itself can never drift between the two shippable kinds.
func sealOutcome(l *core.Ledger, rec *core.ApplyRecord, startedAt string, resourcesApplied, resourcesFailed, resourcesStillUnknown int64, halted bool) (*core.ApplyRecord, error) {
	outcome := "applied"
	switch {
	case resourcesApplied == 0 && (resourcesFailed > 0 || resourcesStillUnknown > 0):
		outcome = "failed"
	case resourcesFailed > 0 || resourcesStillUnknown > 0 || halted:
		outcome = "partially_applied"
	}

	sealed, err := l.SealApply(rec, core.ApplySummary{
		Outcome:               outcome,
		StartedAt:             startedAt,
		FinishedAt:            nowRFC3339(),
		ResourcesApplied:      resourcesApplied,
		ResourcesFailed:       resourcesFailed,
		ResourcesStillUnknown: resourcesStillUnknown,
	})
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	return sealed, nil
}

// reconcileLoop repeatedly reads addr's live state (reconcile-by-query,
// ubiquex-knowledge/docs/engine/executor.md) and compares it against mod's before/after dot-paths,
// up to maxReconcileAttempts times: a match against every "after" value
// means the change landed (applied); a match against every "before" value
// means it never did (failed); anything else is inconclusive, retried
// after reconcileRetryInterval. Exhausting the budget without a conclusive
// answer resolves still_unknown. Every attempt -- conclusive or not -- is
// appended to ra.Reconciliation; the final transition is always recorded
// before returning.
//
// later says that the change was asked for by an earlier attempt. If what is
// there now is neither the old value nor the new one, reading it again in yet
// another attempt will hardly settle it, and the change would never finish.
// It ends as failed, with OutcomeNeither, for a person to look at (UBI-353).
//
// secrets is what the change sent from declared secrets. mod has their
// references, and a read has fingerprints, so it is the fingerprints of what
// was sent that are compared (core.AsSent). A provider that gives no value
// back for such an attribute can't confirm that part. If nothing else
// changed, a later attempt ends as failed too, with OutcomeNotShown. The same
// goes for any attribute that a read only repeats as it was sent
// (core.ReadBack).
func reconcileLoop(ctx context.Context, app Applier, addr core.Address, lookup json.RawMessage, mod core.Modification, secrets map[string]core.SecretUse, providerSource string, providerConfig json.RawMessage, rcd *recorder, ra *core.ResourceApply, later bool) core.ResourceState {
	for attempt := 0; attempt < maxReconcileAttempts; attempt++ {
		emitProgress(ctx, ProgressEvent{
			Address: addr.String(), Kind: "reconcile_attempt",
			Attempt: attempt + 1, Total: maxReconcileAttempts,
			Detail: "verifying via read-back",
		})
		observed, echoed, err := core.ReadBack(ctx, app, rcd.l, addr, providerSource, providerConfig, lookup, mod)
		at := nowRFC3339()
		if err != nil {
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: "inconclusive", Detail: err.Error()})
			})
			time.Sleep(reconcileRetryInterval)
			continue
		}

		mod, unseen, err := core.AsSent(mod.WithoutPaths(echoed), secrets, observed)
		unseen = append(unseen, echoed...)
		sort.Strings(unseen)
		var verdict string
		if err == nil {
			verdict, err = reconciliationVerdict(observed, mod)
		}
		if err != nil {
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: "inconclusive", Detail: err.Error()})
			})
			time.Sleep(reconcileRetryInterval)
			continue
		}
		detail := ""
		if len(unseen) > 0 {
			detail = "the provider gives no value back for " + nameAttributes(unseen) + ", so this does not say whether that was changed"
		}
		if last := verdict == "inconclusive" && later && attempt == maxReconcileAttempts-1; last && len(mod.Before)+len(mod.After) == 0 {
			verdict = OutcomeNotShown
		} else if last {
			verdict, detail = OutcomeNeither, "neither what it was nor what this change asked for: "+nameAttributes(notAsAsked(observed, mod))
		}
		rcd.mutate(ra, func(ra *core.ResourceApply) {
			ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: verdict, Detail: detail})
		})

		switch verdict {
		case OutcomeNeither:
			rcd.recordErr(ctx, ra, "an earlier attempt asked for this change and never learned the result. The resource is now "+detail+
				". Somebody has to look at it: record what is there now (`ubx scan`, then `ubx accept` on the proposal it writes), and plan the change again if it is still wanted", core.ErrorTerminal)
			rcd.transition(ctx, ra, core.ResourceFailed, "it is neither as it was nor as asked for")
			return core.ResourceFailed
		case OutcomeNotShown:
			rcd.recordErr(ctx, ra, "an earlier attempt asked for this change and never learned the result, and "+detail+
				". Apply the change again: that sends it once more", core.ErrorRetryable)
			rcd.transition(ctx, ra, core.ResourceFailed, "nobody can tell whether it was changed")
			return core.ResourceFailed
		case "applied":
			rcd.transition(ctx, ra, core.ResourceApplied, "confirmed by reconciliation")
			return core.ResourceApplied
		case "failed":
			rcd.transition(ctx, ra, core.ResourceFailed, "confirmed by reconciliation: change never landed")
			return core.ResourceFailed
		}
		time.Sleep(reconcileRetryInterval)
	}
	rcd.transition(ctx, ra, core.ResourceStillUnknown, "reconciliation exhausted its retry budget without a conclusive answer")
	return core.ResourceStillUnknown
}

// notAsAsked names the attributes mod changes that do not have the value it
// asked for in observed.
func notAsAsked(observed json.RawMessage, mod core.Modification) []string {
	var state map[string]interface{}
	_ = json.Unmarshal(observed, &state) // reconciliationVerdict has decoded it
	var out []string
	for path, raw := range mod.After {
		var want interface{}
		if got, ok := dotGet(state, path); json.Unmarshal(raw, &want) != nil || !ok || !reflect.DeepEqual(got, want) {
			out = append(out, path)
		}
	}
	for path := range mod.Before {
		if _, changes := mod.After[path]; changes {
			continue
		}
		if _, present := dotGet(state, path); present {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// reconciliationVerdict compares a freshly observed resource state against
// a Modification's recorded before/after dot-paths: "applied" if every
// "after" path matches, "failed" if every "before" path matches instead,
// "inconclusive" otherwise (ubiquex-knowledge/docs/engine/executor.md's reconcile-by-query rule).
func reconciliationVerdict(observed json.RawMessage, mod core.Modification) (string, error) {
	var state map[string]interface{}
	if err := json.Unmarshal(observed, &state); err != nil {
		return "", fmt.Errorf("decode observed state: %w", err)
	}

	if matchesRestoreTarget(state, mod) {
		return "applied", nil
	}
	if matchesOriginalDrift(state, mod) {
		return "failed", nil
	}
	return "inconclusive", nil
}

// matchesRestoreTarget reports whether state matches the FULL restore
// target a shipped revert should produce -- not just mod.After's own
// dot-paths. Found live (UBI-26 session 4): a
// revert whose only change is removing an attribute added out-of-band has
// an EMPTY After map (nothing to add back, see core.ApplyAfter's own
// Before-only-path-deletion logic) -- the original version of this check
// only ever compared against After, so it could never conclude "applied"
// for a pure-deletion revert, even when reconciliation was reading a live
// state that had, in fact, already been correctly corrected. Fixed to also
// require every Before-only path (something being deleted, not changed) be
// genuinely ABSENT from the observed state.
func matchesRestoreTarget(state map[string]interface{}, mod core.Modification) bool {
	if len(mod.After) == 0 && len(mod.Before) == 0 {
		return false // nothing recorded to check against -- never conclusive
	}
	for path, raw := range mod.After {
		var want interface{}
		if err := json.Unmarshal(raw, &want); err != nil {
			return false
		}
		got, ok := dotGet(state, path)
		if !ok || !reflect.DeepEqual(got, want) {
			return false
		}
	}
	for path := range mod.Before {
		if _, ok := mod.After[path]; ok {
			continue // a genuine value change, already checked above
		}
		if _, present := dotGet(state, path); present {
			return false // should have been deleted by the revert, but isn't
		}
	}
	return true
}

// matchesOriginalDrift reports whether state still matches the ORIGINAL
// drifted values -- the revert never landed at all. The symmetric
// counterpart to matchesRestoreTarget: an After-only path (something the
// revert should have newly added back) must still be absent for this to
// hold, the same "pure addition" case in reverse.
func matchesOriginalDrift(state map[string]interface{}, mod core.Modification) bool {
	if len(mod.Before) == 0 {
		return false
	}
	for path, raw := range mod.Before {
		var want interface{}
		if err := json.Unmarshal(raw, &want); err != nil {
			return false
		}
		got, ok := dotGet(state, path)
		if !ok || !reflect.DeepEqual(got, want) {
			return false
		}
	}
	for path := range mod.After {
		if _, ok := mod.Before[path]; ok {
			continue
		}
		if _, present := dotGet(state, path); present {
			return false
		}
	}
	return true
}

// dotGet reads the value at a dot-notation path from a decoded JSON state
// map -- the read-side mirror of core's own dotSet convention
// (ubiquex-knowledge/docs/engine/schema.md: Modification.Before/After are dot-notation keyed). ok
// is false if any segment of the path is missing or not an object.
func dotGet(m map[string]interface{}, path string) (v interface{}, ok bool) {
	parts := strings.Split(path, ".")
	cur := interface{}(m)
	for _, part := range parts {
		mm, isMap := cur.(map[string]interface{})
		if !isMap {
			return nil, false
		}
		v, ok = mm[part]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return v, true
}

// resourceHistory is what Ship already knows about one resource address
// from every apply attempt recorded so far, sealed or not.
type resourceHistory struct {
	lastState          core.ResourceState
	hasState           bool
	attemptsInFlight   int             // number of historical attempts that actually issued an ApplyResourceChange call for this address
	lastProviderResult json.RawMessage // most recent non-empty ProviderResult ever recorded for this address, across all attempts (UBI-27: a killed-and-restarted ship recovers a dependency's real output from here, not just from what the current invocation itself computed)

	// lastSecrets is what the last call for this address that set anything
	// from a declared secret sent.
	lastSecrets map[string]core.SecretUse

	// lastReconciliationOutcome is the most recent Reconciliation[].Outcome
	// ever recorded for this address, across all attempts (UBI-30,
	// ubiquex-knowledge/docs/engine/executor.md's "shipping destroys" amendment). Only a
	// destroy reads it, to say what a resource found gone by a later
	// attempt shows (goneLater).
	lastReconciliationOutcome string

	// lastApplyClaimedSuccess is whether the provider reported that the
	// last destroy call for this address succeeded (UBI-44), which its
	// unknown_post_timeout transition says in its Detail. An attempt that
	// resumes after a crash needs it to record the right outcome.
	lastApplyClaimedSuccess bool
}

// unresolved reports whether the provider was asked for a change to this
// address and nothing recorded since says what became of it.
func (h resourceHistory) unresolved() bool {
	return h.hasState && needsReconciliation(h.lastState)
}

// foldResourceHistory folds addr's own ProviderResult forward as
// "the most recent non-empty one ever recorded," NOT "whatever the latest
// attempt's own entry says" -- a later attempt that finds this address
// already applied only ever records a pass-through confirmation
// transition (see the "already applied in a prior attempt" branches
// below), with no ProviderResult of its own, so naively preferring the
// latest attempt would silently lose the real value the FIRST attempt
// that actually applied it captured.
//
// Its state is folded the same way, for the same reason. An attempt that
// ends at pending asked the provider for nothing, so it can't settle what
// became of an earlier call, and the address stays unresolved (UBI-350).
// Before, such an attempt was taken at its word: the next one found a
// destroyed resource gone and recorded that ubx had not destroyed it, and
// refused a modify that had landed as drift. ubx no longer ends an attempt
// that way (recorder.stopped), and ledgers hold ones that did.
func foldResourceHistory(attempts []*core.ApplyRecord, addr core.Address) resourceHistory {
	var h resourceHistory
	target := addr.String()
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address.String() != target {
				continue
			}
			if len(ra.ProviderResult) > 0 {
				h.lastProviderResult = ra.ProviderResult
			}
			if len(ra.Secrets) > 0 {
				h.lastSecrets = ra.Secrets
			}
			for _, rec := range ra.Reconciliation {
				h.lastReconciliationOutcome = rec.Outcome // last one wins -- attempts and each one's own Reconciliation slice are both walked in chronological order
			}
			asked := false
			for _, t := range ra.Transitions {
				if t.State == core.ResourcePending && h.unresolved() {
					continue
				}
				h.lastState, h.hasState = t.State, true
				switch t.State {
				case core.ResourceInFlight:
					asked = true
					h.lastApplyClaimedSuccess = false
				case core.ResourceUnknownPostTimeout:
					h.lastApplyClaimedSuccess = t.Detail != ""
				}
			}
			if asked {
				h.attemptsInFlight++ // once per attempt, however many transitions it recorded
			}
		}
	}
	return h
}

func allAlreadyApplied(attempts []*core.ApplyRecord, modifies []core.Modification) bool {
	for _, m := range modifies {
		h := foldResourceHistory(attempts, m.Target)
		if !(h.hasState && h.lastState == core.ResourceApplied) {
			return false
		}
	}
	return true
}

// allAddressesApplied is allAlreadyApplied's own generalization for
// shipChange, whose resources aren't all Modifications with a .Target --
// creates and modifies share one plain []core.Address view here instead.
func allAddressesApplied(attempts []*core.ApplyRecord, addrs []core.Address) bool {
	for _, addr := range addrs {
		h := foldResourceHistory(attempts, addr)
		if !(h.hasState && h.lastState == core.ResourceApplied) {
			return false
		}
	}
	return true
}

func needsReconciliation(s core.ResourceState) bool {
	switch s {
	case core.ResourceInFlight, core.ResourceUnknownPostTimeout, core.ResourceStillUnknown:
		return true
	default:
		return false
	}
}

// sortedModifies returns a copy of mods sorted by (stack, type, name) --
// the same canonical order ubiquex-knowledge/docs/engine/schema.md's ratified hashing rules already
// define for delta.modifies. This is a real, independent sort, not an
// assumption about stored array order: core.canonicalProposalBytes only
// sorts a transient decoded copy when computing a proposal's hash, never
// mutating the Proposal struct's own field -- see ubiquex-knowledge/docs/engine/executor.md's
// "Serial execution in delta order" for the full reasoning.
func sortedModifies(mods []core.Modification) []core.Modification {
	sorted := make([]core.Modification, len(mods))
	copy(sorted, mods)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].Target, sorted[j].Target
		if a.Stack != b.Stack {
			return a.Stack < b.Stack
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return a.Name < b.Name
	})
	return sorted
}

// --- shipping change proposals (UBI-27) -------------------------------

// createNode is core/executor's own typed view of a kind:"change"
// proposal's Delta.Creates entries (ubiquex-knowledge/docs/engine/schema.md's "Amendment: intent
// files and resolved change proposals") -- distinct from adoption's own
// state-keyed shape sharing the same []json.RawMessage slot. Only ever
// unmarshaled when p.Kind == core.KindChange.
type createNode struct {
	Stack     string            `json:"stack"`
	Type      string            `json:"type"`
	Name      string            `json:"name"`
	Provider  *core.ProviderRef `json:"provider,omitempty"`
	Config    json.RawMessage   `json:"config"`
	DependsOn []string          `json:"depends_on,omitempty"`
}

// changeNode is one delta.creates, delta.modifies, or (UBI-30)
// delta.destroys entry of a kind:"change" proposal, prepared for
// shipChange's own combined, dependency-ordered walk. Exactly one of
// create/modify/destroy is non-nil.
//
// provider is ubiquex-knowledge/docs/engine/executor.md's own "Amendment (2026-07-18, UBI-43):
// multi-provider stacks" input -- which pool entry this node's own Apply/
// PlanResourceChange calls route through, copied from whichever of
// create/modify/destroy is set. Nil for a proposal resolved before this
// amendment (core/resolver always populates it going forward) -- nil is
// never treated as an error, only as "this node's own provider is
// whatever the invocation's own providerSource/providerConfig already
// name" (ubiquex-knowledge/docs/engine/schema.md's own "no schema_version bump" reasoning,
// applied here identically), resolved by shipChange's own loop, not
// assumed by the caller.
type changeNode struct {
	addr      core.Address
	dependsOn []string
	provider  *core.ProviderRef
	create    *createNode
	modify    *core.Modification
	destroy   *core.DestroyEntry
}

// providerOr is the source and version of the provider recorded for n. A
// proposal from before providers were recorded has none, and uses source.
func (n *changeNode) providerOr(source string) (string, string) {
	if n.provider != nil {
		return n.provider.Source, n.provider.Version
	}
	return source, ""
}

// changeNodesOf decodes p's own delta.creates/.modifies/.destroys into one
// combined, dependency-ordered walk list -- re-deriving the execution
// order from each entry's own depends_on field (Address.String() form)
// rather than trusting stored array order, generalizing "ubx ship
// independently applies its own sort" (ubiquex-knowledge/docs/engine/executor.md's "Serial
// execution in delta order," written for drift_revert's fixed canonical
// sort) to a real dependency graph, since a change proposal's resources
// can genuinely depend on each other. Root-visit order among resources
// with no dependency relation to each other is their own addresses'
// alphabetical order -- deterministic and reproducible across runs, the
// same tie-break convention sortedModifies already uses.
//
// "Creates forward, destroys reversed" (ubiquex-knowledge/docs/engine/executor.md's "Amendment
// (UBI-30): shipping destroys") is not a second walk -- delta.destroys
// entries extend this exact same byAddr map, keyed by their own
// depends_on, which ubiquex-knowledge/docs/engine/resolver.md's own orphan-protection walk
// populates with the REVERSE edge set (which surviving/same-batch
// resources this destroy must wait for) rather than the forward set a
// create/modify's own depends_on carries. One topoSortAddresses call over
// the combined graph is what makes the interleaving correct.
func changeNodesOf(p *core.Proposal) ([]*changeNode, error) {
	total := len(p.Delta.Creates) + len(p.Delta.Modifies) + len(p.Delta.Destroys)
	byAddr := make(map[string]*changeNode, total)
	keys := make([]string, 0, total)

	for _, raw := range p.Delta.Creates {
		var cn createNode
		if err := json.Unmarshal(raw, &cn); err != nil {
			return nil, fmt.Errorf("decode create node: %w", err)
		}
		addr := core.Address{Stack: cn.Stack, Type: cn.Type, Name: cn.Name}
		key := addr.String()
		byAddr[key] = &changeNode{addr: addr, dependsOn: cn.DependsOn, provider: cn.Provider, create: &cn}
		keys = append(keys, key)
	}
	for i := range p.Delta.Modifies {
		m := &p.Delta.Modifies[i]
		key := m.Target.String()
		byAddr[key] = &changeNode{addr: m.Target, dependsOn: m.DependsOn, provider: m.Provider, modify: m}
		keys = append(keys, key)
	}
	for i := range p.Delta.Destroys {
		d := &p.Delta.Destroys[i]
		key := d.Address.String()
		byAddr[key] = &changeNode{addr: d.Address, dependsOn: d.DependsOn, provider: d.Provider, destroy: d}
		keys = append(keys, key)
	}

	sort.Strings(keys)

	// Every edge has to name a node this proposal actually carries,
	// which is topoSortAddresses' own documented contract. Checked here
	// rather than trusted, because the cost of being wrong was a nil map
	// lookup dereferenced inside the closure below: byAddr[key] returns
	// a nil *changeNode for an absent key and .dependsOn panics on it.
	//
	// A panic is the wrong failure for this whatever the cause. It names
	// a line in a topological sort, tells a reader nothing about which
	// resource or which dependency, and is indistinguishable from a real
	// bug in the sort itself.
	if err := validateChangeEdges(byAddr); err != nil {
		return nil, err
	}

	topoOrder, err := topoSortAddresses(keys, func(key string) []string { return byAddr[key].dependsOn })
	if err != nil {
		return nil, err
	}

	out := make([]*changeNode, 0, len(topoOrder))
	for _, key := range topoOrder {
		out = append(out, byAddr[key])
	}
	return out, nil
}

// topoSortAddresses orders addrs so every address appears after every
// address its own edges point at -- the same DFS path/inProgress/done
// pattern core/resolver's own topoSort uses (core/executor doesn't import
// core/resolver; this is a small, independent instance of the same
// general algorithm, not a shared dependency). edgesOf(addr) must return
// only addresses also present in addrs; a cycle is ErrDependencyCycle,
// naming the full cycle path -- never silently broken or arbitrarily
// ordered. In practice a cycle here means a corrupt or hand-tampered
// proposal file: core/resolver's own topoSort would already have refused
// to resolve one at resolve time.
func topoSortAddresses(addrs []string, edgesOf func(addr string) []string) ([]string, error) {
	const (
		unvisited = iota
		inProgress
		done
	)
	state := make(map[string]int, len(addrs))
	var order []string
	var path []string

	var visit func(addr string) error
	visit = func(addr string) error {
		switch state[addr] {
		case done:
			return nil
		case inProgress:
			cycleStart := 0
			for i, p := range path {
				if p == addr {
					cycleStart = i
					break
				}
			}
			cycle := append(append([]string{}, path[cycleStart:]...), addr)
			return fmt.Errorf("%w: %s", ErrDependencyCycle, strings.Join(cycle, " -> "))
		}
		state[addr] = inProgress
		path = append(path, addr)
		for _, dep := range edgesOf(addr) {
			if err := visit(dep); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[addr] = done
		order = append(order, addr)
		return nil
	}

	for _, a := range addrs {
		if err := visit(a); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// computedMarkerKey mirrors core/resolver's own "$computed" marker key
// (ubiquex-knowledge/docs/engine/schema.md's value-encoding conventions). core/executor and
// core/resolver don't import each other -- this string is the wire-format
// convention both independently conform to, the same pattern
// provider/redact.go's redactedMarkerKey already establishes for
// "$redacted".
const computedMarkerKey = "$computed"

// containsComputedMarker reports whether v (an already-decoded JSON
// value) carries a {"$computed": {...}} marker anywhere within it, at
// any depth -- mirrors core/resolver's own containsMarker (refs.go),
// scoped to $computed alone since that's the only marker
// substituteComputed ever resolves. Gates substituteComputed's own
// string-leaf handling, below: an ordinary string that merely happens to
// parse as JSON but carries no marker is returned byte-for-byte
// untouched, never re-serialized just because it happened to decode.
func containsComputedMarker(v interface{}) bool {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 1 {
			if _, ok := t[computedMarkerKey]; ok {
				return true
			}
		}
		for _, vv := range t {
			if containsComputedMarker(vv) {
				return true
			}
		}
		return false
	case []interface{}:
		for _, vv := range t {
			if containsComputedMarker(vv) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// substituteComputed walks v's JSON tree (already decoded-generic) and
// replaces every {"$computed": {"from": "<stack>.<type>.<name>.<path>"}}
// marker with the concrete value read (via core.DotGet) from
// resultsByAddr[<address>] at <path> -- ubiquex-knowledge/docs/engine/executor.md's amendment:
// "applied outputs feed into dependents' PlannedState, mid-walk." Every
// dependency address a marker names MUST already be a key of
// resultsByAddr by the time this runs (shipChange's own topo order + "no
// resource ships ahead of its own depends_on" precondition guarantees
// it) -- ErrDependencyNotApplied if not, never silently left as the
// marker itself or guessed at.
//
// UBI-63 session 2's own "deferred materialization" amendment: a config
// attribute the provider schema types as a plain string but treats as
// nested JSON (an IAM policy document) can carry a $computed marker one
// level down, inside that string's own decoded structure -- the signed
// proposal carries this as a TEMPLATE (core/resolver's own
// unsafeToEmbedSecret no longer refuses a JSON-embedded $computed, only
// $secret, ubiquex-knowledge/docs/engine/resolver.md). The string case below decodes, recurses
// through this same function (substitution reaches an embedded marker no
// differently than a top-level one), and re-encodes -- symmetric with
// core/resolver's own resolveStringValue/containsMarker round trip at
// resolve time. A string that merely happens to parse as JSON but
// carries no $computed marker anywhere is returned completely untouched,
// byte for byte -- this is not a general "reformat every JSON-shaped
// string" pass, only a template-fill one.
func substituteComputed(v interface{}, resultsByAddr map[string]json.RawMessage) (interface{}, error) {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 1 {
			if inner, ok := t[computedMarkerKey].(map[string]interface{}); ok {
				from, _ := inner["from"].(string)
				addr, path, err := splitComputedFrom(from)
				if err != nil {
					return nil, err
				}
				result, known := resultsByAddr[addr]
				if !known {
					return nil, fmt.Errorf("%w: %s", ErrDependencyNotApplied, addr)
				}
				val, found, err := core.DotGet(result, path)
				if err != nil {
					return nil, fmt.Errorf("resolve %s: %w", from, err)
				}
				if !found {
					return nil, fmt.Errorf("%w: %s", ErrDependencyOutputMissing, from)
				}
				var out interface{}
				if err := json.Unmarshal(val, &out); err != nil {
					return nil, fmt.Errorf("resolve %s: decode: %w", from, err)
				}
				return out, nil
			}
		}
		out := make(map[string]interface{}, len(t))
		for k, vv := range t {
			rv, err := substituteComputed(vv, resultsByAddr)
			if err != nil {
				return nil, err
			}
			out[k] = rv
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, vv := range t {
			rv, err := substituteComputed(vv, resultsByAddr)
			if err != nil {
				return nil, err
			}
			out[i] = rv
		}
		return out, nil
	case string:
		var decoded interface{}
		if err := json.Unmarshal([]byte(t), &decoded); err != nil || !containsComputedMarker(decoded) {
			return t, nil
		}
		substituted, err := substituteComputed(decoded, resultsByAddr)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(substituted)
		if err != nil {
			return nil, fmt.Errorf("re-encode JSON-embedded template: %w", err)
		}
		return string(b), nil
	default:
		return v, nil
	}
}

// substituteModificationComputed returns a copy of m with every $computed
// marker in After's own dot-path values substituted per substituteComputed
// -- never mutating the proposal's own Modification in place (the
// original, marker-bearing After is what a future `ubx why`/re-resolve
// must keep reading; only ship's own transient PlannedState construction
// and reconciliation-verdict comparison need the substituted, concrete
// form).
func substituteModificationComputed(m core.Modification, resultsByAddr map[string]json.RawMessage) (core.Modification, error) {
	if len(m.After) == 0 {
		return m, nil
	}
	out := m
	out.After = make(map[string]json.RawMessage, len(m.After))
	for path, raw := range m.After {
		var v interface{}
		if err := json.Unmarshal(raw, &v); err != nil {
			return core.Modification{}, fmt.Errorf("after[%q]: %w", path, err)
		}
		sv, err := substituteComputed(v, resultsByAddr)
		if err != nil {
			return core.Modification{}, fmt.Errorf("after[%q]: %w", path, err)
		}
		b, err := json.Marshal(sv)
		if err != nil {
			return core.Modification{}, fmt.Errorf("after[%q]: %w", path, err)
		}
		out.After[path] = b
	}
	return out, nil
}

// splitComputedFrom splits a $computed marker's "from" pointer
// ("<stack>.<type>.<name>.<path>") into its address portion and attribute
// path -- the same SplitN(s, ".", 4) convention core/resolver's own
// splitRefTarget uses for $ref/$cross targets.
func splitComputedFrom(s string) (addr, path string, err error) {
	parts := strings.SplitN(s, ".", 4)
	if len(parts) != 4 {
		return "", "", fmt.Errorf("%w: %q", ErrMalformedComputedMarker, s)
	}
	return strings.Join(parts[:3], "."), parts[3], nil
}

// shipChange executes an accepted kind:"change" proposal's delta.creates,
// delta.modifies, and (UBI-30) delta.destroys together, with real,
// bounded CONCURRENCY (UBI-67) -- a resource whose own dependencies are
// already satisfied starts as soon as a concurrency slot frees up,
// rather than waiting for every earlier address in changeNodesOf's own
// topo order to finish first. A resource whose own depends_on names
// another resource in this same proposal is still never attempted until
// that dependency has reached applied -- checked against both this
// invocation's own progress and every prior attempt's durably recorded
// result, so a `ubx ship` killed mid-walk recovers a completed
// dependency's REAL output on re-run (foldResourceHistory's own
// lastProviderResult), rather than re-creating it or losing the value a
// dependent needs. This is what makes "creates forward, destroys
// reversed" one interleaved scheduling problem rather than two: a
// destroy's own depends_on (ubiquex-knowledge/docs/engine/resolver.md's orphan-protection walk,
// the reverse edge set) is gated by exactly the same precondition check
// as a create's or modify's forward one.
//
// A blocked resource here only blocks its OWN dependents -- an
// independent resource elsewhere in the same proposal still proceeds
// (unchanged from the pre-UBI-67 serial walk). sealOutcome is always
// called with halted=false for this reason; "partially_applied" still
// correctly surfaces via resourcesFailed/resourcesStillUnknown alone.
//
// ubiquex-knowledge/docs/engine/executor.md's own "Amendment (2026-08-02, UBI-67 session 1)"
// section is this function's own design record -- session 1's
// empirically-proven finding (a naive goroutine fan-out over today's
// serial shape silently drops resource entries: unsynchronized
// concurrent rec.Resources append/resultsByAddr writes/outcome-counter
// increments) is why this function's own shared state now goes entirely
// through recorder (recorder.go): rec.Resources is pre-allocated, one
// slot per node, in changeNodesOf's own topo order, BEFORE any
// concurrent work starts -- the slice itself is never appended to
// during the walk, only each already-placed slot's own fields mutate
// (always through rcd) -- which is what keeps rec.Resources' own final
// order matching this document's pre-UBI-67 topo order byte-for-byte,
// even though the underlying provider work below is genuinely
// concurrent.
func shipChange(ctx context.Context, l *core.Ledger, pool ApplierPool, providerSource string, p *core.Proposal, tier string, readSecrets func([]string) error) (*core.ApplyRecord, error) {
	if p.Acceptance == nil {
		return nil, ErrNotAccepted
	}

	// UBI-178: a data_source resolution.inputs entry never appears in
	// delta.Modifies -- it changes nothing, it's a pure read -- so the
	// per-node core.VerifyFreshness call further down (this function's
	// own concurrent walk) never reaches it. Checked here, once, before
	// any node work starts, so a stale data source halts the whole ship
	// before touching a single resource, not partway through. Skipped
	// entirely when there are none (the overwhelmingly common case
	// today, since no real caller produces this Kind yet) -- same
	// "don't spend an unneeded pool.Get/ReadResource round trip"
	// discipline this file already applies elsewhere.
	hasDataSource := false
	for _, in := range p.Resolution.Inputs {
		if in.Kind == "data_source" {
			hasDataSource = true
			break
		}
	}
	if hasDataSource {
		app, providerConfig, err := pool.Get(ctx, providerSource, "")
		if err != nil {
			return nil, fmt.Errorf("ship: %w", err)
		}
		if err := core.VerifyDataSourceFreshness(ctx, app, providerSource, providerConfig, p); err != nil {
			return nil, fmt.Errorf("ship: %w", err)
		}
	}

	nodes, err := changeNodesOf(p)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}

	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}

	addrs := make([]core.Address, 0, len(nodes))
	for _, n := range nodes {
		addrs = append(addrs, n.addr)
	}
	if allAddressesApplied(attempts, addrs) {
		return nil, ErrAlreadyApplied
	}

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	rec.AcceptanceTier = tier
	if err := l.SaveApplyProgress(rec); err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}

	startedAt := nowRFC3339()

	// hist is computed once per node up front -- foldResourceHistory is a
	// pure read over the already-loaded, never-mutated `attempts` slice,
	// safe to call from any goroutine or none.
	hists := make(map[string]resourceHistory, len(nodes))
	// seed: every node already fully applied in a PRIOR attempt -- the
	// recovery path a kill-and-restart depends on (unchanged reasoning
	// from the pre-UBI-67 serial walk): a later attempt's own pass-
	// through confirmation never re-records ProviderResult (see
	// foldResourceHistory's own comment), so this must come from
	// history, not from this invocation's own (so far empty) progress.
	// Gated on hist.lastState alone, not on lastProviderResult being
	// non-empty (UBI-30 fix): a destroy has no ProviderResult at all, by
	// design, but its completion must still satisfy anything
	// depends_on-ing it the same way a create/modify's completion does.
	seed := make(map[string]json.RawMessage, len(nodes))
	for _, n := range nodes {
		key := n.addr.String()
		hist := foldResourceHistory(attempts, n.addr)
		hists[key] = hist
		if hist.hasState && hist.lastState == core.ResourceApplied {
			seed[key] = hist.lastProviderResult
		}
	}

	rcd := newRecorder(l, rec, seed, readSecrets)

	// Pre-allocate every node's own *core.ResourceApply, in changeNodesOf's
	// own topo order, before any concurrent work starts -- see this
	// function's own doc comment.
	raByAddr := make(map[string]*core.ResourceApply, len(nodes))
	for _, n := range nodes {
		ra := &core.ResourceApply{Address: n.addr}
		rec.Resources = append(rec.Resources, ra)
		raByAddr[n.addr.String()] = ra
	}

	// nodesByAddr/dependents/pending are the parallel scheduler's own
	// bookkeeping (ubiquex-knowledge/docs/engine/executor.md's own scheduling sketch): pending
	// counts only dependencies NOT already satisfied by a prior attempt
	// (seed) -- one already satisfied before this walk even starts can
	// never block anything, exactly like the pre-UBI-67 serial walk's
	// own missingDep check already treated it. dependents is the reverse
	// edge set: which OTHER nodes' own pending count to decrement once a
	// given address resolves (success or failure) during this walk.
	nodesByAddr := make(map[string]*changeNode, len(nodes))
	pending := make(map[string]int, len(nodes))
	dependents := make(map[string][]string, len(nodes))
	for _, n := range nodes {
		key := n.addr.String()
		nodesByAddr[key] = n
		count := 0
		for _, dep := range n.dependsOn {
			if _, already := seed[dep]; already {
				continue
			}
			count++
			dependents[dep] = append(dependents[dep], key)
		}
		pending[key] = count
	}
	// Deterministic dependent-processing order, the same alphabetical
	// tie-break sortedModifies/changeNodesOf's own topoSortAddresses
	// already use elsewhere in this file.
	for dep := range dependents {
		sort.Strings(dependents[dep])
	}

	// already-applied nodes resolve synchronously, right now, before the
	// concurrent walk starts at all -- they need no dependency (their own
	// completion was already folded into seed above) and their pass-
	// through transition doesn't touch pending/dependents.
	for _, n := range nodes {
		key := n.addr.String()
		hist := hists[key]
		if hist.hasState && hist.lastState == core.ResourceApplied {
			ra := raByAddr[key]
			rcd.transition(ctx, ra, core.ResourceApplied, "already applied in a prior attempt")
			rcd.tally(core.ResourceApplied)
			if err := rcd.persist(); err != nil {
				return nil, err
			}
		}
	}

	// Before anything is applied: is everything this change destroys still
	// what was approved (UBI-341)?
	checks := checkDestroyTargets(ctx, l, pool, providerSource, p, nodes, attempts, hists)
	refused, err := refuseAttempt(ctx, rcd, nodes, hists, raByAddr, checks)
	if err != nil {
		return nil, err
	}
	if refused {
		applied, failed, stillUnknown := rcd.counts()
		return sealOutcome(l, rec, startedAt, applied, failed, stillUnknown, false)
	}

	type completion struct{ key string }

	toProcess := 0
	for _, n := range nodes {
		hist := hists[n.addr.String()]
		if !(hist.hasState && hist.lastState == core.ResourceApplied) {
			toProcess++
		}
	}

	doneCh := make(chan completion, len(nodes))
	fatalCh := make(chan error, len(nodes))
	sem := make(chan struct{}, maxParallelShipNodes)
	var wg sync.WaitGroup

	// resolveBlockedSync records key as a synchronous, non-provider-touching
	// terminal failure (a missing dependency, or a provider pool.Get
	// failure -- UBI-43's own "per-node terminal error, never a whole-walk
	// abort" rule, unchanged) -- returns false if a persist failure itself
	// makes this fatal to the whole walk (a real I/O error, distinct from
	// an ordinary per-node outcome).
	resolveFailedSync := func(key, message string) bool {
		ra := raByAddr[key]
		rcd.transition(ctx, ra, core.ResourcePending, "")
		if err := rcd.stopped(ctx, ra, hists[key], message, core.ErrorTerminal); err != nil {
			select {
			case fatalCh <- err:
			default:
			}
			return false
		}
		return true
	}

	var launch func(key string)
	launch = func(key string) {
		n := nodesByAddr[key]
		ra := raByAddr[key]

		var missingDep string
		for _, dep := range n.dependsOn {
			if !rcd.hasResult(dep) {
				missingDep = dep
				break
			}
		}
		if missingDep != "" {
			if resolveFailedSync(key, fmt.Sprintf("blocked: dependency %s has not applied -- refusing to ship a resource ahead of what it depends on", missingDep)) {
				doneCh <- completion{key: key}
			}
			return
		}

		hist := hists[key]
		snapshot := rcd.snapshotResults()
		// Read here rather than in the goroutine: everything n waits for has
		// finished, so nothing writes to those records any more.
		ran := dependentsRun(n, attempts, raByAddr)
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// Route this node to its own recorded provider's pool entry
			// (ubiquex-knowledge/docs/engine/executor.md's own "Amendment (UBI-43): multi-provider
			// stacks" client pool) -- nil (a proposal resolved before that
			// amendment) falls back to this invocation's own
			// providerSource, version "", exactly what SingleApplierPool's
			// single entry already answers regardless of the pair asked
			// for. providerPool.Get (cli/providerpool.go) is already
			// mutex-protected end to end (ubiquex-knowledge/docs/engine/executor.md's own UBI-67
			// session 1 finding) -- safe to call from many concurrent
			// goroutines without any locking of our own.
			provSource, provVersion := n.providerOr(providerSource)
			app, providerConfig, err := pool.Get(ctx, provSource, provVersion)
			if err != nil {
				if resolveFailedSync(key, fmt.Sprintf("provider unavailable: %v", err)) {
					doneCh <- completion{key: key}
				}
				return
			}

			var stepErr error
			switch {
			case n.create != nil:
				stepErr = shipCreate(ctx, app, providerConfig, n.create, ra, snapshot, hist, rcd)
			case n.destroy != nil:
				stepErr = shipDestroyNode(ctx, app, provSource, providerConfig, p, *n.destroy, ra, hist, rcd, checks[key], ran)
			default:
				stepErr = shipModifyNode(ctx, app, provSource, providerConfig, p, *n.modify, ra, snapshot, hist, rcd)
			}
			if stepErr != nil {
				select {
				case fatalCh <- stepErr:
				default:
				}
				return
			}
			if st, ok := ra.LastState(); ok && st == core.ResourceApplied {
				rcd.setResult(key, ra.ProviderResult)
			}
			if debugDelayBetweenChangeResources > 0 {
				time.Sleep(debugDelayBetweenChangeResources)
			}
			doneCh <- completion{key: key}
		}()
	}

	var ready []string
	for key, n := range pending {
		if n == 0 {
			ready = append(ready, key)
		}
	}
	sort.Strings(ready)
	for _, key := range ready {
		// Only nodes that still need real processing at all (not already
		// resolved above) ever reach launch -- an already-applied node's
		// own address was never given a pending entry with dependents to
		// chase, but guard here too in case a future edit changes that.
		hist := hists[key]
		if hist.hasState && hist.lastState == core.ResourceApplied {
			continue
		}
		launch(key)
	}

	processed := 0
	for processed < toProcess {
		select {
		case c := <-doneCh:
			processed++
			for _, depKey := range dependents[c.key] {
				pending[depKey]--
				if pending[depKey] == 0 {
					launch(depKey)
				}
			}
		case err := <-fatalCh:
			wg.Wait()
			return nil, err
		}
	}
	wg.Wait()

	resourcesApplied, resourcesFailed, resourcesStillUnknown := rcd.counts()
	sealed, err := sealOutcome(l, rec, startedAt, resourcesApplied, resourcesFailed, resourcesStillUnknown, false)
	if err != nil {
		return nil, err
	}
	reconcileSameBatchEffects(ctx, l, pool, providerSource, p, nodes, sealed)
	return sealed, nil
}

// reconcileSameBatchEffects re-observes every resource this same
// shipChange batch just applied that at least one OTHER node in the same
// batch actually depends_on -- an independent node nothing depends on can
// only ever be re-reading its own still-accurate snapshot, so it's
// skipped entirely rather than spending an unneeded extra pool.Get/
// ReadResource round trip on the overwhelmingly common case (most
// batches have no cross-effect at all). Once the whole dependency-
// ordered walk has finished, this records any resulting difference on a
// depended-on resource as an auto-accepted drift_adopt (UBI-63 session
// 3): a real, live finding showed a LATER same-batch
// dependent's own apply (an aws_iam_role_policy_attachment, last in a
// 5-resource chain) has a real, factual effect on an EARLIER resource's
// own observable state (attachment_count, managed_policy_arns) that the
// earlier resource's own apply-time snapshot could never have captured,
// since it was taken before the dependent even existed. Without this, the
// very next `ubx scan` reports that effect as drift, even though nothing
// outside this ship ever touched the resource.
//
// This is deliberately NOT normalization (core.FilterNormalizationNoise,
// UBI-63 session 3's other half): the values genuinely changed (0 -> 1,
// [] -> [a real ARN]) and that change is worth recording -- just not
// something a human needs to separately review and re-approve, since the
// batch that caused it was already approved as one unit. Recording it as
// drift_adopt (the same mechanism `ubx scan --propose` already uses for
// "the world changed outside the ledger") reuses one well-understood
// mechanism rather than inventing a new ledger concept -- it folds
// forward through core.Ledger.FoldState exactly like any other adopted
// drift, so the resource's own recorded baseline is what's actually true
// by the time this ship call returns.
//
// Best-effort throughout: rec is already sealed and returned regardless
// of what this finds, so a failure to re-observe or record any one
// resource here never fails (or even surfaces from) the ship itself --
// this is a self-healing addition to an already-correct, already-durable
// outcome, not a correctness-critical step.
func reconcileSameBatchEffects(ctx context.Context, l *core.Ledger, pool ApplierPool, providerSource string, p *core.Proposal, nodes []*changeNode, rec *core.ApplyRecord) {
	byAddr := make(map[string]*core.ResourceApply, len(rec.Resources))
	for _, ra := range rec.Resources {
		byAddr[ra.Address.String()] = ra
	}
	// dependedOn: only a resource some OTHER node in this same batch
	// actually declares depends_on can plausibly have been mutated by a
	// same-batch sibling's own apply -- an independent node (nothing
	// depends on it) can only ever be re-reading its own, still-accurate
	// snapshot, so skipping it entirely avoids a wasted extra
	// pool.Get/ReadResource round trip for the overwhelmingly common
	// case (most batches have no such cross-effect at all).
	dependedOn := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		for _, dep := range n.dependsOn {
			dependedOn[dep] = true
		}
	}
	for _, n := range nodes {
		if n.destroy != nil {
			continue // gone -- nothing left to re-observe
		}
		if !dependedOn[n.addr.String()] {
			continue // nothing in this batch could have mutated it
		}
		ra, ok := byAddr[n.addr.String()]
		if !ok {
			continue
		}
		if st, ok := ra.LastState(); !ok || st != core.ResourceApplied {
			continue
		}
		lookup := ra.Lookup
		if len(lookup) == 0 {
			lookup, _ = lookupFor(p, n.addr)
		}
		if len(lookup) == 0 {
			continue // nothing to re-read this resource by
		}
		provSource, provVersion := n.providerOr(providerSource)
		app, providerConfig, err := pool.Get(ctx, provSource, provVersion)
		if err != nil {
			continue
		}
		res, err := core.RunScan(ctx, app, l, core.ScanRequest{
			Address:        n.addr,
			ProviderConfig: providerConfig,
			CurrentState:   lookup,
			ProviderSource: provSource,
		})
		if err != nil || res.Outcome != core.ScanDrifted {
			continue
		}
		reconcileProposal, err := core.GenerateProposal(l, p.Stack, res)
		if err != nil {
			continue
		}
		reconcileProposal.Intent.Summary = fmt.Sprintf(
			"%s's own real, same-batch side effect from shipping %s (post-chain re-observation)",
			n.addr, p.ID)
		_, _ = core.Accept(l, reconcileProposal)
	}
}

// notFoundPhrases is the handful of phrasings a real, widely-used
// provider's own diagnostic text actually uses for "the referenced
// resource doesn't exist (yet)" -- AWS's own IAM API returns
// "NoSuchEntity"/"cannot be found" (the founder's own live repro,
// UBI-92: "The role with name ci-runner-v14 cannot be found"), other
// providers phrase the same shape as "not found"/"does not exist"/
// "no such". Not an exhaustive NLP attempt -- the tfplugin wire protocol
// itself never surfaces a structured HTTP status code or error kind to
// the caller (provider.DiagnosticError carries free-text Messages only,
// confirmed by reading the actual wire types), so text matching is the
// only signal genuinely available here, the same real-world constraint
// Terraform/OpenTofu's own provider SDKs work around with their own
// internal retry logic (this is what fires when THAT retry has already
// been exhausted and a diagnostic reached ubx anyway).
var notFoundPhrases = []string{
	"not found",
	"does not exist",
	"doesn't exist",
	"no such",
	"cannot be found",
	"could not be found",
}

// looksNotFound reports whether msg has the shape of a "the referenced
// resource doesn't exist (yet)" diagnostic -- see notFoundPhrases' own
// doc comment. Case-insensitive: a real provider's own capitalization is
// not a signal worth depending on.
func looksNotFound(msg string) bool {
	lower := strings.ToLower(msg)
	for _, phrase := range notFoundPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// hasShippedDependency reports whether any address in dependsOn is
// already a key of resultsByAddr -- substituteComputed's own doc comment
// already establishes the invariant this relies on: shipChange's own
// topo order guarantees a dependency address only ever becomes a
// resultsByAddr key once it has ACTUALLY, SUCCESSFULLY applied, never
// merely accepted or attempted. This is the narrow-scope guard UBI-92's
// own fix depends on: a create with no same-batch dependency at all (or
// one whose dependency hasn't shipped yet, which shouldn't be possible
// given topo ordering, but is checked rather than assumed) never enters
// the retry path below, regardless of how the error is phrased -- a
// genuinely permanent, unrelated failure on an independent resource
// still fails fast, exactly as before this existed.
func hasShippedDependency(dependsOn []string, resultsByAddr map[string]json.RawMessage) bool {
	for _, dep := range dependsOn {
		if _, ok := resultsByAddr[dep]; ok {
			return true
		}
	}
	return false
}

// retryCreateOnDependencyNotVisible is UBI-92's own create-side mirror of
// reconcileDestroyLoop's post-destroy read-back (UBI-42/44): a real cloud
// provider's own successful CREATE of a resource doesn't guarantee that
// resource is IMMEDIATELY visible to another call that references it --
// AWS IAM's own famous, well-documented eventual-consistency lag
// (CreateRole can return success before the role is visible to a
// subsequent AttachRolePolicy call) is the found-live, named case, but
// the mechanism is provider-agnostic. Symmetric to the destroy side in
// shape (retry-by-query with the SAME backoff schedule,
// eventualConsistencyBackoffSchedule, every attempt logged to
// ra.Reconciliation) but not in mechanism: destroy retries a read (no
// side effect, safe to repeat indefinitely); a create's own failed call
// WAS the side-effecting operation, so this retries ApplyResourceChange
// itself, the same way Terraform/OpenTofu's own provider SDKs already do
// internally for this exact AWS quirk (this fires only once THAT
// internal retry has already been exhausted and a diagnostic reached
// ubx anyway).
//
// Scoped deliberately narrow, checked here, not assumed by the caller:
// only entered when firstErr is a real diagnostic (*TerminalError, never
// an ambiguous transport-level failure -- that class already has its own
// existing, unrelated handling, core/executor's ResourceUnknownPostTimeout
// path, untouched by this), the diagnostic text looks not-found-shaped
// (looksNotFound), AND this create names an already-shipped same-batch
// dependency (hasShippedDependency) -- a real, permanent failure on a
// resource with no such dependency, or one that merely happens to say
// "not found" for an unrelated reason, is returned immediately, unretried
// (err == firstErr, unchanged), and falls through to the caller's own
// EXISTING, unmodified terminal/ambiguous classification -- this function
// never duplicates that logic, only decides whether to spend the retry
// budget before reaching it.
//
// A DIFFERENT error surfacing on any retry attempt (not just "still not
// found") stops the loop immediately rather than silently retrying past
// what this narrow fix exists to smooth over; the loop's own final
// (possibly different) error is what the caller's classification sees.
func retryCreateOnDependencyNotVisible(ctx context.Context, app Applier, addr core.Address, resourceSchema any, typeName string, plannedState json.RawMessage, dependsOn []string, resultsByAddr map[string]json.RawMessage, firstErr error, ra *core.ResourceApply, rcd *recorder) (result, lookup json.RawMessage, err error) {
	var terminal *TerminalError
	if !errors.As(firstErr, &terminal) || !looksNotFound(terminal.Error()) || !hasShippedDependency(dependsOn, resultsByAddr) {
		return nil, nil, firstErr
	}

	rcd.mutate(ra, func(ra *core.ResourceApply) {
		ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{
			At: nowRFC3339(), Outcome: "inconclusive",
			Detail: "references a same-batch dependency that just shipped -- retrying to allow for real propagation lag (AWS IAM's own well-documented eventual-consistency window): " + terminal.Error(),
		})
	})

	lastErr := error(terminal)
	var elapsed time.Duration
	for attempt := 0; attempt < len(eventualConsistencyBackoffSchedule); attempt++ {
		emitProgress(ctx, ProgressEvent{
			Address: addr.String(), Kind: "reconcile_attempt",
			Attempt: attempt + 1, Total: len(eventualConsistencyBackoffSchedule),
			Detail: "dependency just shipped -- retrying to allow for provider propagation lag",
		})
		time.Sleep(eventualConsistencyBackoffSchedule[attempt])
		elapsed += eventualConsistencyBackoffSchedule[attempt]

		res, lu, applyErr := app.ApplyResourceChange(ctx, resourceSchema, typeName, json.RawMessage("null"), plannedState, nil)
		if applyErr == nil {
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: "applied", Detail: "dependency became visible, retry succeeded"})
			})
			return res, lu, nil
		}
		lastErr = applyErr

		var t *TerminalError
		if !errors.As(applyErr, &t) || !looksNotFound(t.Error()) {
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: "inconclusive", Detail: "retry surfaced a different error, stopping early: " + applyErr.Error()})
			})
			return nil, nil, lastErr
		}

		// UBI-93: elapsed already clearly exceeds realistic propagation
		// lag (noProgressBailoutThreshold's own doc comment) and every
		// attempt so far has produced the IDENTICAL not-found shape --
		// zero progress, not slow progress. Grinding out the remaining
		// budget only delays an honest answer; stop here instead.
		if elapsed >= noProgressBailoutThreshold {
			honest := &TerminalError{Err: fmt.Errorf(
				"%s of retrying produced zero change in outcome (real provider propagation lag resolves in low single-digit seconds) -- this does not appear to exist and may never have been created under the identity referenced; verify the reference actually matches the shipped dependency's real assigned name/id, not an assumed one: %w",
				elapsed.Round(time.Millisecond), t)}
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: "inconclusive", Detail: fmt.Sprintf("giving up early after %s with zero progress -- this doesn't look like propagation lag: %s", elapsed.Round(time.Millisecond), t.Error())})
			})
			return nil, nil, honest
		}

		rcd.mutate(ra, func(ra *core.ResourceApply) {
			ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: "inconclusive", Detail: t.Error()})
		})
	}
	return nil, nil, lastErr
}

// shipCreate ships one delta.creates entry: PriorState is the literal
// JSON "null" (a genuine from-scratch create, ubiquex-knowledge/docs/engine/executor.md's
// amendment -- never an empty/absent input, which encodeDynamicValue's
// own "defaults to {}" convenience would otherwise turn into an all-null
// OBJECT rather than the true top-level null a real provider's Apply
// needs to recognize "this doesn't exist yet"). PlannedState is cn.Config
// with every $computed marker substituted for its dependency's real,
// already-applied value; any of cn.Config's OWN schema-Computed
// attributes it never set at all are left for provider/ctyvalue.go's
// encodeUnknownAwareDynamicValue to mark Unknown, not resolved here.
//
// A real, load-bearing bug found live-testing this against AWS for the
// first time (UBI-27's own live finale): a create never goes through
// core.ReadAndFingerprint/core.VerifyFreshness at all (there is nothing
// to read yet), and those are the ONLY places drift_revert's own modify
// path ever calls Applier.Configure -- so a create-only change proposal
// reached ApplyResourceChange against a real provider that had NEVER been
// configured (no region, no credentials). Against terraform-provider-aws
// this didn't surface as a clean error: the request killed the provider
// subprocess outright, surfacing to ubx as a bare transport EOF
// ("rpc error: code = Unavailable desc = error reading from server:
// EOF"), indistinguishable at first glance from a genuine crash-mid-call.
// Configure is called explicitly here, every time, before the first
// create's schema is even used -- the same repeated-Configure pattern
// core.ReadAndFingerprint's own callers already establish for modify
// (VerifyFreshness and ReadAndFingerprint each call it again), confirmed
// safe there against a real provider across UBI-26's own live sessions.
//
// It creates whatever an earlier attempt did. Ship has refused by now if
// that may have made the resource and no person has looked (CreateAgain).
func shipCreate(ctx context.Context, app Applier, providerConfig json.RawMessage, cn *createNode, ra *core.ResourceApply, resultsByAddr map[string]json.RawMessage, hist resourceHistory, rcd *recorder) error {
	rcd.transition(ctx, ra, core.ResourcePending, "")

	if hist.attemptsInFlight >= maxApplyAttemptsPerResource {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("retry budget exhausted after %d attempt(s)", hist.attemptsInFlight), core.ErrorTerminal)
	}

	var raw interface{}
	if err := json.Unmarshal(cn.Config, &raw); err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("decode config: %v", err), core.ErrorTerminal)
	}
	substituted, err := substituteComputed(raw, resultsByAddr)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("resolve dependency output: %v", err), core.ErrorTerminal)
	}
	planned, err := json.Marshal(substituted)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("construct planned state: %v", err), core.ErrorTerminal)
	}
	// The backstop: Resolve already refuses such a create at plan time
	// (resolver.ErrRedactedValue), so this fires only for a proposal
	// planned before that check existed, or built some other way. It
	// runs on the substituted config, before the provider is asked for
	// anything and before in_flight is recorded, so nothing is sent and
	// nothing may exist.
	if paths := redactedConfigPaths(planned); len(paths) > 0 {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf(
			"declined: value(s) at %s are redacted, and a redacted value can't be applied -- the ledger holds a salted fingerprint of a sensitive attribute, not the real secret material, and ubx will never send that fingerprint to the provider as though it were the value",
			strings.Join(paths, ", ")), core.ErrorTerminal)
	}

	providerSchema, resourceSchemas, err := app.Schema(ctx)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("fetch schema: %v", err), core.ErrorRetryable)
	}
	if err := app.Configure(ctx, providerSchema, providerConfig); err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("configure provider: %v", err), core.ErrorRetryable)
	}

	secrets, err := app.CheckApply(ctx, resourceSchemas[cn.Type], cn.Type, json.RawMessage("null"), planned)
	if err != nil {
		return rcd.neverSent(ctx, ra, hist, err)
	}
	rcd.mutate(ra, func(ra *core.ResourceApply) { ra.Secrets = secrets })

	// THE invariant (ubiquex-knowledge/docs/engine/executor.md): in_flight is durably persisted
	// before the risky ApplyResourceChange call, never after.
	rcd.transition(ctx, ra, core.ResourceInFlight, "")
	if err := rcd.persist(); err != nil {
		return fmt.Errorf("ship: persist in_flight: %w", err)
	}
	if debugDelayAfterInFlight > 0 {
		time.Sleep(debugDelayAfterInFlight)
	}

	traceShipCreateConfig(ra.Address, planned)
	result, lookup, applyErr := app.ApplyResourceChange(ctx, resourceSchemas[cn.Type], cn.Type, json.RawMessage("null"), planned, nil)

	// Only the first call's own error can say this. Once a call has gone
	// out, a retry that was not sent proves nothing about it.
	if notSent(applyErr) {
		return rcd.neverSent(ctx, ra, hist, applyErr)
	}

	// UBI-92: a failed create referencing an already-shipped same-batch
	// dependency with a not-found-shaped error gets the SAME retry-with-
	// backoff treatment reconcileDestroyLoop's own post-destroy read-back
	// already established -- AWS IAM's own well-documented eventual-
	// consistency lag (CreateRole succeeding before AttachRolePolicy can
	// see it), found live. A no-op (returns applyErr/result/lookup
	// completely unchanged) for every create that doesn't match this
	// narrow shape -- see retryCreateOnDependencyNotVisible's own doc
	// comment for the full scoping.
	if applyErr != nil {
		result, lookup, applyErr = retryCreateOnDependencyNotVisible(ctx, app, ra.Address, resourceSchemas[cn.Type], cn.Type, planned, cn.DependsOn, resultsByAddr, applyErr, ra, rcd)
	}

	if applyErr == nil {
		if debugDelayAfterApplySuccess > 0 {
			time.Sleep(debugDelayAfterApplySuccess)
		}
		// UBI-29 (ubiquex-knowledge/docs/engine/schema.md's own amendment): recorded explicitly,
		// right here, the moment this create is real -- never left for a
		// future reader to derive on demand (the same "persist a lookup
		// key, don't re-derive it at need-time" lesson Slice 3 already
		// established for resolution.inputs[].lookup). This is what makes
		// the resource discoverable by core.Ledger.Fleet/FoldState/
		// ProposalsForAddress/LastObservedHash afterward; core/executor
		// itself needs to know nothing about any of those readers.
		//
		// UBI-63 session 2: prefer the Applier's own lookup (computed
		// with a real, concrete schema in scope -- see ApplyResourceChange's
		// own doc comment) over the id-only default derivation here,
		// which core/executor's own provider-import-free boundary means
		// it can never do any better than on its own.
		rcd.mutate(ra, func(ra *core.ResourceApply) {
			ra.ProviderResult = result
			ra.Lookup = lookup
			if len(ra.Lookup) == 0 {
				ra.Lookup = core.DeriveLookupFromResult(result, nil)
			}
		})
		rcd.transition(ctx, ra, core.ResourceApplied, "")
		rcd.tally(core.ResourceApplied)
		return rcd.persist()
	}

	// Unlike a modify (which can reconcile-by-query against the resource's
	// own already-known lookup key), a create that fails has no identity to
	// look anything up by yet -- the resource may or may not exist in the
	// real provider. This is a real, named v1 limitation, not silently
	// swept: it's left unknown_post_timeout and NOT retried automatically
	// within this invocation; a human must resolve it before the next
	// `ubx ship` can safely proceed past it. core/resolver's own $computed
	// dependents downstream of this resource stay correctly blocked
	// (shipChange's own missing-dependency check) until that happens.
	//
	// UBI-269: this now covers a structured ERROR diagnostic too, which
	// used to short-circuit to failed above. The create is the path where
	// that mattered most, for the same reason the limitation above exists:
	// with no lookup key recorded, a wrongly-definite failure does not just
	// mis-record the resource, it removes it from ubx's world entirely, and
	// the next ship creates a second one.
	rcd.recordErr(ctx, ra, applyErr.Error(), applyErrorClassification(applyErr))
	rcd.transition(ctx, ra, core.ResourceUnknownPostTimeout, "")
	rcd.tally(core.ResourceStillUnknown)

	// Said out loud, because nothing else will say it. Every other path
	// into unknown_post_timeout is followed by reconcile_attempt events
	// that narrate the verification, which is why cli/ship.go's printer
	// suppresses the transition itself. A create has no reconciliation to
	// narrate, so without this the receipt shows the provider's error and
	// then nothing: no statement that a resource may exist, and no way to
	// know the recovery exists. A silent orphan is what UBI-269 is about,
	// and a correct record nobody reads would only have made it quieter.
	//
	// Written as a block, with the command on its own line. cli/ship.go
	// prints this outside its one-row-per-write region precisely so the
	// command survives intact: the first real failure this path handled
	// truncated it mid-sentence, which is the one way this message can
	// fail completely. A message that says something is wrong and then
	// withholds the fix is worse than silence, because it costs the
	// reader's attention and returns nothing for it.
	emitProgress(ctx, ProgressEvent{
		Address: ra.Address.String(),
		Kind:    "unverified",
		Detail: fmt.Sprintf(`Nobody knows whether this create went through, so this resource
may exist in the provider. The ledger does not hold it.

Look for it at the provider. If it is not there, ship this change again
and confirm that it is to be created. If it is, adopt it, and plan
whatever else this change did not apply again:

  ubx scan --stack %s --type %s --name %s --lookup '<identifying attributes>'

The identifying attributes vary by resource type. If the shape is wrong,
the error names what this provider expects.`,
			ra.Address.Stack, ra.Address.Type, ra.Address.Name),
	})
	return rcd.persist()
}

// shipModifyNode ships one delta.modifies entry within a change proposal
// -- the same freshness/read/apply/reconcile shape shipDriftRevert's own
// per-resource logic already uses, extended only to substitute any
// $computed marker in m.After before core.ApplyAfter/reconciliation ever
// see it (m itself, and the proposal's own recorded content, are never
// mutated -- substituteModificationComputed returns a copy).
func shipModifyNode(ctx context.Context, app Applier, providerSource string, providerConfig json.RawMessage, p *core.Proposal, m core.Modification, ra *core.ResourceApply, resultsByAddr map[string]json.RawMessage, hist resourceHistory, rcd *recorder) error {
	if paths := redactedAfterPaths(m); len(paths) > 0 {
		rcd.transition(ctx, ra, core.ResourcePending, "")
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf(
			"declined: after value(s) at %s are redacted -- the ledger holds a salted hash, not the real secret material, and ubx will never construct a live apply from it; use `ubx revert-plan` for this resource's manual reconciliation steps instead",
			strings.Join(paths, ", ")), core.ErrorTerminal)
	}

	lookup, haveLookup := lookupFor(p, m.Target)

	if hist.unresolved() {
		rcd.transition(ctx, ra, core.ResourcePending, "")
		if !haveLookup {
			return rcd.stopped(ctx, ra, hist, "no resolution.inputs lookup key recorded for this resource", core.ErrorTerminal)
		}
		substitutedMod, err := substituteModificationComputed(m, resultsByAddr)
		if err != nil {
			return rcd.stopped(ctx, ra, hist, fmt.Sprintf("resolve dependency output: %v", err), core.ErrorTerminal)
		}
		outcome := reconcileLoop(ctx, app, m.Target, lookup, substitutedMod, hist.lastSecrets, providerSource, providerConfig, rcd, ra, true)
		rcd.tally(outcome)
		return rcd.persist()
	}

	rcd.transition(ctx, ra, core.ResourcePending, "")

	if hist.attemptsInFlight >= maxApplyAttemptsPerResource {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("retry budget exhausted after %d attempt(s)", hist.attemptsInFlight), core.ErrorTerminal)
	}

	if err := core.VerifyFreshness(ctx, app, rcd.l, m.Target, providerSource, providerConfig, p); err != nil {
		if errors.Is(err, core.ErrStaleObservation) {
			rcd.recordErr(ctx, ra, err.Error(), core.ErrorTerminal)
		} else {
			rcd.recordErr(ctx, ra, err.Error(), core.ErrorRetryable)
		}
		rcd.tally(core.ResourceFailed)
		return rcd.persist()
	}

	if !haveLookup {
		return rcd.stopped(ctx, ra, hist, "no resolution.inputs lookup key recorded for this resource", core.ErrorTerminal)
	}

	read, observed, err := readPrior(ctx, app, rcd.l, m.Target, providerSource, providerConfig, lookup)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("read prior state: %v", err), core.ErrorRetryable)
	}
	observed, again, err := rcd.sendAgain(p, m, read, observed)
	if err != nil {
		return rcd.cannotSendAgain(ctx, ra, hist, err)
	}

	substitutedMod, err := substituteModificationComputed(m, resultsByAddr)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("resolve dependency output: %v", err), core.ErrorTerminal)
	}

	planned, err := core.ApplyAfter(observed, substitutedMod)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("construct planned state: %v", err), core.ErrorTerminal)
	}
	_, resourceSchemas, err := app.Schema(ctx)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("fetch schema: %v", err), core.ErrorRetryable)
	}

	uses, err := app.CheckApply(ctx, resourceSchemas[m.Target.Type], m.Target.Type, observed, planned)
	if err != nil {
		return rcd.neverSent(ctx, ra, hist, err)
	}
	secrets, err := rcd.checkAgain(ra, p, again, uses)
	if err != nil {
		return rcd.cannotSendAgain(ctx, ra, hist, err)
	}
	rcd.mutate(ra, func(ra *core.ResourceApply) { ra.Secrets = secrets })

	rcd.transition(ctx, ra, core.ResourceInFlight, "")
	if err := rcd.persist(); err != nil {
		return fmt.Errorf("persist in_flight: %w", err)
	}
	if debugDelayAfterInFlight > 0 {
		time.Sleep(debugDelayAfterInFlight)
	}

	result, freshLookup, applyErr := app.ApplyResourceChange(ctx, resourceSchemas[m.Target.Type], m.Target.Type, observed, planned, nil)

	if applyErr == nil {
		if debugDelayAfterApplySuccess > 0 {
			time.Sleep(debugDelayAfterApplySuccess)
		}
		rcd.mutate(ra, func(ra *core.ResourceApply) {
			ra.ProviderResult = result
			// UBI-238: mirrors the create path's own identical discipline
			// above (result, lookup, applyErr := ...; ra.Lookup = lookup
			// ...) -- a modify's own fresh ApplyResourceChange call already
			// computes a lookup from the real schema's Required attributes
			// (cli/stateadapter.go's own ApplyResourceChange), the same
			// mechanism create already relies on, but this call site
			// discarded it (result, _, applyErr := ...) instead of
			// recording it. Without this, LastLookup (core/fleet.go) keeps
			// returning whatever lookup create originally recorded,
			// forever -- correct only for a resource type whose provider-
			// required lookup is (or reduces to) a genuinely immutable id.
			// A type whose lookup includes an attribute a modify can
			// change (ubiquex-knowledge/records/retired/architecture.md's own "Lookup keys must be
			// derivable from immutable attributes" invariant, added
			// alongside this fix) accumulates a stale lookup after its
			// first successful modify, and every later freshness check
			// compares against it. Confirmed live, UBI-238: fake_widget's
			// own degenerate constant "id" forces its mutable "name" into
			// that role, and a second real modify failed with a spurious
			// stale-observation refusal until this fix.
			ra.Lookup = freshLookup
			if len(ra.Lookup) == 0 {
				ra.Lookup = core.DeriveLookupFromResult(result, nil)
			}
		})
		rcd.transition(ctx, ra, core.ResourceApplied, "")
		rcd.tally(core.ResourceApplied)
		return rcd.persist()
	}

	if notSent(applyErr) {
		return rcd.neverSent(ctx, ra, hist, applyErr)
	}

	// A diagnostic and a dead RPC both leave reality unknown, and a modify
	// can settle it: reconcileLoop reads the resource back through its own
	// already-recorded lookup key and compares against the target. A
	// provider that rejected the change reads back unchanged and records
	// failed, one read later than before. A provider that applied it and
	// then failed to tell us reads back changed and records applied, which
	// is the outcome that used to be unreachable (UBI-269).
	rcd.recordErr(ctx, ra, applyErr.Error(), applyErrorClassification(applyErr))
	rcd.transition(ctx, ra, core.ResourceUnknownPostTimeout, "")
	if err := rcd.persist(); err != nil {
		return err
	}
	outcome := reconcileLoop(ctx, app, m.Target, lookup, substitutedMod, secrets, providerSource, providerConfig, rcd, ra, false)
	rcd.tally(outcome)
	return rcd.persist()
}

// shipDestroyNode ships one delta.destroys entry within a change proposal
// -- ubiquex-knowledge/docs/engine/executor.md's "Amendment (UBI-30): shipping destroys." Three
// things distinguish this from shipCreate/shipModifyNode, all reused
// mechanisms extended rather than new ones invented:
//
//  1. A three-way freshness precheck, not binary: present-and-matching
//     (proceed), present-but-drifted (refuse -- the operator never
//     reviewed this exact state), or already-absent (short-circuit
//     straight to a terminal success, never reaching in_flight, never
//     calling ApplyResourceChange at all). Recorded as a Reconciliation
//     entry (ubiquex-knowledge/docs/engine/schema.md's "Reconciliation, reused" section) one step
//     earlier than Reconciliation's only prior use (post-timeout).
//  2. Wire mechanics: PriorState is the freshly re-read live state (never
//     the resolve-time delta.destroys[].state snapshot directly, which
//     may be stale by ship time); PlannedState is the literal JSON "null"
//     -- the real tfplugin convention for "destroy this," which
//     cli/stateadapter.go's own Config==PlannedState convention already
//     carries through with zero changes needed there.
//  3. A resource found gone is recorded with what that shows about ubx's
//     own call: OutcomeDestroyed, OutcomeAlreadyAbsent if ubx never made
//     one, or OutcomeGoneCauseUnknown. See goneLater.
//
// first is what checkDestroyTargets found at this target before the attempt
// applied anything, and ran the resources depending on it that this change
// has since run against the provider (dependentsRun). Destroying or
// changing one of those can change this target: destroying a policy
// attachment lowers its role's attachment count (UBI-63). So a difference
// is excused here, and recorded as excused, when the first check did not
// find it and something ran that can explain it. Any other difference is
// refused (UBI-341). A change somebody else makes between the first check
// and this read is refused if nothing ran, and otherwise looks the same as
// the change's own effect.
func shipDestroyNode(ctx context.Context, app Applier, providerSource string, providerConfig json.RawMessage, p *core.Proposal, entry core.DestroyEntry, ra *core.ResourceApply, hist resourceHistory, rcd *recorder, first destroyCheck, ran []string) error {
	lookup, expectedHash, haveTarget := destroyTargetFor(p, entry.Address)

	// Reconcile first if the last thing we know about this resource is
	// unresolved (in_flight/unknown_post_timeout/still_unknown from a
	// prior, possibly-crashed attempt) -- the same idempotency contract
	// creates/modifies already use: never a blind re-attempt on top of an
	// unresolved unknown. A destroy that reached in_flight in a prior
	// attempt skips straight here, never re-running its own precheck. That
	// attempt saw the resource there just before it asked, so one that is
	// gone now ends the destroy, whatever the reads since then said
	// (UBI-350): before, a read-back that got no answer left it
	// still_unknown in every later attempt.
	if hist.unresolved() {
		rcd.transition(ctx, ra, core.ResourcePending, "")
		if !haveTarget {
			return rcd.stopped(ctx, ra, hist, errNoDestroyLookup.Error(), core.ErrorTerminal)
		}
		outcome := reconcileDestroyLoop(ctx, app, entry.Address, lookup, providerSource, providerConfig, goneLater(hist), hist.lastApplyClaimedSuccess, rcd, ra)
		rcd.tally(outcome)
		return rcd.persist()
	}

	rcd.transition(ctx, ra, core.ResourcePending, "")

	if !haveTarget {
		return rcd.stopped(ctx, ra, hist, errNoDestroyLookup.Error(), core.ErrorTerminal)
	}

	read, observed, readErr := readPrior(ctx, app, rcd.l, entry.Address, providerSource, providerConfig, lookup)
	at := nowRFC3339()
	record := func(outcome, detail string) {
		rcd.mutate(ra, func(ra *core.ResourceApply) {
			ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: outcome, Detail: detail})
		})
	}
	if readErr != nil && errors.Is(readErr, core.ErrResourceUnreadable) {
		// Already absent -- a legitimate, low-friction terminal success,
		// never a refusal: there is nothing left to lose that the operator
		// didn't already implicitly ask to lose. Never reaches in_flight,
		// never calls ApplyResourceChange.
		detail, transition := "", "already absent before this attempt"
		if first.found == firstReadMatches || first.found == firstReadExcused {
			detail = "it was there when this attempt began, and gone before its own destroy"
			transition = "gone before its own destroy was attempted"
		}
		outcome := OutcomeAlreadyAbsent
		if hist.attemptsInFlight > 0 {
			// An earlier attempt asked for this destroy, and a read-back
			// then found the resource still there. The call may have taken
			// effect after that, so it is not gone from before this change.
			outcome, detail = OutcomeGoneCauseUnknown, "an earlier attempt tried to destroy it, and it was still there after that. It went later, by that attempt's call or by someone else's"
			transition = "gone before this attempt destroyed it"
		}
		record(outcome, detail)
		rcd.transition(ctx, ra, core.ResourceApplied, transition)
		rcd.tally(core.ResourceApplied)
		return rcd.persist()
	}
	// After the read, not before it: the budget is for destroy calls, and a
	// resource that is gone needs none (UBI-350).
	if hist.attemptsInFlight >= maxApplyAttemptsPerResource {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("retry budget exhausted after %d attempt(s)", hist.attemptsInFlight), core.ErrorTerminal)
	}
	if readErr != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("freshness recheck: %v", readErr), core.ErrorRetryable)
	}
	matches, diff := matchesApproved(ctx, app, entry, expectedHash, read.State, read.Hash)
	switch {
	case matches && len(diff) > 0:
		record(OutcomePresentMatches, "the provider writes these differently, with the same meaning: "+nameAttributes(diff))
	case matches:
		record(OutcomePresentMatches, "")
	case first.found == firstReadExcused:
		record(OutcomePresentDiffersExcused, fmt.Sprintf("differs from what was approved: %s. An earlier attempt ran %s, which can cause this. A change made by someone else since then would look the same",
			nameAttributes(diff), strings.Join(ran, ", ")))
	case first.found == firstReadMatches && len(ran) > 0:
		record(OutcomePresentDiffersExcused, fmt.Sprintf("differs from what was approved: %s. It matched when this attempt began, and this change ran %s, which can cause this. A change made by someone else since then would look the same",
			nameAttributes(diff), strings.Join(ran, ", ")))
	default:
		record(OutcomePresentDrifted, "differs from what was approved: "+nameAttributes(diff))
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("not destroyed: it is not what was approved for destruction any more (%s), and that changed after this attempt began. %s",
			nameAttributes(diff), destroyAgainAdvice), core.ErrorTerminal)
	}

	_, resourceSchemas, err := app.Schema(ctx)
	if err != nil {
		return rcd.stopped(ctx, ra, hist, fmt.Sprintf("fetch schema: %v", err), core.ErrorRetryable)
	}

	// A real PlanResourceChange call, unconditionally, before the risky
	// Apply -- UBI-30's own correction to this section's original design.
	// Verified empirically (ubiquex-knowledge/docs/engine/executor.md's own amendment), not assumed
	// safe: skipping this (PlannedState="null", PlannedPrivate left empty)
	// silently no-ops against a real, complex SDKv2 provider -- it reports
	// success without actually deleting anything, because the provider's
	// internal shim needs the real PlannedPrivate bytes only a genuine
	// Plan call produces to recognize this as a destroy at all. Plan
	// itself is read-only by protocol contract (a real `terraform plan`
	// never mutates infrastructure), so this runs BEFORE the in_flight
	// transition below -- a Plan failure means the risky call never
	// happens at all, and the resource correctly never leaves `pending`.
	_, plannedPrivate, planErr := app.PlanResourceChange(ctx, resourceSchemas[entry.Address.Type], entry.Address.Type, observed, json.RawMessage("null"))
	if planErr != nil {
		var terminal *TerminalError
		if errors.As(planErr, &terminal) {
			rcd.recordErr(ctx, ra, terminal.Error(), core.ErrorTerminal)
		} else {
			rcd.recordErr(ctx, ra, planErr.Error(), core.ErrorRetryable)
		}
		rcd.tally(core.ResourceFailed)
		return rcd.persist()
	}

	// THE invariant (ubiquex-knowledge/docs/engine/executor.md): in_flight is durably persisted
	// before the risky ApplyResourceChange call, never after.
	rcd.transition(ctx, ra, core.ResourceInFlight, "")
	if err := rcd.persist(); err != nil {
		return fmt.Errorf("persist in_flight: %w", err)
	}
	if debugDelayAfterInFlight > 0 {
		time.Sleep(debugDelayAfterInFlight)
	}

	// PlannedState (and, per cli/stateadapter.go's own Config==PlannedState
	// convention, Config too) is the literal JSON "null" -- the real
	// tfplugin signal for "destroy this," PriorState non-null (ubiquex-knowledge/docs/engine/executor.md's
	// own amendment). plannedPrivate is threaded straight from the
	// PlanResourceChange call above, opaque, never inspected here.
	_, _, applyErr := app.ApplyResourceChange(ctx, resourceSchemas[entry.Address.Type], entry.Address.Type, observed, json.RawMessage("null"), plannedPrivate)

	if applyErr == nil {
		if debugDelayAfterApplySuccess > 0 {
			time.Sleep(debugDelayAfterApplySuccess)
		}
		// UBI-44: a clean ApplyResourceChange response is never sufficient
		// on its own -- found live, against a real google_pubsub_topic,
		// against real GCP: the provider returned this exact shape (no
		// error, a genuine top-level null NewState) while Cloud Audit Logs
		// showed zero DeleteTopic calls ever made. The same mandatory
		// post-destroy read-back an ambiguous Apply result already
		// required (below) now runs unconditionally here too -- the read-
		// back earns the destroyed verdict; the provider's own reported
		// success never does, by itself. applyClaimedSuccess=true lets
		// reconcileDestroyLoop distinguish "the provider actively lied"
		// from "the RPC itself was merely ambiguous" in what it records.
		rcd.transition(ctx, ra, core.ResourceUnknownPostTimeout, "provider reported a successful destroy -- verifying via a post-destroy read-back before recording it as destroyed")
		if err := rcd.persist(); err != nil {
			return err
		}
		outcome := reconcileDestroyLoop(ctx, app, entry.Address, lookup, providerSource, providerConfig, core.ReconciliationAttempt{Outcome: OutcomeDestroyed}, true, rcd, ra)
		rcd.tally(outcome)
		return rcd.persist()
	}

	if notSent(applyErr) {
		return rcd.neverSent(ctx, ra, hist, applyErr)
	}

	// This branch used to short-circuit a structured ERROR diagnostic
	// straight to failed, on the stated reasoning that "a real, structured
	// ERROR diagnostic is the provider's own honest negative answer" and
	// that UBI-44's asymmetry "is specifically about trusting a rosy
	// answer, not a downbeat one". UBI-269 reverses that: a downbeat answer
	// is no more a report about reality than a rosy one. UBI-44 found a
	// provider reporting a destroy it never performed; the same provider
	// is equally capable of reporting a failure for a destroy it did
	// perform, or of failing after the delete call landed. The read-back
	// earns the verdict either way, which is what UBI-44 actually
	// established.
	//
	// applyClaimedSuccess is false here, unchanged: the provider did not
	// claim success, so a resource that reads back absent is an ordinary
	// destroy that landed despite the error, not the active lie UBI-44
	// records separately.
	rcd.recordErr(ctx, ra, applyErr.Error(), applyErrorClassification(applyErr))
	rcd.transition(ctx, ra, core.ResourceUnknownPostTimeout, "")
	if err := rcd.persist(); err != nil {
		return err
	}
	outcome := reconcileDestroyLoop(ctx, app, entry.Address, lookup, providerSource, providerConfig, core.ReconciliationAttempt{Outcome: OutcomeDestroyed}, false, rcd, ra)
	rcd.tally(outcome)
	return rcd.persist()
}

// goneLater is what a later attempt records when it finds a resource gone
// whose destroy an earlier one asked for without learning the result. That
// it is gone finishes the destroy. Whether ubx's call did it is another
// question, and the record must not answer it with more than is known:
//
//   - The provider reported success, and now the resource is gone. That is
//     OutcomeDestroyed, as it is within one attempt.
//   - Nothing was read after the call, because the process died. The
//     resource was there just before, and that is OutcomeDestroyed
//     (ubiquex-knowledge/records/destroys-adversarial.md, row 3), with a Detail that
//     says it is not proved.
//   - Reads since then got no answer. The provider confirmed nothing, and
//     time has passed in which someone may have removed what looked stuck.
//     That is OutcomeGoneCauseUnknown.
func goneLater(hist resourceHistory) core.ReconciliationAttempt {
	switch {
	case hist.lastApplyClaimedSuccess:
		return core.ReconciliationAttempt{Outcome: OutcomeDestroyed}
	case hist.lastReconciliationOutcome == OutcomePresentMatches || hist.lastReconciliationOutcome == OutcomePresentDiffersExcused:
		return core.ReconciliationAttempt{Outcome: OutcomeDestroyed,
			Detail: "the attempt that was destroying it was interrupted before it learned the result. It was there just before that and is gone now, which does not prove that ubx's call removed it"}
	}
	return core.ReconciliationAttempt{Outcome: OutcomeGoneCauseUnknown,
		Detail: "an earlier attempt asked the provider to destroy it, and never learned the result. It is gone now, by that call or by someone else's"}
}

// reconcileDestroyLoop repeatedly reads addr's live state (reconcile-by-query)
// -- universally now (UBI-44), not just after an ambiguous Apply result --
// up to len(eventualConsistencyBackoffSchedule) times, distinguishing
// a destroy that landed from one that did not, per
// ubiquex-knowledge/docs/engine/executor.md's own amendment:
//
//   - A not-found read (core.ErrResourceUnreadable) ends the destroy, and
//     records gone. Every caller has asked the provider for the destroy,
//     in this attempt or an earlier one, right after seeing the resource
//     there.
//   - A successful read (the target is still reachable) resolves "failed"
//     -- presence itself, not a specific attribute's old value, is what
//     proves the call never landed (unlike a modify's reconciliation,
//     which compares specific before/after dot-paths). If the provider
//     had itself claimed success (applyClaimedSuccess), this is recorded
//     as "provider_reported_success_but_present" instead of a plain
//     "failed" -- a materially more serious finding (the provider lied),
//     not an ordinary ambiguous-RPC failure.
//   - Any other read failure is inconclusive, retried per
//     eventualConsistencyBackoffSchedule.
//
// Exhausting the budget without a conclusive answer resolves
// still_unknown. Every attempt is appended to ra.Reconciliation; the final
// transition is always recorded before returning.
// applyClaimedSuccess (UBI-44) distinguishes, purely in what gets recorded,
// why this loop is running at all: true means ApplyResourceChange itself
// reported success (ubiquex-knowledge/docs/engine/executor.md's own amendment -- a clean response is
// never sufficient by itself, so this read-back is what actually earns the
// destroyed verdict); false means the RPC was merely ambiguous (a
// retryable error, or a resumed unresolved state folded from history). Both
// still resolve identically on a genuine not-found read (gone) or an
// exhausted budget (still_unknown) -- only the "still present" case's own
// wording differs, since "the provider actively lied" is a materially more
// serious finding than "the RPC hiccuped and we're not sure."
func reconcileDestroyLoop(ctx context.Context, app Applier, addr core.Address, lookup json.RawMessage, providerSource string, providerConfig json.RawMessage, gone core.ReconciliationAttempt, applyClaimedSuccess bool, rcd *recorder, ra *core.ResourceApply) core.ResourceState {
	for attempt := 0; attempt < len(eventualConsistencyBackoffSchedule); attempt++ {
		// ubiquex-knowledge/records/retired/cli-output-spec.md's own mandatory narration line: a
		// provider that already claimed success (the common, honest case
		// this backoff schedule exists for -- real eventual-consistency
		// lag, not a lie) gets the exact phrasing the spec names; any
		// other reconcile reason still narrates, just without implying a
		// claim that was never made.
		detail := "verifying via read-back"
		if applyClaimedSuccess {
			detail = "provider reported success -- verifying via read-back"
		}
		emitProgress(ctx, ProgressEvent{
			Address: addr.String(), Kind: "reconcile_attempt",
			Attempt: attempt + 1, Total: len(eventualConsistencyBackoffSchedule),
			Detail: detail,
		})
		// With the lookup alone, not the recorded state: a provider that
		// answers with what it was sent would make a resource that is gone
		// look present (UBI-355).
		_, err := core.ReadAndFingerprint(ctx, app, nil, addr, providerSource, providerConfig, lookup)
		at := nowRFC3339()
		switch {
		case err != nil && errors.Is(err, core.ErrResourceUnreadable):
			gone.At = at
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, gone)
			})
			rcd.transition(ctx, ra, core.ResourceApplied, "confirmed by reconciliation")
			return core.ResourceApplied
		case err != nil:
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: "inconclusive", Detail: err.Error()})
			})
		default:
			if !applyClaimedSuccess {
				// Unchanged: an ambiguous RPC result plus a present read is
				// immediately conclusive -- presence itself proves the call
				// never landed, no reason to wait further.
				rcd.mutate(ra, func(ra *core.ResourceApply) {
					ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: at, Outcome: "failed"})
				})
				rcd.transition(ctx, ra, core.ResourceFailed, "confirmed by reconciliation: destroy never landed")
				return core.ResourceFailed
			}
			// UBI-42/44: the provider itself claimed success, so a present
			// read isn't immediately conclusive the way it is above -- real
			// eventual-consistency lag (SQS's own ~60s figure) can look
			// identical to a lie until the budget's own tail is reached.
			// Only the final attempt, still present, earns the definitive
			// "the provider lied" verdict; every earlier one just retries.
			if attempt == len(eventualConsistencyBackoffSchedule)-1 {
				detail := "the provider reported a successful destroy, but a post-destroy read-back found the resource still present after the full retry budget -- the delete never actually happened"
				rcd.mutate(ra, func(ra *core.ResourceApply) {
					ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{
						At: at, Outcome: "provider_reported_success_but_present",
						Detail: detail,
					})
				})
				// Unlike the ambiguous-RPC path (whose own recordError already
				// ran in shipDestroyNode before this loop), Apply itself
				// reported no error here -- record one now, so ubx ship's
				// human report (printShipReport) shows *why*, not just "failed"
				// with nothing underneath it.
				rcd.recordErr(ctx, ra, detail, core.ErrorTerminal)
				rcd.transition(ctx, ra, core.ResourceFailed, "provider reported success but a post-destroy read-back found the resource still present")
				return core.ResourceFailed
			}
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{
					At: at, Outcome: "inconclusive",
					Detail: "still present after a reported successful destroy -- retrying to allow for real propagation lag before concluding the provider's claim was false",
				})
			})
		}
		time.Sleep(eventualConsistencyBackoffSchedule[attempt])
	}
	rcd.transition(ctx, ra, core.ResourceStillUnknown, "reconciliation exhausted its retry budget without a conclusive answer")
	return core.ResourceStillUnknown
}

// destroyTargetFor looks up entry's own resolution.inputs["destroy_target"]
// -- the lookup key and observed_hash core.Validate already requires be
// present for every delta.destroys entry (ubiquex-knowledge/docs/engine/schema.md's "Amendment:
// destroys"), never derived at need-time.
func destroyTargetFor(p *core.Proposal, addr core.Address) (lookup json.RawMessage, observedHash string, ok bool) {
	target := addr.String()
	for _, in := range p.Resolution.Inputs {
		if in.Kind == "destroy_target" && in.Resource == target {
			return in.Lookup, in.ObservedHash, len(in.Lookup) > 0
		}
	}
	return nil, "", false
}

// lookupFor is the lookup p planned for the resource at addr, from the
// input core.VerifyFreshness checks. A data source p read at the same
// address does not supply it (UBI-339).
func lookupFor(p *core.Proposal, addr core.Address) (json.RawMessage, bool) {
	in, _ := p.ResourceInput(addr)
	return in.Lookup, len(in.Lookup) > 0
}

// redactedAfterPaths returns every dot-path in mod.After whose value is a
// $redacted marker (core.IsRedactedValue) -- sorted, for a deterministic
// error message. A drift_revert whose restore target is itself redacted
// can never be shipped automatically (ubiquex-knowledge/docs/engine/executor.md, ubiquex-knowledge/docs/engine/schema.md's
// apply-record amendment): the ledger never held the real material to
// begin with.
//
// It uses core.RedactedPathsIn, the same detector a create's config goes
// through (redactedConfigPaths) and the resolver refuses with at plan
// time, so a marker in an array or inside a JSON-encoded string is
// declined here too (UBI-330).
func redactedAfterPaths(mod core.Modification) []string {
	return core.RedactedPathsIn(mod.After)
}

// redactedConfigPaths is redactedAfterPaths for a create: every path in
// its planned config that is, or holds, a $redacted marker (UBI-330).
// Before this, only modifies were checked, so a create whose config had
// a fingerprint in it, put there by a $cross or $ref to a sensitive
// attribute or written in by hand, was sent to the provider as though
// the fingerprint were the value.
func redactedConfigPaths(planned json.RawMessage) []string {
	return core.RedactedPaths(planned)
}

func recordTransition(ctx context.Context, ra *core.ResourceApply, state core.ResourceState, detail string) {
	ra.Transitions = append(ra.Transitions, core.Transition{State: state, At: nowRFC3339(), Detail: detail})
	emitProgress(ctx, ProgressEvent{Address: ra.Address.String(), Kind: "transition", State: string(state), Detail: detail})
}

func recordError(ctx context.Context, ra *core.ResourceApply, message string, class core.ErrorClassification) {
	ra.Errors = append(ra.Errors, core.ErrorRecord{At: nowRFC3339(), Message: message, Classification: class})
	emitProgress(ctx, ProgressEvent{Address: ra.Address.String(), Kind: "error", Detail: message})
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// validateChangeEdges refuses a proposal whose dependency edges name an
// address the proposal does not carry.
//
// One real way to reach this: an unchanged dependency that produces no
// delta entry, while a dependent still carries the edge and the
// $computed marker pointing at it (UBI-267). There may be others, and
// the point of this check is that any of them gets a sentence naming
// the resource and the dependency instead of a stack trace.
func validateChangeEdges(byAddr map[string]*changeNode) error {
	keys := make([]string, 0, len(byAddr))
	for k := range byAddr {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, dep := range byAddr[k].dependsOn {
			if _, ok := byAddr[dep]; !ok {
				return fmt.Errorf("%w: %s depends on %s, which this proposal does not create, change or terminate",
					ErrDanglingDependency, k, dep)
			}
		}
	}
	return nil
}

// ValidateChangeGraph reports whether p's own delta forms a shippable
// dependency graph, without launching anything or touching a ledger.
//
// Exported for one caller: `ubx ship`'s own preflight, which runs it
// BEFORE the signing moment. A graph this cannot build is a proposal
// that cannot ship, and discovering that after acceptance leaves an
// accepted-but-unshippable record in an append-only ledger that nothing
// can retract. That is the same ordering already fixed once for the
// provider route (cli/ship.go's own preflightProviderRoute), applied to
// the other thing ship needs before it can do anything.
func ValidateChangeGraph(p *core.Proposal) error {
	if p == nil || p.Kind != core.KindChange {
		return nil
	}
	_, err := changeNodesOf(p)
	return err
}
