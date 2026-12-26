package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// --- fake Applier -----------------------------------------------------

// fakeApplier is a hermetic, in-memory Applier: resources are keyed by
// their own "id" attribute (present in every observed/planned state this
// test package constructs), never by argument threading, mirroring how a
// real tfplugin provider identifies a resource from within its own state
// rather than a side-channel parameter.
type fakeApplier struct {
	mu             sync.Mutex
	resources      map[string]json.RawMessage
	scripts        map[string][]applyStep
	createCounter  int
	createScripts  map[string][]applyStep   // keyed by a create's own "value" field -- no id exists yet at script time to key by, unlike scripts above
	readsRemaining map[string]int           // UBI-44/42: id -> ReadResource calls remaining before it reports absent, for scriptDelayedAbsence
	applyDelays    map[string]time.Duration // UBI-67: a create's own "value" field -> artificial delay, for scriptApplyDelay

	// UBI-253: an apply barrier. Every create blocks inside
	// ApplyResourceChange until barrierN of them are simultaneously in
	// flight, which is a direct proof of overlap rather than an
	// inference from elapsed time. See scriptApplyBarrier.
	barrierN       int
	barrierArrived int
	barrierReady   chan struct{}
	barrierTimeout time.Duration

	// UBI-269: how many times ApplyResourceChange was called per address.
	// A terminal error no longer short-circuits to failed; it is
	// reconciled like any other ambiguous result. Reconciliation only ever
	// READS, so "terminal is never retried" must still hold, and after
	// this change that is no longer implied by the resulting state. This
	// counts the side-effecting call directly rather than inferring it.
	applyCalls map[string]int

	unsendable error // UBI-350: see CheckApply
}

// applyCallsFor reports how many ApplyResourceChange calls this fixture
// received carrying the given "id"/"value" key.
func (f *fakeApplier) applyCallsFor(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applyCalls[key]
}

// scriptApplyBarrier makes every subsequent create block inside
// ApplyResourceChange until n of them are in flight at the same moment.
//
// This is how concurrency is asserted here, replacing a wall-clock
// bound on the whole ship (UBI-253). The two are not equivalent. A
// timing bound infers overlap from how long something took, so it
// competes with every other thing the machine is doing, and its
// passing and failing populations eventually overlap: UBI-253's five
// real failures ranged from 0.457s to 2.17s against a 450ms bound, two
// of them within 70ms of it, so no threshold separated a concurrent
// run from a serial one any more.
//
// A barrier has no threshold to separate. n applies either are in
// flight together or they are not: a serial scheduler runs the first
// apply, which then waits for companions that by construction cannot
// start, so it fails with that exact statement instead of with a
// number that needs interpreting. A concurrent one releases as soon as
// the nth arrives, which is also why this makes the test faster rather
// than slower.
func (f *fakeApplier) scriptApplyBarrier(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.barrierN = n
	f.barrierArrived = 0
	f.barrierReady = make(chan struct{})
	f.barrierTimeout = defaultBarrierTimeout
}

// barrierWait is the arrival half of scriptApplyBarrier, called by a
// create before it does anything else.
//
// The timeout exists only so a genuinely serial scheduler reports a
// failure rather than hanging until the whole `go test` binary is
// killed. It is not a timing assertion: it is never approached by a
// passing run, which releases the instant the last arrival lands, and
// no passing run gets closer to it as the machine gets busier.
func (f *fakeApplier) barrierWait() error {
	f.mu.Lock()
	if f.barrierN == 0 {
		f.mu.Unlock()
		return nil
	}
	f.barrierArrived++
	if f.barrierArrived == f.barrierN {
		close(f.barrierReady)
	}
	ready, want, timeout := f.barrierReady, f.barrierN, f.barrierTimeout
	f.mu.Unlock()

	select {
	case <-ready:
		return nil
	case <-time.After(timeout):
		f.mu.Lock()
		got := f.barrierArrived
		f.mu.Unlock()
		return fmt.Errorf("fake: apply barrier: only %d of %d applies were ever in flight at once -- independent nodes are not running concurrently", got, want)
	}
}

// defaultBarrierTimeout is the give-up point for a scheduler that never
// runs two nodes at once. Deliberately far larger than any real run
// needs, because it is the failure path and nothing else. Overridable
// on the fixture so the test that proves the barrier DETECTS a serial
// scheduler does not have to wait it out.
const defaultBarrierTimeout = 30 * time.Second

type applyStep struct {
	err                 error           // if set, ApplyResourceChange returns this error
	landsAs             json.RawMessage // modify/create: if set, the resource's live state is mutated to this value as a side effect, even though err is also returned -- simulates a provider that committed the change server-side despite the RPC itself failing/timing out
	destroyLanded       bool            // destroy (UBI-30): if true, the resource is actually deleted server-side as a side effect, even though err is also returned -- the destroy-specific counterpart to landsAs (a destroy has no "value" to land as, only gone-or-not)
	lyingDestroy        bool            // destroy (UBI-44): if true, ApplyResourceChange reports a clean success (nil error, the correct "null" NewState) while the resource stays present -- the exact shape found live against a real google_pubsub_topic: no error, no diagnostics, and nothing actually deleted.
	delayedAbsenceReads int             // destroy (UBI-42): if > 0, ApplyResourceChange reports a clean success and the destroy genuinely lands eventually, but the resource keeps reading back present for exactly this many further ReadResource calls first -- a real, bounded eventual-consistency lag, distinct from lyingDestroy's permanent lie.
}

func newFakeApplier() *fakeApplier {
	return &fakeApplier{resources: map[string]json.RawMessage{}, scripts: map[string][]applyStep{}}
}

func (f *fakeApplier) Schema(ctx context.Context) (any, map[string]any, error) {
	// "fake_attachment" (UBI-63 session 3) exists solely to model a real,
	// live finding: a same-batch dependent resource's own apply having a
	// factual side effect on an earlier resource's observable state (a
	// role_policy_attachment mutating its role/policy's own
	// attachment_count/managed_policy_arns) -- see this type's own
	// ApplyResourceChange handling below.
	return struct{}{}, map[string]any{"fake_widget": struct{}{}, "fake_attachment": struct{}{}}, nil
}

func (f *fakeApplier) Configure(ctx context.Context, providerSchema any, config json.RawMessage) error {
	return nil
}

func (f *fakeApplier) ReadResource(ctx context.Context, resourceSchema any, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := extractID(currentState)
	if !ok {
		return nil, fmt.Errorf("fake: currentState has no id: %s", currentState)
	}
	// UBI-44/42: genuine, bounded eventual-consistency lag -- the resource
	// stays observably present for a fixed number of reads after its own
	// destroy landed, then reports absent, simulating a real cloud
	// provider's own deletion-visibility window (SQS's own ~60s figure,
	// UBI-30) rather than an instantaneous, always-consistent fake.
	if remaining, scripted := f.readsRemaining[id]; scripted {
		if remaining > 0 {
			f.readsRemaining[id] = remaining - 1
		} else {
			delete(f.readsRemaining, id)
			delete(f.resources, id)
		}
	}
	state, ok := f.resources[id]
	if !ok {
		return nil, nil
	}
	cp := make(json.RawMessage, len(state))
	copy(cp, state)
	return cp, nil
}

// PlanResourceChange satisfies executor.Applier (UBI-30, ubiquex-knowledge/docs/engine/executor.md's
// own correction). The fake never needs real diff-tracking -- it has no
// internal SDKv2 shim to fool the way a real provider's own Delete
// function needs a genuine Plan to recognize a destroy -- but returns a
// fixed, non-empty plannedPrivate marker so ApplyResourceChange's own
// destroy branch below can assert it was actually threaded through,
// proving shipDestroyNode really calls this first rather than skipping
// straight to Apply (the exact regression UBI-30's own live AWS finale
// found: skipping Plan silently no-ops a real destroy).
func (f *fakeApplier) PlanResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, proposedNewState json.RawMessage) (json.RawMessage, []byte, error) {
	return proposedNewState, []byte("fake-planned-private"), nil
}

// CheckApply satisfies executor.Applier (UBI-350). unsendable, if set, is
// what is wrong with every request.
func (f *fakeApplier) CheckApply(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage) (map[string]core.SecretUse, error) {
	return nil, f.unsendable
}

