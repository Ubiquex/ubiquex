package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// ChainFinding is one thing VerifyChain found wrong -- never a Go error on
// its own (a broken chain is a real, reportable outcome, not a tool
// failure), always attributed to the proposal it's about so a caller can
// point a human at exactly what to look at.
type ChainFinding struct {
	ProposalID string
	Kind       string
	Detail     string
}

// Chain finding kinds -- exported so a caller (ubx verify's own CLI layer)
// can branch on them without string-matching Detail's own free text.
const (
	FindingHashMismatch      = "hash_mismatch"
	FindingTaintedDescendant = "tainted_descendant"
	FindingMissingParent     = "missing_parent"
	FindingCorruptEntry      = "corrupt_entry"
	FindingCycle             = "cycle"
	FindingRedactedMalformed = "redacted_malformed"
	FindingCorruptApply      = "corrupt_apply"
	FindingApplyHashMismatch = "apply_hash_mismatch"
	FindingApplyChainBreak   = "apply_chain_break"
	FindingSettingsMismatch  = "settings_mismatch"
	FindingMisplacedEntry    = "misplaced_entry"

	// FindingAcceptanceMismatch is an entry with another approval than what came
	// after it names. It is said of the entry whose approval was changed.
	FindingAcceptanceMismatch = "acceptance_mismatch"
)

// VerifyResult is VerifyChain's own report.
type VerifyResult struct {
	ProposalsChecked int
	ChainIntact      bool
	Findings         []ChainFinding

	// UncoveredApproval is the id of the newest entry if nothing covers its approval
	// yet, neither an entry after it nor an apply, or "". That is no finding, and
	// VerifyChain can't say whether that approval was changed.
	UncoveredApproval string

	// Proposals holds every proposal VerifyChain actually managed to read,
	// oldest-first (the same order Ledger.Chain returns) -- a proposal
	// that failed to read at all (missing_parent/corrupt_entry) has no
	// object to include and is represented only by its own Finding. A
	// caller that needs to re-derive acceptance per proposal (ubx verify's
	// own CLI layer) walks this list rather than re-reading the ledger a
	// second time.
	Proposals []*Proposal
}

