package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/ubiquex/ubiquex/core"
)

// What a read of a destroy target before its destroy found, as recorded in
// core.ReconciliationAttempt.Outcome.
const (
	// OutcomePresentMatches: what is there is what was approved. A
	// difference only in how the provider writes a value still matches, and
	// Detail names it.
	OutcomePresentMatches = "present_matches"
	// OutcomePresentDrifted: it is not what was approved, and was not
	// destroyed.
	OutcomePresentDrifted = "present_drifted"
	// OutcomePresentDiffersExcused: it is not what was approved, and was
	// destroyed all the same, because this change had already run something
	// that depends on it and may have caused the difference. Detail says
	// what differs and what ran.
	OutcomePresentDiffersExcused = "present_differs_excused"
	// OutcomeAlreadyAbsent: it was gone before its destroy was attempted.
	OutcomeAlreadyAbsent = "already_absent"
	// OutcomeDestroyed: ubx asked for the destroy, and a read since then
	// found nothing there.
	OutcomeDestroyed = "destroyed"
	// OutcomeGoneCauseUnknown: it is gone, and ubx asked for its destroy,
	// but nothing shows that ubx's call is what removed it (UBI-350).
	OutcomeGoneCauseUnknown = "gone_cause_unknown"
	// OutcomeNeither: a later attempt read back a modify whose result was
	// never learned, and found neither the old value nor the new one
	// (UBI-353). Detail names the attributes.
	OutcomeNeither = "neither_old_nor_new"
	// OutcomeNotShown: a later attempt read back a modify whose result was
	// never learned, and the provider gives no value back for what it changed
	// (UBI-351). Detail names the attributes.
	OutcomeNotShown = "not_shown"
	// OutcomeThere: what was approved to be recorded as gone is there. It was
	// not destroyed (UBI-352).
	OutcomeThere = "there_after_all"
)

// firstRead is what the first check of an attempt found at a destroy
// target, before the attempt applied anything (UBI-341).
type firstRead int

const (
	firstReadNone     firstRead = iota // not read: applied already, or its last attempt is unresolved
	firstReadMatches                   // what was approved
	firstReadExcused                   // different, but an earlier attempt ran a dependent that may be why
	firstReadAbsent                    // not there
	firstReadDrifted                   // different, and nothing this change did can be why
	firstReadThere                     // there, and approved to be recorded as gone
	firstReadUnusable                  // could not be read
)

type destroyCheck struct {
	found firstRead
	comparison
	err   error // firstReadUnusable only
	class core.ErrorClassification
}

// checkDestroyTargets reads every destroy target this attempt may still
// destroy, before the attempt applies anything. A difference found here
// cannot be this attempt's own doing, which one found at the target's own
// step can be: destroying a policy attachment changes its role.
//
// A target already destroyed is not read again. Nor is one whose last
// attempt is unresolved: its step only finds out what happened to that
// attempt, and issues no new destroy.
func checkDestroyTargets(ctx context.Context, l *core.Ledger, pool ApplierPool, p *core.Proposal, nodes []*changeNode, attempts []*core.ApplyRecord, hists map[string]resourceHistory) map[string]destroyCheck {
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		checks = map[string]destroyCheck{}
		sem    = make(chan struct{}, maxParallelShipNodes)
	)
	for _, n := range nodes {
		key := n.addr.String()
		hist := hists[key]
		if n.destroy == nil || hist.unresolved() || hist.hasState && hist.lastState == core.ResourceApplied {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ready, done := GettingReady(ctx)
			defer done()
			c := checkDestroyTarget(ready, l, pool, p, n)
			if ready.Err() != nil { // then what it found is only that
				c = destroyCheck{found: firstReadUnusable, err: errors.New(whyEnded(ready)), class: core.ErrorRetryable}
			}
			if c.found == firstReadDrifted && len(c.Another) == 0 && len(dependentsRun(n, attempts, nil)) > 0 {
				c.found = firstReadExcused
			}
			mu.Lock()
			defer mu.Unlock()
			checks[key] = c
		}()
	}
	wg.Wait()
	return checks
}