func (f *fakeApplier) ApplyResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage, plannedPrivate []byte) (json.RawMessage, json.RawMessage, error) {
	// Counted first, before any scripted delay/barrier/error path can
	// return early, so the count is of calls RECEIVED rather than calls
	// that got as far as doing something.
	f.countApply(priorState, plannedState)

	// UBI-67: an artificial, scripted delay -- deliberately BEFORE the
	// lock below (and before any of this fake's own internal state is
	// touched), so N concurrent creates each carrying their own delay
	// genuinely overlap in real wall-clock time rather than serializing
	// behind this fixture's own bookkeeping mutex. Real provider I/O
	// (a real gRPC ApplyResourceChange call) has exactly this shape --
	// slow, but never holding any of ubx's own locks while slow.
	if string(plannedState) != "null" {
		// UBI-253: the barrier, like the delay below, is entered before
		// any of this fixture's own lock is held, for the same reason:
		// N concurrent creates have to genuinely overlap rather than
		// serialize behind the bookkeeping mutex.
		if err := f.barrierWait(); err != nil {
			return nil, nil, err
		}
		var probe map[string]interface{}
		if err := json.Unmarshal(plannedState, &probe); err == nil {
			if v, _ := probe["value"].(string); v != "" {
				f.mu.Lock()
				d := f.applyDelays[v]
				f.mu.Unlock()
				if d > 0 {
					time.Sleep(d)
				}
			}
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// A destroy (UBI-30, ubiquex-knowledge/docs/engine/executor.md's own amendment): PlannedState is
	// the literal JSON "null" ship.go's shipDestroyNode constructs,
	// PriorState the real, non-null, freshly re-read state -- the mirror
	// image of a genuine create's PriorState=="null" convention above.
	// Checked before the create/modify id-extraction path below, since a
	// destroy's PlannedState has no "id" to extract at all.
	if string(plannedState) == "null" {
		if len(plannedPrivate) == 0 {
			return nil, nil, fmt.Errorf("fake: destroy called without plannedPrivate -- shipDestroyNode must call PlanResourceChange first (UBI-30)")
		}
		id, ok := extractID(priorState)
		if !ok {
			return nil, nil, fmt.Errorf("fake: destroy priorState has no id: %s", priorState)
		}
		if steps, ok := f.scripts[id]; ok && len(steps) > 0 {
			step := steps[0]
			f.scripts[id] = steps[1:]
			if step.lyingDestroy {
				// UBI-44: reports the identical clean-success shape a
				// genuine destroy produces (nil error, literal "null"
				// NewState) but never actually removes the resource --
				// the exact response the real google_pubsub_topic gave.
				return json.RawMessage("null"), nil, nil
			}
			if step.delayedAbsenceReads > 0 {
				// UBI-42: a genuine destroy, eventually -- but resources[id]
				// is deliberately NOT deleted here; ReadResource's own
				// countdown (below) is what removes it, after the scripted
				// number of reads, simulating real deletion-visibility lag
				// rather than an instantaneous fake.
				if f.readsRemaining == nil {
					f.readsRemaining = map[string]int{}
				}
				f.readsRemaining[id] = step.delayedAbsenceReads
				return json.RawMessage("null"), nil, nil
			}
			if step.destroyLanded {
				delete(f.resources, id)
			}
			if step.err != nil {
				return nil, nil, step.err
			}
		}
		// UBI-63 session 6: the destroy-side mirror of fake_attachment's
		// own create-side cross-effect above -- destroying the
		// attachment reverts the referenced role/policy's
		// attachment_count back down, the real fallout
		// the first check and dependentsRun exist to
		// tolerate on whichever of them ships (and gets its own
		// freshness precheck re-run) AFTER this attachment already did.
		if typeName == "fake_attachment" {
			var attach map[string]interface{}
			if err := json.Unmarshal(priorState, &attach); err == nil {
				for _, refField := range []string{"role_id", "policy_id"} {
					refID, _ := attach[refField].(string)
					if refID == "" {
						continue
					}
					if refState, ok := f.resources[refID]; ok {
						var ref map[string]interface{}
						if err := json.Unmarshal(refState, &ref); err == nil {
							ref["attachment_count"] = 0
							if b, err := json.Marshal(ref); err == nil {
								f.resources[refID] = b
							}
						}
					}
				}
			}
		}
		delete(f.resources, id)
		return json.RawMessage("null"), nil, nil
	}

	id, ok := extractID(plannedState)
	if !ok {
		// A genuine from-scratch create (UBI-27, ubiquex-knowledge/docs/engine/executor.md's own
		// amendment): PriorState is the literal JSON "null" ship.go's
		// shipCreate constructs, and the resolved config has no "id" at
		// all (never referenced by anything, so core/resolver never
		// marked it $computed). Assign one, the same role a real
		// provider's Apply plays once handed a genuine Unknown
		// (provider/ctyvalue.go's encodeUnknownAwareDynamicValue) --
		// never for a modify, where a missing id is a real bug, not a
		// create, hence the priorState check.
		if string(priorState) != "null" {
			return nil, nil, fmt.Errorf("fake: plannedState has no id: %s", plannedState)
		}
		var m map[string]interface{}
		if err := json.Unmarshal(plannedState, &m); err != nil {
			return nil, nil, fmt.Errorf("fake: decode plannedState: %w", err)
		}
		if v, _ := m["value"].(string); v != "" {
			if steps, ok := f.createScripts[v]; ok && len(steps) > 0 {
				step := steps[0]
				f.createScripts[v] = steps[1:]
				// UBI-269: landsAs on a CREATE step means the resource is
				// really created server-side and the call still returns an
				// error, which is the exact shape of the real incident: CCAPI
				// created the SQS queue, the provider then failed to encode
				// its own response, and ubx saw only the diagnostic. The id
				// is assigned here rather than below because the resource
				// exists from the provider's point of view before the error
				// is returned, and this fixture is standing in for the
				// provider.
				if step.landsAs != nil {
					f.createCounter++
					landedID := fmt.Sprintf("created-%d", f.createCounter)
					var landed map[string]interface{}
					if err := json.Unmarshal(step.landsAs, &landed); err == nil {
						landed["id"] = landedID
						if b, err := json.Marshal(landed); err == nil {
							f.resources[landedID] = b
						}
					}
				}
				if step.err != nil {
					return nil, nil, step.err
				}
			}
		}
		f.createCounter++
		id = fmt.Sprintf("created-%d", f.createCounter)
		m["id"] = id
		b, err := json.Marshal(m)
		if err != nil {
			return nil, nil, err
		}
		plannedState = b
	}
	if steps, ok := f.scripts[id]; ok && len(steps) > 0 {
		step := steps[0]
		f.scripts[id] = steps[1:]
		if step.landsAs != nil {
			f.resources[id] = step.landsAs
		}
		if step.err != nil {
			return nil, nil, step.err
		}
	}
	f.resources[id] = plannedState

	// UBI-63 session 3: fake_attachment models a real, live finding --
	// this create's own apply has a factual side effect on ANOTHER
	// resource in the same batch (a role_policy_attachment mutating its
	// own role's attachment_count, read back on the role's NEXT
	// ReadResource, even though the role's own apply-time snapshot was
	// taken before this attachment ever existed). "role_id"/"policy_id"
	// (session 6: extended to the policy side too, mirroring a real
	// aws_iam_role_policy_attachment's own effect on BOTH ends) are
	// populated via the normal $computed substitution path
	// (substituteComputed), exactly like a real IAM policy document
	// naming a sibling's ARN -- this fixture never needs to know that
	// happened, only that plannedState now carries the referenced
	// role/policy's real id.
	if typeName == "fake_attachment" {
		var attach map[string]interface{}
		if err := json.Unmarshal(plannedState, &attach); err == nil {
			for _, refField := range []string{"role_id", "policy_id"} {
				refID, _ := attach[refField].(string)
				if refID == "" {
					continue
				}
				if refState, ok := f.resources[refID]; ok {
					var ref map[string]interface{}
					if err := json.Unmarshal(refState, &ref); err == nil {
						ref["attachment_count"] = 1
						if b, err := json.Marshal(ref); err == nil {
							f.resources[refID] = b
						}
					}
				}
			}
		}
	}

	return plannedState, nil, nil
}

func (f *fakeApplier) setState(id string, state json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resources[id] = state
}

// deleteState removes id's live state, as if it had already been destroyed
// out-of-band before ubx ever attempted anything -- UBI-30's "destroy of an
// already-absent resource" row, and the "landed before ubx got to check"
// half of the crash rows below.
func (f *fakeApplier) deleteState(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.resources, id)
}

// scriptDestroyOutcome schedules the next ApplyResourceChange call for a
// destroy of id to return err while EITHER actually deleting the resource
// server-side (destroyLanded=true, simulating a timeout where the destroy
// actually landed) OR leaving it untouched (destroyLanded=false, simulating
// one where it didn't) -- ubiquex-knowledge/records/destroys-adversarial.md's own two timeout
// rows, the destroy-specific counterpart to scriptApplyTimeoutButLanded.
func (f *fakeApplier) scriptDestroyOutcome(id string, err error, destroyLanded bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = append(f.scripts[id], applyStep{err: err, destroyLanded: destroyLanded})
}

// scriptLyingDestroy (UBI-44) schedules the next ApplyResourceChange call
// for a destroy of id to report a clean success -- nil error, the correct
// literal "null" NewState, indistinguishable at the wire-protocol level
// from a genuine destroy -- while never actually removing the resource.
// This is the fixture-level reproduction of what a real
// google_pubsub_topic destroy did against real GCP: no error, no
// diagnostics, and zero real DeleteTopic calls (confirmed via Cloud Audit
// Logs). Proves shipDestroyNode's own universal post-destroy read-back
// (ubiquex-knowledge/docs/engine/executor.md's UBI-44 amendment) catches a lie a provider's own
// response gives no other signal of.
func (f *fakeApplier) scriptLyingDestroy(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = append(f.scripts[id], applyStep{lyingDestroy: true})
}

// scriptDelayedAbsence (UBI-42) schedules the next ApplyResourceChange call
// for a destroy of id to report a clean success and genuinely land, but
// keep reading back present for exactly readsBeforeAbsent further
// ReadResource calls first -- simulating a real cloud provider's own
// bounded deletion-visibility lag (SQS's own ~60-second figure, UBI-30)
// rather than an always-instantly-consistent fake. Proves the new
// eventualConsistencyBackoffSchedule (UBI-42) reaches a genuinely
// slow-but-real absence instead of giving up too soon.
func (f *fakeApplier) scriptDelayedAbsence(id string, readsBeforeAbsent int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = append(f.scripts[id], applyStep{delayedAbsenceReads: readsBeforeAbsent})
}

func (f *fakeApplier) scriptApplyError(id string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = append(f.scripts[id], applyStep{err: err})
}

// scriptCreateFailure schedules the next ApplyResourceChange call for a
// CREATE whose resolved config's own "value" field equals value to
// return err instead -- a create has no id yet at script-time, so this is
// keyed by content instead, the same role scriptApplyError plays for an
// already-identified (modify) resource.
func (f *fakeApplier) scriptCreateFailure(value string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createScripts == nil {
		f.createScripts = map[string][]applyStep{}
	}
	f.createScripts[value] = append(f.createScripts[value], applyStep{err: err})
}

// scriptApplyDelay makes any create whose resolved config carries
// {"value": value} sleep for d at the very start of its own
// ApplyResourceChange call (UBI-67) -- used to force genuinely staggered
// completion timing (some resources finish fast, some deliberately
// slow, mirroring the founder's own SQS-vs-everything-else live finding)
// so a stress test can prove the scheduler's own single-writer recorder
// never loses or races a resource entry regardless of real completion
// order.
func (f *fakeApplier) scriptApplyDelay(value string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyDelays == nil {
		f.applyDelays = map[string]time.Duration{}
	}
	f.applyDelays[value] = d
}

// scriptApplyTimeoutButLanded schedules the next ApplyResourceChange call
// for id to return err while ALSO landing landsAs server-side as a side
// effect -- simulating a provider that committed a change before/while the
// RPC itself failed or timed out from ubx's own point of view (rows 1/2 of
// ubiquex-knowledge/records/executor-adversarial.md).
func (f *fakeApplier) scriptApplyTimeoutButLanded(id string, err error, landsAs json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = append(f.scripts[id], applyStep{err: err, landsAs: landsAs})
}

func extractID(state json.RawMessage) (string, bool) {
	var m map[string]interface{}
	if err := json.Unmarshal(state, &m); err != nil {
		return "", false
	}
	id, ok := m["id"].(string)
	return id, ok
}

// --- fixture construction, via the real scan/generate/accept pipeline --

func lookupJSON(addr core.Address) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%q}`, addr.String()))
}

func fakeState(addr core.Address, value string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%q,"value":%q}`, addr.String(), value))
}