// VerifyChain independently re-verifies l's own entire chain, offline: every
// proposal's content hash against its own id, the parent-link walk itself
// (never trusting Ledger.Chain's own all-or-nothing error return, so one
// broken link is a reported Finding, not a command crash), every sealed
// apply record's own hash and its prior-sealed-attempt chaining, and every
// $redacted marker's own inner shape. Never touches a provider, never
// needs credentials -- a pure read over data the ledger already has.
//
// Returns a non-nil error only when verification couldn't even start (the
// head pointer itself is unreadable/corrupt, UBI-20's exit-2 territory) --
// an empty ledger (no head at all) is not an error, it's a trivially
// intact zero-proposal result.
//
// An approval is in no hash of its own entry. What comes after the entry names it, and
// so does an apply on it (FindingAcceptanceMismatch). Somebody who writes all of that
// again leaves nothing to find here, only another head.
//
// A tampered proposal (its own stored bytes no longer hash to its own id)
// doesn't just fail its own check: every later proposal in the chain --
// built on top of it, whether or not any of THEIR own bytes were also
// touched -- is flagged FindingTaintedDescendant too. This is deliberate,
// not over-reporting: a later proposal's own hash/parent fields can check
// out perfectly while still resting on corrupted history, and a human
// reading the report needs to know that, not just which one file changed.
func VerifyChain(l *Ledger) (*VerifyResult, error) {
	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	epoch := l.now()

	result := &VerifyResult{ChainIntact: true}
	if head == "" {
		return result, nil
	}

	type step struct {
		id string
		p  *entry
	}
	var steps []step
	seen := make(map[string]bool)
	id := head
	for id != "" {
		if seen[id] {
			result.Findings = append(result.Findings, ChainFinding{
				ProposalID: id,
				Kind:       FindingCycle,
				Detail:     "parent chain cycles back to an already-visited proposal -- walk stopped here",
			})
			result.ChainIntact = false
			break
		}
		seen[id] = true

		// Unverified on purpose: the hash is recomputed below and a
		// mismatch is a finding, not a reason to stop the walk.
		p, rerr := l.readUnverified(id)
		if errors.Is(rerr, ErrLedgerFromBefore) || errors.Is(rerr, ErrLedgerEntryNewerFormat) {
			// This says nothing about the ledger, so it is no finding.
			return nil, fmt.Errorf("verify: %w", rerr)
		}
		if rerr != nil {
			kind := FindingCorruptEntry
			detail := rerr.Error()
			if errors.Is(rerr, ErrProposalNotFound) {
				kind = FindingMissingParent
				if len(steps) == 0 {
					// This is the head itself, not some deeper parent link
					// found mid-history -- the UBI-64 teaching diagnosis
					// applies directly, not just "some proposal is missing."
					detail = l.brokenHeadDetail(id, false)
				}
			}
			result.Findings = append(result.Findings, ChainFinding{
				ProposalID: id,
				Kind:       kind,
				Detail:     detail,
			})
			result.ChainIntact = false
			break
		}
		steps = append(steps, step{id: id, p: p})
		id = p.Parent
	}

	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}

	reported := map[string]bool{}
	approval := func(e *entry, says string) {
		if says == "" || reported[e.ID] {
			return
		}
		reported[e.ID] = true
		result.Findings = append(result.Findings, ChainFinding{ProposalID: e.ID, Kind: FindingAcceptanceMismatch, Detail: says})
		result.ChainIntact = false
	}

	tainted := false
	// The entries before the one at hand that are where they belong. Only their
	// settings are ever the stack's, so only they are what later settings are
	// compared with. One that is misplaced is reported, and its settings can be
	// another stack's or not there at all.
	var placed []*Proposal
	whole := len(steps) > 0 && steps[0].p.Parent == ""
	before := false // whether this ledger is one from before v0.1.0
	for i, s := range steps {
		result.ProposalsChecked++
		shown, err := l.mask(s.p.Proposal)
		if err != nil {
			return nil, fmt.Errorf("verify: %w", err)
		}
		result.Proposals = append(result.Proposals, shown)

		recomputed, herr := Hash(s.p.Proposal)
		hashOK := herr == nil && recomputed == s.id
		switch {
		case !hashOK:
			if err := refuseNewerEntry(s.p.raw, s.id); err != nil {
				// This says nothing about the ledger, so it is no finding.
				return nil, fmt.Errorf("verify: %w", err)
			}
			detail := fmt.Sprintf("recomputed content hash %s does not match its own id", recomputed)
			if herr != nil {
				detail = fmt.Sprintf("recomputing content hash failed: %v", herr)
			}
			result.Findings = append(result.Findings, ChainFinding{ProposalID: s.id, Kind: FindingHashMismatch, Detail: detail})
			result.ChainIntact = false
			tainted = true
		case tainted:
			result.Findings = append(result.Findings, ChainFinding{
				ProposalID: s.id,
				Kind:       FindingTaintedDescendant,
				Detail:     "this proposal's own hash checks out, but it extends a chain that already contains a tampered proposal",
			})
			result.ChainIntact = false
		}

		if whole && hashOK && !tainted {
			var first *Proposal
			if i > 0 {
				first = steps[0].p.Proposal
			}
			kind, says := FindingMisplacedEntry, misplaced(s.p.Proposal, first)
			if fromBefore(s.p.Proposal, i) {
				says += ": " + ErrLedgerFromBefore.Error()
				before = true
			} else if before && says == namesNoApproval {
				says = "" // no entry of that ledger does, and it is said once
			}
			// The approver was shown what the settings were before. The ledger
			// has to say the same. If nothing before it is where it belongs, there
			// is nothing to compare it with, and that is reported already.
			if says == "" {
				if !before && s.p.Kind == KindSettings && settingsIn(placed) != nil {
					var err error
					if says, err = settingsMismatch(placed, s.p.Proposal); err != nil {
						return nil, fmt.Errorf("verify: %w", err)
					}
					kind = FindingSettingsMismatch
				}
				placed = append(placed, s.p.Proposal)
			}
			if says != "" {
				result.Findings = append(result.Findings, ChainFinding{ProposalID: s.id, Kind: kind, Detail: says})
				result.ChainIntact = false
			}
		}
		for _, path := range malformedRedactedPaths(s.p.Proposal) {
			result.Findings = append(result.Findings, ChainFinding{
				ProposalID: s.id,
				Kind:       FindingRedactedMalformed,
				Detail:     fmt.Sprintf("%s: not a well-formed {%q: {%q: <64-hex sha256>}} marker", path, RedactedMarkerKey, "sha256"),
			})
			result.ChainIntact = false
		}

		// What a sound entry names is the approval its parent had. If the parent has
		// another one now, it is the parent that was edited.
		if hashOK && i > 0 && s.p.ParentAcceptance != "" {
			approval(steps[i-1].p, steps[i-1].p.acceptanceSays(s.p))
		}
		approval(s.p, s.p.acceptanceSays(nil))

		applyFindings, appliedOn, aerr := verifyApplyChain(l, s.id)
		if aerr != nil && !errors.Is(aerr, ErrCorruptApplyRecord) {
			// This says nothing about the ledger, so it is no finding.
			return nil, fmt.Errorf("verify: proposal %s: %w", s.id, aerr)
		}
		if aerr != nil {
			result.Findings = append(result.Findings, ChainFinding{ProposalID: s.id, Kind: FindingCorruptApply, Detail: aerr.Error()})
			result.ChainIntact = false
		}
		if len(applyFindings) > 0 {
			result.Findings = append(result.Findings, applyFindings...)
			result.ChainIntact = false
		}
		says, covered := s.p.appliedOnSays(appliedOn)
		approval(s.p, says)
		if i == len(steps)-1 && !covered && !reported[s.id] {
			result.UncoveredApproval = s.id
		}
	}

	if l.verified != nil && result.ChainIntact {
		// Whoever asked goes on to use the chain in the same operation, so it is not
		// read again. Each entry's hash was checked above.
		chain := make([]*entry, len(steps))
		for i, s := range steps {
			if s.p.ID != s.id { // which Read refuses
				return result, nil
			}
			e := *s.p
			e.Proposal = result.Proposals[i]
			chain[i] = &e
		}
		if l.checkEntries(chain) == nil { // or else Chain says what is wrong
			for _, s := range steps {
				l.verified.add(s.id, s.p.raw)
			}
			l.rememberChain(proposalsOf(chain), epoch)
		}
	}
	return result, nil
}