func checkDestroyTarget(ctx context.Context, l *core.Ledger, pool ApplierPool, p *core.Proposal, n *changeNode) destroyCheck {
	lookup, expected, ok := destroyTargetFor(p, n.addr)
	if !ok {
		return destroyCheck{found: firstReadUnusable, err: errNoDestroyLookup, class: core.ErrorTerminal}
	}
	source, version := named(n.provider)
	app, providerConfig, err := pool.Get(ctx, source, version)
	if err != nil {
		return destroyCheck{found: firstReadUnusable, err: fmt.Errorf("provider unavailable: %w", err), class: core.ErrorRetryable}
	}
	read, err := core.ReadAndFingerprint(ctx, app, l, n.addr, source, providerConfig, lookup)
	if errors.Is(err, core.ErrResourceUnreadable) {
		return destroyCheck{found: firstReadAbsent}
	}
	if err != nil {
		return destroyCheck{found: firstReadUnusable, err: err, class: core.ErrorRetryable}
	}
	if p.RecordsGone(n.addr) {
		return destroyCheck{found: firstReadThere}
	}
	if c := matchesApproved(ctx, app, *n.destroy, expected, read.State, read.Hash); !c.matches {
		return destroyCheck{found: firstReadDrifted, comparison: c}
	}
	return destroyCheck{found: firstReadMatches}
}

var errNoDestroyLookup = errors.New("no resolution.inputs destroy_target lookup recorded for this resource")

// comparison is what a read of a destroy target has different from the state that
// the approved destroy carries.
type comparison struct {
	matches bool
	diff    []string // the attributes that differ, if it does not match
	written []string // those that are only written differently, if it does
	core.Drift
}

// matchesApproved compares what a read returned with the state the approved
// destroy carries. A difference that is none for `ubx scan` is none here: a provider
// may return null for a value one time and {} the next (UBI-63), and it sets an etag
// as it likes (UBI-426). What the entry says its state is missing is no difference
// either. If the two cannot be compared they do not match.
func matchesApproved(ctx context.Context, app Applier, entry core.DestroyEntry, expectedHash string, observed json.RawMessage, hash string) comparison {
	if hash == expectedHash {
		return comparison{matches: true}
	}
	before, after, err := core.DiffAttributes(entry.State, observed)
	if err != nil {
		return comparison{}
	}
	if entry.StateMissing != "" {
		for path := range after {
			if _, recorded := before[path]; !recorded {
				delete(after, path)
			}
		}
		if len(before) == 0 {
			return comparison{matches: true}
		}
	}
	_, resourceSchemas, err := app.Schema(ctx)
	if err != nil {
		return comparison{diff: attributePaths(before, after)}
	}
	d := core.DriftBetween(entry.Address.Type, before, after, resourceSchemas[entry.Address.Type])
	if !d.None() {
		return comparison{diff: attributePaths(d.Before, d.After), Drift: d}
	}
	written := slices.DeleteFunc(attributePaths(before, after), func(path string) bool { return slices.Contains(d.ServerSet, path) })
	return comparison{matches: true, written: written, Drift: d}
}

// matched is what to record of a match that is not one to the letter.
func (c comparison) matched() string {
	var says []string
	if len(c.written) > 0 {
		says = append(says, "the provider writes these differently, with the same meaning: "+nameAttributes(c.written))
	}
	if len(c.ServerSet) > 0 {
		says = append(says, "these have another value, and only the provider can set them: "+nameAttributes(c.ServerSet))
	}
	return strings.Join(says, ". ")
}

// differs names what differs, and says so if it is another thing.
func (c comparison) differs() string {
	if len(c.Another) == 0 {
		return nameAttributes(c.diff)
	}
	return nameAttributes(c.diff) + ". By its " + nameAttributes(c.Another) + " this is another one, which was made under the same name after the one that was approved for destruction was gone"
}