// adoptFake seeds fake with addr's initial state and adopts it into l via
// the real RunScan -> GenerateProposal -> Accept pipeline (never
// hand-constructed), so every fixture in this file exercises exactly the
// pipeline a real ubx scan/accept would.
func adoptFake(t *testing.T, l *core.Ledger, fake *fakeApplier, addr core.Address, value string) {
	t.Helper()
	fake.setState(addr.String(), fakeState(addr, value))
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("adopt %s: scan: %v", addr, err)
	}
	if res.Outcome != core.ScanNew {
		t.Fatalf("adopt %s: expected ScanNew, got %v", addr, res.Outcome)
	}
	p, err := core.GenerateProposal(l, addr.Stack, res)
	if err != nil {
		t.Fatalf("adopt %s: generate: %v", addr, err)
	}
	if _, err := core.Accept(l, p); err != nil {
		t.Fatalf("adopt %s: accept: %v", addr, err)
	}
}

// driftFake mutates addr's live state out-of-band (simulating a real
// change outside ubx) and returns the ScanResult confirming drift.
func driftFake(t *testing.T, l *core.Ledger, fake *fakeApplier, addr core.Address, newValue string) *core.ScanResult {
	t.Helper()
	fake.setState(addr.String(), fakeState(addr, newValue))
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("drift %s: scan: %v", addr, err)
	}
	if res.Outcome != core.ScanDrifted {
		t.Fatalf("drift %s: expected ScanDrifted, got %v", addr, res.Outcome)
	}
	return res
}

// acceptRevert builds and accepts one combined drift_revert proposal
// covering every given (already-drifted) scan result -- merging
// GenerateRevertProposal's own single-resource output, the same way a
// resolver merging independent reverts into one proposal would (legal per
// ubiquex-knowledge/docs/engine/schema.md: "at least one delta.modifies entry," no upper bound).
func acceptRevert(t *testing.T, l *core.Ledger, stack string, results ...*core.ScanResult) *core.Proposal {
	t.Helper()
	var modifies []core.Modification
	var inputs []core.ResolutionInput
	for _, res := range results {
		p, err := core.GenerateRevertProposal(l, stack, res)
		if err != nil {
			t.Fatalf("generate revert: %v", err)
		}
		modifies = append(modifies, p.Delta.Modifies...)
		inputs = append(inputs, p.Resolution.Inputs...)
	}
	return acceptRevertOf(t, l, stack, modifies, inputs)
}

func acceptRevertOf(t *testing.T, l *core.Ledger, stack string, modifies []core.Modification, inputs []core.ResolutionInput) *core.Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	combined := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         stack,
		Parent:        head,
		Kind:          core.KindDriftRevert,
		Intent:        core.Intent{Summary: "test revert"},
		Delta:         core.Delta{Modifies: modifies},
		Resolution:    core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: inputs},
		CostDelta:     core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius:   core.BlastRadius{Modifies: int64(len(modifies))},
		Status:        core.StatusDraft,
	}
	accepted, err := core.Accept(l, combined)
	if err != nil {
		t.Fatalf("accept revert: %v", err)
	}
	return accepted
}

// changeCreateJSON builds one delta.creates entry's raw JSON, matching
// core/resolver's own emitted node shape (ubiquex-knowledge/docs/engine/schema.md's "Amendment:
// intent files and resolved change proposals") -- hand-built here rather
// than actually resolved, the same "don't depend on core/resolver for an
// executor test" posture acceptRevert already takes for drift_revert
// (core/executor stays independently testable from core/resolver).
func changeCreateJSON(t *testing.T, addr core.Address, config string, dependsOn ...string) json.RawMessage {
	t.Helper()
	node := map[string]interface{}{
		"stack":  addr.Stack,
		"type":   addr.Type,
		"name":   addr.Name,
		"config": json.RawMessage(config),
	}
	if len(dependsOn) > 0 {
		node["depends_on"] = dependsOn
	}
	b, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("build create node: %v", err)
	}
	return b
}

// acceptChange builds and accepts a kind:"change" proposal directly from
// already-built delta.creates nodes.
func acceptChange(t *testing.T, l *core.Ledger, stack string, creates []json.RawMessage) *core.Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         stack,
		Parent:        head,
		Kind:          core.KindChange,
		Intent:        core.Intent{Summary: "test change"},
		Delta:         core.Delta{Creates: creates},
		Resolution:    core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339)},
		CostDelta:     core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius:   core.BlastRadius{Creates: int64(len(creates))},
		Status:        core.StatusDraft,
	}
	accepted, err := core.Accept(l, p)
	if err != nil {
		t.Fatalf("accept change: %v", err)
	}
	return accepted
}

// destroyTargetInput builds the resolution.inputs["destroy_target"] entry
// core.Validate requires for every delta.destroys entry (ubiquex-knowledge/docs/engine/schema.md's
// "Amendment: destroys") -- observed_hash of state, and the same lookup
// convention lookupJSON/fakeState already establish for every other
// fixture in this file.
func destroyTargetInput(t *testing.T, addr core.Address, state json.RawMessage) core.ResolutionInput {
	t.Helper()
	hash, err := core.ObservedHash(state)
	if err != nil {
		t.Fatalf("destroy target input: %v", err)
	}
	return core.ResolutionInput{Kind: "destroy_target", Resource: addr.String(), ObservedHash: hash, Lookup: lookupJSON(addr)}
}

// acceptDestroy builds and accepts a kind:"change" proposal directly from
// already-built delta.destroys entries and their own resolution.inputs
// evidence -- the destroy-specific counterpart to acceptChange, hand-built
// rather than actually resolved (core/executor stays independently
// testable from core/resolver, the same posture acceptRevert/acceptChange
// already take).
func acceptDestroy(t *testing.T, l *core.Ledger, stack string, destroys []core.DestroyEntry, inputs []core.ResolutionInput) *core.Proposal {
	t.Helper()
	head, err := l.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	p := &core.Proposal{
		SchemaVersion: core.SchemaVersion,
		Stack:         stack,
		Parent:        head,
		Kind:          core.KindChange,
		Intent:        core.Intent{Summary: "test destroy"},
		Delta:         core.Delta{Destroys: destroys},
		Resolution:    core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339), Inputs: inputs},
		CostDelta:     core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius:   core.BlastRadius{Destroys: int64(len(destroys))},
		Status:        core.StatusDraft,
	}
	accepted, err := core.Accept(l, p)
	if err != nil {
		t.Fatalf("accept destroy: %v", err)
	}
	return accepted
}

// singleResourceDestroy is the common one-resource destroy fixture:
// adopted at "v1" (real state, via the real scan/accept pipeline like
// every other fixture here), then a kind:"change" proposal destroying it
// accepted on top.
func singleResourceDestroy(t *testing.T) (l *core.Ledger, fake *fakeApplier, addr core.Address, p *core.Proposal) {
	t.Helper()
	l = core.Open(t.TempDir())
	fake = newFakeApplier()
	addr = core.Address{Stack: "payments", Type: "fake_widget", Name: "old-widget"}
	adoptFake(t, l, fake, addr, "v1")
	state, _, err := l.FoldState(addr)
	if err != nil {
		t.Fatalf("fold state: %v", err)
	}
	entry := core.DestroyEntry{Address: addr, State: state}
	p = acceptDestroy(t, l, "payments", []core.DestroyEntry{entry}, []core.ResolutionInput{destroyTargetInput(t, addr, state)})
	return l, fake, addr, p
}