// verifyApplyChain re-verifies proposalID's own sealed apply-attempt chain:
// each sealed record's own ApplyHash against its own id, and its own
// Parent against the id of the most recently SEALED attempt before it --
// BeginApply's own exact linkage rule (core/apply.go), not a naive N/N-1
// walk: a crashed, never-sealed attempt bumps the attempt counter but is
// never itself a valid parent, so a legitimate crash-and-retry sequence
// must not be flagged as a broken chain.
//
// sound is the attempts without those whose own hash is wrong.
func verifyApplyChain(l *Ledger, proposalID string) (findings []ChainFinding, sound []*ApplyRecord, err error) {
	attempts, err := l.applyAttempts(proposalID)
	if err != nil {
		return nil, nil, err
	}

	var lastSealedID string
	for _, a := range attempts {
		if !a.Sealed() {
			sound = append(sound, a)
			continue
		}
		recomputed, herr := ApplyHash(a)
		if herr != nil || recomputed != a.ID {
			detail := fmt.Sprintf("attempt %d: recomputed apply-record hash %s does not match its own id %s", a.Attempt, recomputed, a.ID)
			if herr != nil {
				detail = fmt.Sprintf("attempt %d: recomputing apply-record hash failed: %v", a.Attempt, herr)
			}
			findings = append(findings, ChainFinding{ProposalID: proposalID, Kind: FindingApplyHashMismatch, Detail: detail})
		} else {
			sound = append(sound, a)
		}
		if a.Parent != lastSealedID {
			findings = append(findings, ChainFinding{
				ProposalID: proposalID,
				Kind:       FindingApplyChainBreak,
				Detail:     fmt.Sprintf("attempt %d: parent %q, want %q (the most recently sealed attempt before it)", a.Attempt, a.Parent, lastSealedID),
			})
		}
		lastSealedID = a.ID
	}
	return findings, sound, nil
}

// malformedRedactedPaths walks p's own full JSON tree (map keys visited in
// sorted order -- CLAUDE.md's own "no map-iteration ordering" determinism
// rule, load-bearing here since Findings order feeds directly into --json
// output) looking for every "$redacted" marker and reports the dotted
// path of any whose own inner shape isn't exactly {"sha256": "<64-hex>"}
// -- IsRedactedValue only ever checked the OUTER shape (core/redacted.go),
// nothing anywhere has checked the inner one until now.
func malformedRedactedPaths(p *Proposal) []string {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	tree, err := decodeAny(raw)
	if err != nil {
		return nil
	}

	var bad []string
	var walk func(v interface{}, path string)
	walk = func(v interface{}, path string) {
		switch t := v.(type) {
		case map[string]interface{}:
			if inner, ok := t[RedactedMarkerKey]; ok && len(t) == 1 {
				if !wellFormedRedactedInner(inner) {
					bad = append(bad, path)
				}
				return
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(t[k], path+"."+k)
			}
		case []interface{}:
			for i, vv := range t {
				walk(vv, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(tree, "$")
	return bad
}

func wellFormedRedactedInner(inner interface{}) bool {
	m, ok := inner.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	sha, ok := m["sha256"].(string)
	if !ok {
		return false
	}
	return IsHash(sha)
}