func attributePaths(before, after map[string]json.RawMessage) []string {
	seen := map[string]bool{}
	var paths []string
	for _, side := range []map[string]json.RawMessage{before, after} {
		for path := range side {
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

// maxNamedAttributes keeps a message readable when the object at the
// lookup is a different one altogether.
const maxNamedAttributes = 10

func nameAttributes(paths []string) string {
	switch {
	case len(paths) == 0:
		return "its state"
	case len(paths) > maxNamedAttributes:
		return fmt.Sprintf("%s and %d more", strings.Join(paths[:maxNamedAttributes], ", "), len(paths)-maxNamedAttributes)
	}
	return strings.Join(paths, ", ")
}

// dependentsRun names the resources n waits for that this change has run
// against the provider, in an earlier attempt or in this one, whose
// apply records so far are in current. Those can have changed n's own
// resource. One that was already absent, or whose call a read-back showed
// never landed, cannot.
func dependentsRun(n *changeNode, attempts []*core.ApplyRecord, current map[string]*core.ResourceApply) []string {
	var ran []string
	for _, dep := range n.dependsOn {
		landed := false
		follow := func(ra *core.ResourceApply) {
			for _, t := range ra.Transitions {
				switch t.State {
				case core.ResourceInFlight:
					landed = true
				case core.ResourceFailed:
					landed = false
				}
			}
		}
		for _, a := range attempts {
			for _, ra := range a.Resources {
				if ra.Address.String() == dep {
					follow(ra)
				}
			}
		}
		if ra := current[dep]; ra != nil {
			follow(ra)
		}
		if landed {
			ran = append(ran, dep)
		}
	}
	return ran
}

// refuseAttempt records an attempt that stopped at the first check, and
// reports whether it did. Every target that is not what was approved, or
// could not be read, says so, and every other resource not yet applied
// says why it was not attempted.
func refuseAttempt(ctx context.Context, rcd *recorder, nodes []*changeNode, hists map[string]resourceHistory, raByAddr map[string]*core.ResourceApply, checks map[string]destroyCheck) (refused bool, err error) {
	var there, drifted, unusable []string
	for _, n := range nodes {
		key := n.addr.String()
		switch c := checks[key]; c.found {
		case firstReadDrifted:
			drifted = append(drifted, fmt.Sprintf("%s (%s)", key, c.differs()))
		case firstReadThere:
			there = append(there, key)
		case firstReadUnusable:
			unusable = append(unusable, key)
		}
	}
	if len(there)+len(drifted)+len(unusable) == 0 {
		return false, nil
	}
	var why []string
	if len(there) > 0 {
		why = append(why, "there, although it was approved to be recorded as gone: "+strings.Join(there, ", "))
	}
	if len(drifted) > 0 {
		why = append(why, "not what was approved for destruction any more: "+strings.Join(drifted, ", "))
	}
	if len(unusable) > 0 {
		why = append(why, "could not be read: "+strings.Join(unusable, ", "))
	}
	stopped := "nothing was applied in this attempt. Before applying anything, ubx reads every resource the change still has to destroy. " + capitalize(strings.Join(why, "; "))

	for _, n := range nodes {
		key := n.addr.String()
		hist, c, ra := hists[key], checks[key], raByAddr[key]
		if hist.hasState && hist.lastState == core.ResourceApplied {
			continue
		}
		if hist.unresolved() {
			// Kept unresolved, so the next attempt still finds out what
			// happened before it tries again.
			rcd.transition(ctx, ra, core.ResourceStillUnknown, "not looked into: "+stopped)
			rcd.tally(core.ResourceStillUnknown)
			continue
		}
		rcd.transition(ctx, ra, core.ResourcePending, "")
		switch c.found {
		case firstReadDrifted:
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{
					At: nowRFC3339(), Outcome: OutcomePresentDrifted, Detail: "differs from what was approved: " + c.differs()})
			})
			rcd.recordErr(ctx, ra, stopped+". "+destroyAgainAdvice, core.ErrorTerminal)
		case firstReadThere:
			rcd.mutate(ra, func(ra *core.ResourceApply) {
				ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: OutcomeThere})
			})
			rcd.recordErr(ctx, ra, thereAfterAll, core.ErrorTerminal)
		case firstReadUnusable:
			rcd.recordErr(ctx, ra, fmt.Sprintf("%s. Reading %s: %v", stopped, key, c.err), c.class)
		default:
			class := core.ErrorRetryable
			if len(there)+len(drifted) > 0 {
				class = core.ErrorTerminal
			}
			rcd.recordErr(ctx, ra, "not attempted: "+stopped, class)
		}
		rcd.tally(core.ResourceFailed)
	}
	return true, rcd.persist()
}

// keepAdvice is how to have the ledger record what is there. The ledger keeps
// it in an error that people read in the CLI and agents through the MCP
// tools, so it says both ways.
const keepAdvice = "first have the ledger record what is there now (in the CLI: `ubx scan --propose adopt`, and ship what it proposes. Over MCP: `plan` with `reconcile`)"

// destroyAgainAdvice is what to do about a destroy target that drifted. A
// destroy is planned from the state the ledger recorded, so planning again
// alone is refused again.
const destroyAgainAdvice = "ubx does not destroy what nobody reviewed. If it should still go, " +
	keepAdvice + ", and then plan and approve the destroy again"

// thereAfterAll is what became of a plan that was to record a resource as
// gone, if it is there.
const thereAfterAll = "not recorded as gone, and not destroyed: the resource is there. This was approved because a read had not found it. Plan it again"

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