// singleResourceRevert is the common one-resource fixture: adopted at
// "v1", drifted to "v2", accepted drift_revert restoring back to "v1".
func singleResourceRevert(t *testing.T) (*core.Ledger, *fakeApplier, core.Address, *core.Proposal) {
	t.Helper()
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}
	adoptFake(t, l, fake, addr, "v1")
	res := driftFake(t, l, fake, addr, "v2")
	p := acceptRevert(t, l, "payments", res)
	return l, fake, addr, p
}

// redactedRevert is singleResourceRevert for a value the ledger holds only
// as a $redacted marker, as it does when the attribute is
// provider-Sensitive-flagged (UBI-23/24).
func redactedRevert(t *testing.T) (*core.Ledger, *fakeApplier, core.Address, *core.Proposal) {
	t.Helper()
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}
	recorded := json.RawMessage(`{"id":"payments.fake_widget.api-cache","value":{"$redacted":{"sha256":"deadbeef"}}}`)
	fake.setState(addr.String(), recorded)
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := core.GenerateProposal(l, addr.Stack, res)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Accept(l, p); err != nil {
		t.Fatal(err)
	}
	// Made by hand: this ubx makes no such revert, and an older one did.
	drifted := driftFake(t, l, fake, addr, "v2")
	return l, fake, addr, acceptRevertOf(t, l, "payments",
		[]core.Modification{{Target: addr, Before: map[string]json.RawMessage{"value": json.RawMessage(`"v2"`)}, After: map[string]json.RawMessage{"value": json.RawMessage(`{"$redacted":{"sha256":"deadbeef"}}`)}}},
		[]core.ResolutionInput{{Kind: "live_state", Resource: addr.String(), ObservedHash: drifted.ObservedHash, Lookup: drifted.Lookup}})
}

// fakeStateWithTags builds a fake_widget-shaped state that also carries a
// "tags" map -- needed to reproduce a real bug found live-testing ubx ship
// end to end (UBI-26 session 3): a key added to a map attribute
// out-of-band has no After entry at all (diffAttributes has no ledger
// value to record for something the ledger never had), only a Before one,
// and a revert must delete it, not silently leave it in place.
func fakeStateWithTags(addr core.Address, value string, tags map[string]string) json.RawMessage {
	b, _ := json.Marshal(map[string]interface{}{"id": addr.String(), "value": value, "tags": tags})
	return json.RawMessage(b)
}

// --- happy path ---------------------------------------------------------

func TestShip_SingleResource_AppliesCleanly(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if !sealed.Sealed() {
		t.Fatal("expected a sealed record")
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %q, want applied", sealed.Summary.Outcome)
	}
	if sealed.Summary.ResourcesApplied != 1 {
		t.Fatalf("resources_applied = %d, want 1", sealed.Summary.ResourcesApplied)
	}
	if sealed.Attempt != 1 || sealed.Parent != "" {
		t.Fatalf("attempt = %d parent = %q, want 1/\"\"", sealed.Attempt, sealed.Parent)
	}

	live, err := fake.ReadResource(context.Background(), nil, "fake_widget", lookupJSON(addr))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var m map[string]interface{}
	json.Unmarshal(live, &m)
	if m["value"] != "v1" {
		t.Fatalf("live value = %v, want v1 (restored)", m["value"])
	}
}

// TestShip_RevertRemovesAttributeAddedOutOfBand is a permanent end-to-end
// regression guard (through the real Ship loop, not just core.ApplyAfter's
// own unit test) for the bug found live-testing this session: a tag added
// out-of-band -- present in drifted reality, never in the ledger's own
// recorded truth -- must be REMOVED by a shipped revert, not silently
// carried forward because it has no After entry to substitute.
func TestShip_RevertRemovesAttributeAddedOutOfBand(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}

	fake.setState(addr.String(), fakeStateWithTags(addr, "v1", map[string]string{"env": "prod"}))
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("adopt scan: %v", err)
	}
	adoptProp, err := core.GenerateProposal(l, "payments", res)
	if err != nil {
		t.Fatalf("adopt generate: %v", err)
	}
	if _, err := core.Accept(l, adoptProp); err != nil {
		t.Fatalf("adopt accept: %v", err)
	}

	// Out-of-band change: a "hotfix" tag added, never recorded in the ledger.
	fake.setState(addr.String(), fakeStateWithTags(addr, "v1", map[string]string{"env": "prod", "hotfix": "true"}))
	driftRes, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("drift scan: %v", err)
	}
	if driftRes.Outcome != core.ScanDrifted {
		t.Fatalf("outcome = %v, want ScanDrifted", driftRes.Outcome)
	}
	p := acceptRevert(t, l, "payments", driftRes)

	// Confirm the proposal itself has the expected asymmetric shape before
	// shipping it: Before names the added tag, After does not.
	mod := p.Delta.Modifies[0]
	if _, ok := mod.Before["tags.hotfix"]; !ok {
		t.Fatalf("mod.Before = %+v, want a tags.hotfix entry", mod.Before)
	}
	if _, ok := mod.After["tags.hotfix"]; ok {
		t.Fatalf("mod.After = %+v, want no tags.hotfix entry (the ledger never had one)", mod.After)
	}

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %q, want applied", sealed.Summary.Outcome)
	}

	live, err := fake.ReadResource(context.Background(), nil, "fake_widget", lookupJSON(addr))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var m map[string]interface{}
	json.Unmarshal(live, &m)
	tags, _ := m["tags"].(map[string]interface{})
	if _, present := tags["hotfix"]; present {
		t.Fatalf("live tags = %v, want hotfix removed -- ship reported \"applied\" but left the added tag in place", tags)
	}
	if tags["env"] != "prod" {
		t.Fatalf("live tags = %v, want env untouched", tags)
	}
}

func TestShip_MultiResource_SerialDeltaOrder(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addrB := core.Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	addrA := core.Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	// Adopt/drift in reverse-alphabetical order on purpose -- Ship must
	// still execute in canonical (stack, type, name) order regardless of
	// the order proposals/modifies were built in.
	adoptFake(t, l, fake, addrB, "v1")
	adoptFake(t, l, fake, addrA, "v1")
	resB := driftFake(t, l, fake, addrB, "v2")
	resA := driftFake(t, l, fake, addrA, "v2")
	p := acceptRevert(t, l, "payments", resB, resA)

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "applied" || sealed.Summary.ResourcesApplied != 2 {
		t.Fatalf("summary = %+v", sealed.Summary)
	}
	if len(sealed.Resources) != 2 {
		t.Fatalf("resources = %d, want 2", len(sealed.Resources))
	}
	if sealed.Resources[0].Address.Name != "a" || sealed.Resources[1].Address.Name != "b" {
		t.Fatalf("execution order = %s, %s -- want a, b (canonical order)",
			sealed.Resources[0].Address.Name, sealed.Resources[1].Address.Name)
	}
}

// --- preconditions -------------------------------------------------------

func TestShip_RejectsUnsupportedKind(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}
	adoptFake(t, l, fake, addr, "v1")
	res := driftFake(t, l, fake, addr, "v2")
	p, err := core.GenerateProposal(l, "payments", res) // drift_adopt, not drift_revert
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	accepted, err := core.Accept(l, p)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", accepted); !errors.Is(err, ErrUnsupportedKind) {
		t.Fatalf("err = %v, want ErrUnsupportedKind", err)
	}
}

func TestShip_RejectsUnacceptedProposal(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}
	adoptFake(t, l, fake, addr, "v1")
	res := driftFake(t, l, fake, addr, "v2")
	p, err := core.GenerateRevertProposal(l, "payments", res)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	// Deliberately never accepted -- p.Acceptance is nil.
	if _, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p); !errors.Is(err, ErrNotAccepted) {
		t.Fatalf("err = %v, want ErrNotAccepted", err)
	}
}

// --- redacted after values are declined, never applied -------------------

func TestShip_RedactedAfterValue_Declined_NeverAppliesOrReads(t *testing.T) {
	l, fake, addr, p := redactedRevert(t)

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "failed" {
		t.Fatalf("outcome = %q, want failed", sealed.Summary.Outcome)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourcePending {
		t.Fatalf("last state = %s, want pending (declined before ever attempting anything)", st)
	}
	if len(ra.Errors) != 1 || ra.Errors[0].Classification != core.ErrorTerminal {
		t.Fatalf("errors = %+v, want exactly one terminal decline", ra.Errors)
	}

	// Confirm nothing was ever attempted against the live resource --
	// still exactly the drifted "v2" value, never a literal "$redacted"
	// string written to it, and never silently reverted either.
	live, err := fake.ReadResource(context.Background(), nil, "fake_widget", lookupJSON(addr))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var m map[string]interface{}
	json.Unmarshal(live, &m)
	if m["value"] != "v2" {
		t.Fatalf("live value = %v, want untouched v2 -- ship must never construct a live apply from a redacted value", m["value"])
	}
}

func TestShip_RedactedAfterValue_RetriedForever_NeverSilentlySkipped(t *testing.T) {
	// A declined resource stays "pending" forever (never reaches
	// in_flight, never counts toward the retry budget), so a re-run
	// declines it again identically rather than treating it as
	// already-resolved -- the only way out is a human using `ubx
	// revert-plan`'s manual path.
	l, fake, _, p := redactedRevert(t)

	for i := 0; i < 3; i++ {
		sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
		if err != nil {
			t.Fatalf("ship attempt %d: %v", i+1, err)
		}
		if sealed.Summary.Outcome != "failed" {
			t.Fatalf("attempt %d: outcome = %q, want failed", i+1, sealed.Summary.Outcome)
		}
	}
}

// --- idempotency ---------------------------------------------------------

func TestShip_AlreadyFullyApplied_IsANoOp(t *testing.T) {
	l, fake, _, p := singleResourceRevert(t)
	if _, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p); err != nil {
		t.Fatalf("first ship: %v", err)
	}
	if _, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p); !errors.Is(err, ErrAlreadyApplied) {
		t.Fatalf("second ship: err = %v, want ErrAlreadyApplied", err)
	}
	attempts, err := l.ApplyAttempts(p.ID)
	if err != nil {
		t.Fatalf("apply attempts: %v", err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want 1 (no new attempt written for a no-op)", len(attempts))
	}
}

// --- idempotency: per-resource retry budget (ubiquex-knowledge/docs/engine/executor.md) ----------

func TestShip_RetryBudgetExhausted_RefusesFurtherAttempts(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)

	for i := 0; i < maxApplyAttemptsPerResource; i++ {
		fake.scriptApplyError(addr.String(), &TerminalError{Err: errors.New("invalid attribute value")})
		sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
		if err != nil {
			t.Fatalf("ship attempt %d: %v", i+1, err)
		}
		if st, _ := sealed.Resources[0].LastState(); st != core.ResourceFailed {
			t.Fatalf("attempt %d: last state = %s, want failed", i+1, st)
		}
	}

	// The budget is now exhausted -- a further ship must refuse to issue
	// another ApplyResourceChange call at all, rather than retry forever.
	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship after budget exhausted: %v", err)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourcePending {
		t.Fatalf("last state = %s, want pending (refused before any call)", st)
	}
	foundBudgetError := false
	for _, e := range ra.Errors {
		if e.Classification == core.ErrorTerminal {
			foundBudgetError = true
		}
	}
	if !foundBudgetError {
		t.Fatalf("errors = %+v, want a terminal retry-budget error", ra.Errors)
	}
}

// --- ubiquex-knowledge/records/executor-adversarial.md row 6a/6b: error taxonomy -------------

func TestShip_RetryableError_TriggersReconciliation_ResolvesFailed(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	fake.scriptApplyError(addr.String(), errors.New("connection reset"))
	// Live state stays at the drifted value ("v2") -- the change never landed.

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if len(sealed.Resources) != 1 {
		t.Fatalf("resources = %d", len(sealed.Resources))
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceFailed {
		t.Fatalf("last state = %s, want failed", st)
	}
	if len(ra.Reconciliation) == 0 {
		t.Fatal("expected reconciliation to have run for a retryable error")
	}
	if sealed.Summary.Outcome != "failed" {
		t.Fatalf("outcome = %q, want failed", sealed.Summary.Outcome)
	}
}

// TestShip_TerminalError_IsVerifiedNotAssumed_AndNeverReApplied is the
// UBI-269 rewrite of what was TestShip_TerminalError_FailsImmediately_
// NoReconciliation.
//
// That test asserted the belief this change reverses: that a structured
// ERROR diagnostic is the provider's own reliable report that nothing
// happened, and so needs no read-back. It does not report that. It reports
// that the operation did not complete, which is a different claim, and
// believing the stronger one turned a created SQS queue into a resource
// the ledger had never heard of.
//
// The property the old test was really protecting is still here and still
// load-bearing: terminal means the apply is not re-issued. That is now
// asserted directly, by counting ApplyResourceChange calls, rather than
// inferred from the absence of reconciliation. Reconciliation only reads,
// so it cannot violate it.
//
// The final state is unchanged at failed, which is the point: when the
// provider really did reject the change, the read-back agrees and the
// verdict is identical. All that is different is that it was earned.
func TestShip_TerminalError_IsVerifiedNotAssumed_AndNeverReApplied(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	fake.scriptApplyError(addr.String(), &TerminalError{Err: errors.New("invalid attribute value")})
	// Live state stays at the drifted value: the change genuinely never
	// landed, so an honest read-back must conclude failed.

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceFailed {
		t.Fatalf("last state = %s, want failed", st)
	}
	if len(ra.Reconciliation) == 0 {
		t.Fatal("expected a read-back: a diagnostic says the operation did not complete, not that the resource is unchanged")
	}
	if n := fake.applyCallsFor(addr.String()); n != 1 {
		t.Fatalf("ApplyResourceChange called %d times, want exactly 1 -- a terminal error must never be re-applied within this attempt", n)
	}
	if len(ra.Errors) != 1 || ra.Errors[0].Classification != core.ErrorTerminal {
		t.Fatalf("errors = %+v, want exactly one error still classified terminal -- the classification survives, only the conclusion drawn from it changed", ra.Errors)
	}
}

// TestShip_TerminalError_ProviderAppliedItAnyway_RecordsApplied is the
// case the old behaviour could not reach at all: the provider made the
// change and then reported an error about it. Before UBI-269 this recorded
// failed, permanently, against a resource that had really been modified.
func TestShip_TerminalError_ProviderAppliedItAnyway_RecordsApplied(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	// The change lands in the provider, and the call still returns a
	// structured ERROR diagnostic. Exactly the shape of the real incident:
	// the remote API did the work, and the provider failed afterwards.
	fake.scriptApplyTimeoutButLanded(addr.String(), &TerminalError{Err: errors.New("encode new state: unknown type")}, fakeState(addr, "v1"))

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceApplied {
		t.Fatalf("last state = %s, want applied -- the change is live, whatever the diagnostic said about it", st)
	}
	if n := fake.applyCallsFor(addr.String()); n != 1 {
		t.Fatalf("ApplyResourceChange called %d times, want exactly 1", n)
	}
}

// row 2/3: timeout where the change did/didn't land, resolved via
// reconciliation trusting live reality over the RPC's own apparent outcome.

func TestShip_TimeoutWhereChangeLanded_ResolvesApplied(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	// The provider commits the restore server-side but the RPC itself
	// times out from ubx's own point of view -- reality has already moved
	// by the time reconciliation gets a chance to look.
	fake.scriptApplyTimeoutButLanded(addr.String(), context.DeadlineExceeded, fakeState(addr, "v1"))

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceApplied {
		t.Fatalf("last state = %s, want applied (reconciliation must trust live reality over the timeout)", st)
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %q, want applied", sealed.Summary.Outcome)
	}
}

func TestShip_TimeoutWhereChangeDidNotLand_ResolvesFailed(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)
	fake.scriptApplyError(addr.String(), context.DeadlineExceeded)
	// Live state stays at "v2" (the drifted value) -- it never landed.

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceFailed {
		t.Fatalf("last state = %s, want failed", st)
	}
}

// --- row 4/5: crash recovery, simulated by hand-constructing the exact
// on-disk state a real crash would leave, then re-running Ship ----------

func TestShip_CrashBetweenInFlightWriteAndCall_NeverLanded_RetriedAsFailed(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	ra := &core.ResourceApply{Address: addr}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	recordTransition(context.Background(), ra, core.ResourceInFlight, "") // exactly what a crash right before the call leaves behind
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	// Attempt 1 is left unsealed forever -- never touched again.

	// Live state is unchanged ("v2") -- the call genuinely never happened.
	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("re-run ship: %v", err)
	}
	if sealed.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", sealed.Attempt)
	}
	if sealed.Parent != "" {
		t.Fatalf("parent = %q, want \"\" (attempt 1 was never sealed, nothing to chain to)", sealed.Parent)
	}
	gotRA := sealed.Resources[0]
	if st, _ := gotRA.LastState(); st != core.ResourceFailed {
		t.Fatalf("last state = %s, want failed", st)
	}
	if len(gotRA.Reconciliation) == 0 {
		t.Fatal("expected the re-run to reconcile the crashed in_flight resource before deciding anything")
	}
}

func TestShip_CrashBetweenCallAndResultWrite_AlreadyLanded_ResolvesApplied(t *testing.T) {
	l, fake, addr, p := singleResourceRevert(t)

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	ra := &core.ResourceApply{Address: addr}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	recordTransition(context.Background(), ra, core.ResourceInFlight, "")
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	// The real ApplyResourceChange call succeeded server-side before ubx
	// died -- live state already shows the restored value.
	fake.setState(addr.String(), fakeState(addr, "v1"))

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("re-run ship: %v", err)
	}
	if sealed.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", sealed.Attempt)
	}
	gotRA := sealed.Resources[0]
	if st, _ := gotRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("last state = %s, want applied -- must never be re-applied a second time once reconciliation confirms it already landed", st)
	}
}

// TestShip_CrashAfterApplyLanded_PureDeletionRevert_ReconciliationResolvesApplied
// is a permanent regression guard for a real bug found live-testing the
// centerpiece kill -9 scenario against real AWS (UBI-26 session 4): a drift_revert whose only change is
// removing an attribute added out-of-band has an EMPTY After map (nothing
// to add back -- see core.ApplyAfter's own Before-only-path deletion
// logic). reconciliationVerdict's first version only ever compared
// observed state against mod.After's own dot-paths, so it could never
// conclude "applied" for a pure-deletion revert -- reconciliation reported
// "still_unknown" forever, even reading a live state that had, in fact,
// already been correctly corrected by the real ApplyResourceChange call
// before ubx crashed.
func TestShip_CrashAfterApplyLanded_PureDeletionRevert_ReconciliationResolvesApplied(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "api-cache"}

	fake.setState(addr.String(), fakeStateWithTags(addr, "v1", map[string]string{"env": "prod"}))
	res, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("adopt scan: %v", err)
	}
	adoptProp, err := core.GenerateProposal(l, "payments", res)
	if err != nil {
		t.Fatalf("adopt generate: %v", err)
	}
	if _, err := core.Accept(l, adoptProp); err != nil {
		t.Fatalf("adopt accept: %v", err)
	}

	fake.setState(addr.String(), fakeStateWithTags(addr, "v1", map[string]string{"env": "prod", "added": "out-of-band"}))
	driftRes, err := core.RunScan(context.Background(), fake, l, core.ScanRequest{Address: addr, CurrentState: lookupJSON(addr)})
	if err != nil {
		t.Fatalf("drift scan: %v", err)
	}
	p := acceptRevert(t, l, "payments", driftRes)
	if len(p.Delta.Modifies[0].After) != 0 {
		t.Fatalf("mod.After = %+v, want empty (pure deletion)", p.Delta.Modifies[0].After)
	}

	// Simulate: attempt 1 crashed right after the real apply call landed
	// (the "added" tag genuinely already removed live), before ubx recorded
	// the applied transition.
	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	ra := &core.ResourceApply{Address: addr}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	recordTransition(context.Background(), ra, core.ResourceInFlight, "")
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	fake.setState(addr.String(), fakeStateWithTags(addr, "v1", map[string]string{"env": "prod"}))

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("re-run ship: %v", err)
	}
	gotRA := sealed.Resources[0]
	if st, _ := gotRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("last state = %s, want applied -- reconciliation must recognize a pure-deletion revert already landed", st)
	}
	if len(gotRA.Reconciliation) == 0 || gotRA.Reconciliation[0].Outcome != "applied" {
		t.Fatalf("reconciliation = %+v, want its first attempt to conclude applied", gotRA.Reconciliation)
	}
}

// --- row 7: stale detected mid-partial-apply -----------------------------

func TestShip_StaleDetectedMidPartialApply_HaltsRemainingResources(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr1 := core.Address{Stack: "payments", Type: "fake_widget", Name: "a"}
	addr2 := core.Address{Stack: "payments", Type: "fake_widget", Name: "b"}
	adoptFake(t, l, fake, addr1, "v1")
	adoptFake(t, l, fake, addr2, "v1")
	res1 := driftFake(t, l, fake, addr1, "v2")
	res2 := driftFake(t, l, fake, addr2, "v2")
	p := acceptRevert(t, l, "payments", res1, res2)

	// After acceptance but before ship, addr2 drifts a SECOND time --
	// reality moved again since this proposal was resolved.
	fake.setState(addr2.String(), fakeState(addr2, "v3-surprise"))

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "partially_applied" {
		t.Fatalf("outcome = %q, want partially_applied", sealed.Summary.Outcome)
	}
	var raA, raB *core.ResourceApply
	for _, r := range sealed.Resources {
		switch r.Address.Name {
		case "a":
			raA = r
		case "b":
			raB = r
		}
	}
	if st, _ := raA.LastState(); st != core.ResourceApplied {
		t.Fatalf("a's last state = %s, want applied -- real progress must stand", st)
	}
	if st, _ := raB.LastState(); st == core.ResourceApplied || st == core.ResourceInFlight {
		t.Fatalf("b's last state = %s, must never reach in_flight/applied once stale", st)
	}
	foundTerminal := false
	for _, e := range raB.Errors {
		if e.Classification == core.ErrorTerminal {
			foundTerminal = true
		}
	}
	if !foundTerminal {
		t.Fatalf("b's errors = %+v, want a terminal error recording the staleness", raB.Errors)
	}

	// b's live state (v3-surprise) must be untouched -- refused, not bulldozed.
	live, _ := fake.ReadResource(context.Background(), nil, "fake_widget", lookupJSON(addr2))
	var m map[string]interface{}
	json.Unmarshal(live, &m)
	if m["value"] != "v3-surprise" {
		t.Fatalf("b's live value = %v, want untouched v3-surprise", m["value"])
	}
}

// --- row 8: double ship invocation racing --------------------------------

func TestShip_ConcurrentInvocations_NeverCollideOnAttemptNumber(t *testing.T) {
	l, fake, _, p := singleResourceRevert(t)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	attempts := make([]int64, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
			errs[i] = err
			if sealed != nil {
				attempts[i] = sealed.Attempt
			}
		}(i)
	}
	wg.Wait()

	// One of the two either applied it (attempt 1), found it already
	// applied (ErrAlreadyApplied, ordinary idempotency) or was kept out while
	// the other ran (core.ErrApplyRunning); whichever,
	// neither ever collides on the same attempt number, and every attempt
	// file left on disk parses cleanly.
	oks := 0
	for i, err := range errs {
		if err == nil {
			oks++
		} else if !errors.Is(err, ErrAlreadyApplied) && !errors.Is(err, core.ErrApplyRunning) {
			t.Fatalf("goroutine %d: unexpected error: %v", i, err)
		}
	}
	if oks == 0 {
		t.Fatal("expected at least one goroutine to actually ship the proposal")
	}
	if attempts[0] != 0 && attempts[1] != 0 && attempts[0] == attempts[1] {
		t.Fatalf("both goroutines report attempt %d -- collided", attempts[0])
	}

	all, err := l.ApplyAttempts(p.ID)
	if err != nil {
		t.Fatalf("apply attempts: %v", err)
	}
	if len(all) == 0 {
		t.Fatal("expected at least one apply attempt on disk")
	}
	for _, a := range all {
		if !a.Sealed() {
			t.Fatalf("attempt %d left unsealed after both goroutines finished", a.Attempt)
		}
	}
}

// --- row 9: apply record corrupted/truncated on re-run -------------------

func TestShip_CorruptApplyRecord_RefusesToGuess(t *testing.T) {
	l, fake, _, p := singleResourceRevert(t)

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}

	// Hand-corrupt the attempt file, simulating a disk fault or a write
	// interrupted below writeApplyFile's own temp+rename durability.
	corruptPath := filepath.Join(l.Dir(), "ledger", "applies", fmt.Sprintf("%s.attempt-%d.apply.json", p.ID, 1))
	if err := os.WriteFile(corruptPath, []byte("{ not valid json"), 0o644); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}

	if _, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p); !errors.Is(err, core.ErrCorruptApplyRecord) {
		t.Fatalf("err = %v, want ErrCorruptApplyRecord", err)
	}
}

// --- shipping change proposals (UBI-27) --------------------------------

// TestShip_ChangeProposal_CreateChain_FeedsComputedOutputForward is the
// centerpiece happy path: "mirror" creates a resource whose config
// carries a $computed marker pointing at "primary"'s not-yet-known id.
// Confirms shipChange ships primary first, then substitutes primary's
// REAL applied id into mirror's PlannedState before mirror's own apply
// call -- never the marker itself, never a guess.
func TestShip_ChangeProposal_CreateChain_FeedsComputedOutputForward(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	primary := core.Address{Stack: "payments", Type: "fake_widget", Name: "primary"}
	mirror := core.Address{Stack: "payments", Type: "fake_widget", Name: "mirror"}

	creates := []json.RawMessage{
		changeCreateJSON(t, primary, `{"value":"v1"}`),
		changeCreateJSON(t, mirror, `{"value":{"$computed":{"from":"payments.fake_widget.primary.id"}}}`, primary.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %s, want applied", sealed.Summary.Outcome)
	}

	var primaryRA, mirrorRA *core.ResourceApply
	for _, ra := range sealed.Resources {
		switch ra.Address.String() {
		case primary.String():
			primaryRA = ra
		case mirror.String():
			mirrorRA = ra
		}
	}
	if primaryRA == nil || mirrorRA == nil {
		t.Fatalf("expected resource_apply entries for both primary and mirror, got %+v", sealed.Resources)
	}
	if st, _ := primaryRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("primary state = %s, want applied", st)
	}
	if st, _ := mirrorRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("mirror state = %s, want applied", st)
	}

	var primaryResult struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(primaryRA.ProviderResult, &primaryResult); err != nil {
		t.Fatalf("decode primary result: %v", err)
	}
	if primaryResult.ID == "" {
		t.Fatal("primary's applied result has no id -- the fake's own create fill-in didn't run")
	}

	var mirrorResult struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(mirrorRA.ProviderResult, &mirrorResult); err != nil {
		t.Fatalf("decode mirror result: %v", err)
	}
	if mirrorResult.Value != primaryResult.ID {
		t.Fatalf("mirror.value = %q, want primary's real applied id %q -- the $computed marker was not correctly substituted mid-walk", mirrorResult.Value, primaryResult.ID)
	}
}

// TestShip_ChangeProposal_DependentNeverAttemptedBeforeDependencyApplies
// is the first of the two adversarial rows requested for UBI-27's
// executor session: "dependent shipped before its dependency's output
// exists" must be structurally impossible, not merely undesirable.
// primary's create fails terminally; mirror (which depends on it) must
// never be attempted at all -- confirmed both by its own recorded state
// (blocked, never in_flight) and by the fake provider's own resource
// store staying completely empty (mirror's ApplyResourceChange was never
// even called).
func TestShip_ChangeProposal_DependentNeverAttemptedBeforeDependencyApplies(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	primary := core.Address{Stack: "payments", Type: "fake_widget", Name: "primary"}
	mirror := core.Address{Stack: "payments", Type: "fake_widget", Name: "mirror"}

	creates := []json.RawMessage{
		changeCreateJSON(t, primary, `{"value":"v1"}`),
		changeCreateJSON(t, mirror, `{"value":{"$computed":{"from":"payments.fake_widget.primary.id"}}}`, primary.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	fake.scriptCreateFailure("v1", &TerminalError{Err: errors.New("simulated: primary create rejected")})

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "failed" {
		t.Fatalf("outcome = %s, want failed (nothing applied)", sealed.Summary.Outcome)
	}

	var primaryRA, mirrorRA *core.ResourceApply
	for _, ra := range sealed.Resources {
		switch ra.Address.String() {
		case primary.String():
			primaryRA = ra
		case mirror.String():
			mirrorRA = ra
		}
	}
	if primaryRA == nil || mirrorRA == nil {
		t.Fatalf("expected resource_apply entries for both primary and mirror, got %+v", sealed.Resources)
	}
	// UBI-269: unknown_post_timeout rather than failed. The apply call was
	// issued and came back with a diagnostic, which says the operation did
	// not complete, not that nothing was created. This test's own subject
	// is the gating below (a dependent is never attempted while its
	// dependency has not APPLIED), and that is unaffected either way:
	// unknown is not applied.
	if st, _ := primaryRA.LastState(); st != core.ResourceUnknownPostTimeout {
		t.Fatalf("primary state = %s, want unknown_post_timeout", st)
	}
	for _, tr := range mirrorRA.Transitions {
		if tr.State == core.ResourceInFlight {
			t.Fatal("mirror reached in_flight -- it must never be attempted while its dependency has not applied")
		}
	}
	if len(mirrorRA.Errors) == 0 || mirrorRA.Errors[0].Message == "" {
		t.Fatal("expected mirror to record a clear blocked-on-dependency error, not silence")
	}
	if len(fake.resources) != 0 {
		t.Fatalf("fake.resources = %+v, want empty -- neither primary (failed) nor mirror (blocked) should have landed anything", fake.resources)
	}
}

// TestShip_ChangeProposal_KillBetweenDependencyAppliedAndDependentStarting_RecoversRealOutputOnRerun
// is the second requested adversarial row: a real `kill -9` between one
// resource's apply completing and the next one's own turn beginning.
// Attempt 1 is hand-built to show primary already `applied`, with a real
// ProviderResult, and left UNSEALED -- exactly what a process kill at
// that exact point leaves on disk (the same convention
// TestShip_CrashBetweenInFlightWriteAndCall_NeverLanded_RetriedAsFailed
// already established for a single-resource drift_revert). A fresh
// Ship() call must recognize primary as already applied (never
// re-applying it against the fake provider a second time) and recover its
// REAL recorded output from history to correctly ship mirror.
func TestShip_ChangeProposal_KillBetweenDependencyAppliedAndDependentStarting_RecoversRealOutputOnRerun(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	primary := core.Address{Stack: "payments", Type: "fake_widget", Name: "primary"}
	mirror := core.Address{Stack: "payments", Type: "fake_widget", Name: "mirror"}

	creates := []json.RawMessage{
		changeCreateJSON(t, primary, `{"value":"v1"}`),
		changeCreateJSON(t, mirror, `{"value":{"$computed":{"from":"payments.fake_widget.primary.id"}}}`, primary.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	primaryResult := json.RawMessage(`{"id":"primary-real-id","value":"v1"}`)
	ra := &core.ResourceApply{Address: primary}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	recordTransition(context.Background(), ra, core.ResourceInFlight, "")
	ra.ProviderResult = primaryResult
	recordTransition(context.Background(), ra, core.ResourceApplied, "")
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	// Attempt 1 is never sealed -- the process died before mirror's own
	// turn ever began.

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("re-run ship: %v", err)
	}
	if sealed.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", sealed.Attempt)
	}

	var primaryRA, mirrorRA *core.ResourceApply
	for _, ra := range sealed.Resources {
		switch ra.Address.String() {
		case primary.String():
			primaryRA = ra
		case mirror.String():
			mirrorRA = ra
		}
	}
	if primaryRA == nil || mirrorRA == nil {
		t.Fatalf("expected resource_apply entries for both primary and mirror, got %+v", sealed.Resources)
	}
	if st, _ := primaryRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("primary state = %s, want applied (recognized from attempt 1's own history, never re-applied)", st)
	}
	if len(primaryRA.Transitions) != 1 {
		t.Fatalf("primary should show only a single pass-through confirmation transition in attempt 2, got %+v", primaryRA.Transitions)
	}
	if st, _ := mirrorRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("mirror state = %s, want applied", st)
	}
	if _, exists := fake.resources["primary-real-id"]; exists {
		t.Fatal("primary was re-applied for real against the fake provider -- it should have been recognized as already-applied from attempt 1's own history and skipped entirely")
	}

	var mirrorResult struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(mirrorRA.ProviderResult, &mirrorResult); err != nil {
		t.Fatalf("decode mirror result: %v", err)
	}
	if mirrorResult.Value != "primary-real-id" {
		t.Fatalf("mirror.value = %q, want primary's REAL recorded id %q (recovered from attempt 1's own history, not lost)", mirrorResult.Value, "primary-real-id")
	}
}

// --- JSON-embedded $computed templates: deferred materialization (UBI-63 session 2) ---

// TestShip_ChangeProposal_JSONEmbeddedTemplate_SingleComputed_SubstitutedCorrectly
// is deferred materialization's own centerpiece happy path: "mirror"'s
// own "value" attribute is a JSON-encoded STRING (an IAM-policy-shaped
// document, the real repro's own scenario) carrying a $computed marker
// one level down inside it, rather than as the attribute's own direct
// value. Confirms substituteComputed's new string-leaf case decodes the
// template, substitutes primary's REAL applied id in, and re-encodes --
// the resource actually shipped (fake.resources) carries the fully
// materialized JSON, never the marker text, never the raw template.
func TestShip_ChangeProposal_JSONEmbeddedTemplate_SingleComputed_SubstitutedCorrectly(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	primary := core.Address{Stack: "payments", Type: "fake_widget", Name: "primary"}
	mirror := core.Address{Stack: "payments", Type: "fake_widget", Name: "mirror"}

	template := `{"a":{"$computed":{"from":"payments.fake_widget.primary.id"}},"b":"literal"}`
	creates := []json.RawMessage{
		changeCreateJSON(t, primary, `{"value":"v1"}`),
		changeCreateJSON(t, mirror, fmt.Sprintf(`{"value":%s}`, mustJSONString(t, template)), primary.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %s, want applied", sealed.Summary.Outcome)
	}

	var primaryRA, mirrorRA *core.ResourceApply
	for _, ra := range sealed.Resources {
		switch ra.Address.String() {
		case primary.String():
			primaryRA = ra
		case mirror.String():
			mirrorRA = ra
		}
	}
	var primaryResult struct {
		ID string `json:"id"`
	}
	json.Unmarshal(primaryRA.ProviderResult, &primaryResult)
	if primaryResult.ID == "" {
		t.Fatal("primary's applied result has no id")
	}

	var mirrorResult struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(mirrorRA.ProviderResult, &mirrorResult); err != nil {
		t.Fatalf("decode mirror result: %v", err)
	}
	var filled map[string]interface{}
	if err := json.Unmarshal([]byte(mirrorResult.Value), &filled); err != nil {
		t.Fatalf("mirror's own value isn't valid JSON: %v: %s", err, mirrorResult.Value)
	}
	if filled["a"] != primaryResult.ID {
		t.Fatalf("template's own \"a\" field = %v, want primary's real applied id %q -- the JSON-embedded $computed marker was not correctly substituted", filled["a"], primaryResult.ID)
	}
	if filled["b"] != "literal" {
		t.Fatalf("template's own \"b\" field = %v, want the untouched literal \"literal\" -- substitution must not disturb sibling keys", filled["b"])
	}
	if strings.Contains(mirrorResult.Value, "$computed") {
		t.Fatalf("mirror's own shipped value still contains the literal marker text: %s", mirrorResult.Value)
	}
}

// TestShip_ChangeProposal_JSONEmbeddedTemplate_TwoComputeds_BothSubstituted
// proves the same mechanism handles TWO separate $computed markers
// embedded in the same JSON template, each pointing at a different
// dependency -- the real IAM-policy shape (a role's inline policy naming
// both a queue's ARN and a bucket's ARN in the same Statement, say).
// Both dependencies must ship before the dependent, and both markers
// must resolve to their own correct real value, never cross-wired.
func TestShip_ChangeProposal_JSONEmbeddedTemplate_TwoComputeds_BothSubstituted(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	queue := core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}
	bucket := core.Address{Stack: "payments", Type: "fake_widget", Name: "bucket"}
	policy := core.Address{Stack: "payments", Type: "fake_widget", Name: "policy"}

	template := `{"Statement":[` +
		`{"Resource":{"$computed":{"from":"payments.fake_widget.queue.id"}}},` +
		`{"Resource":{"$computed":{"from":"payments.fake_widget.bucket.id"}}}` +
		`]}`
	creates := []json.RawMessage{
		changeCreateJSON(t, queue, `{"value":"queue-v"}`),
		changeCreateJSON(t, bucket, `{"value":"bucket-v"}`),
		changeCreateJSON(t, policy, fmt.Sprintf(`{"value":%s}`, mustJSONString(t, template)), queue.String(), bucket.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if sealed.Summary.Outcome != "applied" {
		t.Fatalf("outcome = %s, want applied", sealed.Summary.Outcome)
	}

	results := map[string]*core.ResourceApply{}
	for _, ra := range sealed.Resources {
		results[ra.Address.String()] = ra
	}
	var queueResult, bucketResult struct {
		ID string `json:"id"`
	}
	json.Unmarshal(results[queue.String()].ProviderResult, &queueResult)
	json.Unmarshal(results[bucket.String()].ProviderResult, &bucketResult)
	if queueResult.ID == "" || bucketResult.ID == "" {
		t.Fatal("expected both dependencies to have real applied ids")
	}

	var policyResult struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(results[policy.String()].ProviderResult, &policyResult); err != nil {
		t.Fatalf("decode policy result: %v", err)
	}
	var filled struct {
		Statement []struct {
			Resource string `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(policyResult.Value), &filled); err != nil {
		t.Fatalf("policy's own value isn't valid JSON: %v: %s", err, policyResult.Value)
	}
	if len(filled.Statement) != 2 {
		t.Fatalf("expected 2 Statement entries, got %d: %s", len(filled.Statement), policyResult.Value)
	}
	if filled.Statement[0].Resource != queueResult.ID {
		t.Fatalf("Statement[0].Resource = %q, want queue's real id %q", filled.Statement[0].Resource, queueResult.ID)
	}
	if filled.Statement[1].Resource != bucketResult.ID {
		t.Fatalf("Statement[1].Resource = %q, want bucket's real id %q -- the two embedded markers must not cross-wire", filled.Statement[1].Resource, bucketResult.ID)
	}
}

// TestShip_ChangeProposal_KillBetweenDependencyAppliedAndTemplateFill_RecoversRealOutputOnRerun
// is the JSON-embedded-template twin of
// TestShip_ChangeProposal_KillBetweenDependencyAppliedAndDependentStarting_RecoversRealOutputOnRerun,
// above: a real `kill -9` between the dependency ("primary") applying
// and the dependent ("mirror") ever starting its own turn. Attempt 1 is
// hand-built to show primary already `applied`, with a real
// ProviderResult, and left UNSEALED -- exactly what a process kill at
// that exact point leaves on disk. A fresh Ship() call must recognize
// primary as already applied (never re-applying it) and correctly
// re-derive its real output to fill mirror's own JSON-embedded template
// -- the template-fill step is no less correct after a crash than it is
// on a single uninterrupted run.
func TestShip_ChangeProposal_KillBetweenDependencyAppliedAndTemplateFill_RecoversRealOutputOnRerun(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()

	primary := core.Address{Stack: "payments", Type: "fake_widget", Name: "primary"}
	mirror := core.Address{Stack: "payments", Type: "fake_widget", Name: "mirror"}

	template := `{"a":{"$computed":{"from":"payments.fake_widget.primary.id"}}}`
	creates := []json.RawMessage{
		changeCreateJSON(t, primary, `{"value":"v1"}`),
		changeCreateJSON(t, mirror, fmt.Sprintf(`{"value":%s}`, mustJSONString(t, template)), primary.String()),
	}
	p := acceptChange(t, l, "payments", creates)

	rec, err := l.BeginApply(p.ID)
	if err != nil {
		t.Fatalf("begin apply: %v", err)
	}
	primaryResult := json.RawMessage(`{"id":"primary-real-id","value":"v1"}`)
	ra := &core.ResourceApply{Address: primary}
	rec.Resources = append(rec.Resources, ra)
	recordTransition(context.Background(), ra, core.ResourcePending, "")
	recordTransition(context.Background(), ra, core.ResourceInFlight, "")
	ra.ProviderResult = primaryResult
	recordTransition(context.Background(), ra, core.ResourceApplied, "")
	if err := l.SaveApplyProgress(rec); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	// Attempt 1 is never sealed -- the process died before mirror's own
	// turn (the template-fill step) ever began.

	sealed, err := Ship(context.Background(), l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("re-run ship: %v", err)
	}
	if sealed.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", sealed.Attempt)
	}

	var primaryRA, mirrorRA *core.ResourceApply
	for _, ra := range sealed.Resources {
		switch ra.Address.String() {
		case primary.String():
			primaryRA = ra
		case mirror.String():
			mirrorRA = ra
		}
	}
	if st, _ := primaryRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("primary state = %s, want applied (recognized from attempt 1's own history, never re-applied)", st)
	}
	if _, exists := fake.resources["primary-real-id"]; exists {
		t.Fatal("primary was re-applied for real against the fake provider -- it should have been recognized as already-applied from attempt 1's own history and skipped entirely")
	}
	if st, _ := mirrorRA.LastState(); st != core.ResourceApplied {
		t.Fatalf("mirror state = %s, want applied", st)
	}

	var mirrorResult struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(mirrorRA.ProviderResult, &mirrorResult); err != nil {
		t.Fatalf("decode mirror result: %v", err)
	}
	var filled map[string]interface{}
	if err := json.Unmarshal([]byte(mirrorResult.Value), &filled); err != nil {
		t.Fatalf("mirror's own value isn't valid JSON: %v: %s", err, mirrorResult.Value)
	}
	if filled["a"] != "primary-real-id" {
		t.Fatalf("template's own \"a\" field = %v, want primary's REAL recorded id %q (recovered from attempt 1's own history, not lost)", filled["a"], "primary-real-id")
	}
}

// mustJSONString marshals s as a JSON string literal (quoting/escaping),
// for embedding a JSON-shaped template as a config string VALUE in a
// larger hand-built JSON literal -- fmt.Sprintf(`{"value":%s}`,
// mustJSONString(t, template)) is how changeCreateJSON's own config
// string parameter gets a config[key] whose value is itself a
// JSON-encoded string, exactly the JSON-embedded shape core/resolver's
// own resolveStringValue produces.
func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal embedded template string: %v", err)
	}
	return string(b)
}

// countApply records one ApplyResourceChange call against whichever key
// identifies the resource in this fixture's own vocabulary: the "id" of the
// prior state for a modify or destroy (which already exists), or the
// "value" of the planned state for a create (which does not have an id
// yet). Same keying the scripts/createScripts split already uses, so a
// test can count calls with the same string it scripted with.
func (f *fakeApplier) countApply(priorState, plannedState json.RawMessage) {
	key := ""
	var prior map[string]interface{}
	if err := json.Unmarshal(priorState, &prior); err == nil {
		key, _ = prior["id"].(string)
	}
	if key == "" {
		var planned map[string]interface{}
		if err := json.Unmarshal(plannedState, &planned); err == nil {
			if v, ok := planned["value"].(string); ok {
				key = v
			}
		}
	}
	if key == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyCalls == nil {
		f.applyCalls = map[string]int{}
	}
	f.applyCalls[key]++
}

// scriptCreateFailureButLanded is scriptCreateFailure's own counterpart
// for the failure mode UBI-269 exists for: the resource IS created
// server-side and the call still returns err. scriptApplyTimeoutButLanded
// already covers this for a modify, keyed by an id that exists; a create
// has no id yet, so this is keyed by "value" like every other create
// script.
func (f *fakeApplier) scriptCreateFailureButLanded(value string, err error, landsAs json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createScripts == nil {
		f.createScripts = map[string][]applyStep{}
	}
	f.createScripts[value] = append(f.createScripts[value], applyStep{err: err, landsAs: landsAs})
}

// TestShip_CreateLandedThenProviderErrored_RecordsUnknownAndSaysSo is the
// hermetic repro of the incident this whole change comes from.
//
// A create reaches the remote API, the resource is really created, and the
// provider then fails and returns a structured ERROR diagnostic. ubx never
// sees the resource. Before this change it recorded `failed`, a definite
// claim that nothing happened, and the resource existed in the cloud with
// nothing in the ledger pointing at it: a silent orphan, and a re-ship
// would have created a second one.
//
// Two things are asserted, and the second matters as much as the first. A
// correct record nobody reads would have made the orphan quieter rather
// than louder: every other route into unknown_post_timeout is narrated by
// the reconcile_attempt events that follow it, and a create has no
// reconciliation to narrate.
func TestShip_CreateLandedThenProviderErrored_RecordsUnknownAndSaysSo(t *testing.T) {
	l := core.Open(t.TempDir())
	fake := newFakeApplier()
	addr := core.Address{Stack: "payments", Type: "fake_widget", Name: "queue"}

	create := changeCreateJSON(t, addr, `{"value":"q1"}`)
	p := acceptChange(t, l, "payments", []json.RawMessage{create})

	fake.scriptCreateFailureButLanded("q1",
		&TerminalError{Err: errors.New("encode new state: unknown type tftypes.DynamicPseudoType")},
		json.RawMessage(`{"value":"q1"}`))

	var events []ProgressEvent
	ctx := WithProgress(context.Background(), func(ev ProgressEvent) {
		events = append(events, ev)
	})

	sealed, err := Ship(ctx, l, SingleApplierPool(fake, nil), "", p)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}

	ra := sealed.Resources[0]
	if st, _ := ra.LastState(); st != core.ResourceUnknownPostTimeout {
		t.Fatalf("state = %s, want unknown_post_timeout -- the create call was made and its effect is unknown, whatever the diagnostic said", st)
	}

	// The resource really is there. ubx cannot see it, which is exactly why
	// it must not claim the opposite.
	if len(fake.resources) != 1 {
		t.Fatalf("fake.resources = %+v, want the one really-created resource", fake.resources)
	}

	var unverified *ProgressEvent
	for i := range events {
		if events[i].Kind == "unverified" {
			unverified = &events[i]
		}
	}
	if unverified == nil {
		t.Fatal("no unverified event: a create whose outcome is unknown must say so, since nothing else in the receipt will")
	}
	if !strings.Contains(unverified.Detail, "ubx scan") {
		t.Fatalf("unverified detail does not name the recovery: %q", unverified.Detail)
	}
	for _, want := range []string{addr.Stack, addr.Type, addr.Name} {
		if !strings.Contains(unverified.Detail, want) {
			t.Fatalf("unverified detail is missing %q, so the recovery command cannot be run as printed: %q", want, unverified.Detail)
		}
	}
}
