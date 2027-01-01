package cli

import (
	"encoding/json"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// What became of an approved change, in the words the MCP tools use
// (UBI-349). An apply record keeps the executor's own states, and an agent
// that read them as English reported a type error as a timeout and could
// not see that a destroy had been refused. So the outcome of a change is
// said in the words below, and every word a tool returns that is not plain
// on its own, recorded ones included, is explained in the same answer
// (explainWords). Nothing here changes what is recorded.
const (
	outcomeApplied    = "applied"
	outcomePartly     = "partially_applied"
	outcomeFailed     = "failed"
	outcomeRefused    = "refused"
	outcomeUnknown    = "unknown"
	outcomeUnfinished = "unfinished"
	outcomeNotApplied = "not_applied"
	outcomeRecorded   = "recorded"
)

// changeOutcome is what became of p's change to addr. The apply record
// keeps a state per resource, and the latest one across attempts is the
// answer, the same rule core's own fold uses to decide whether a change
// took effect. The proposal's overall outcome cannot stand in for it:
// partially_applied does not say which resources were.
func changeOutcome(kind core.ProposalKind, attempts []*core.ApplyRecord, addr core.Address) string {
	if kind.OnlyRecords() {
		return outcomeRecorded
	}
	outcome := outcomeNotApplied
	// asked is true while the last call to the provider has no known
	// result. A later attempt that did nothing leaves that as open as it was.
	asked := false
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address != addr {
				continue
			}
			st, ok := ra.LastState()
			if !ok {
				continue
			}
			switch st {
			case core.ResourceApplied:
				outcome, asked = outcomeApplied, false
			case core.ResourceFailed:
				// One that ubx could not send says refused, like every
				// other change that never reached the provider (UBI-350).
				if outcome = outcomeFailed; !asked && neverAsked(ra) {
					outcome = outcomeRefused
				}
				asked = false
			case core.ResourceUnknownPostTimeout, core.ResourceStillUnknown:
				outcome, asked = outcomeUnknown, true
			case core.ResourceInFlight:
				outcome, asked = outcomeUnfinished, true
			case core.ResourcePending:
				switch {
				case !a.Sealed() && len(ra.Errors) == 0:
					outcome = outcomeUnfinished
				case asked:
					outcome = outcomeUnknown
				default:
					outcome = outcomeRefused
				}
			default:
				outcome = string(st)
			}
		}
	}
	return outcome
}

// neverAsked reports whether ra went from pending to failed: ubx could not
// send the change, so its attempt neither asked for it nor looked into what
// became of an earlier call.
func neverAsked(ra *core.ResourceApply) bool {
	n := len(ra.Transitions)
	return n == 2 && ra.Transitions[0].State == core.ResourcePending && ra.Transitions[1].State == core.ResourceFailed && len(ra.Reconciliation) == 0
}

// proposalOutcome is what became of p as a whole, out of what became of
// each resource it changes.
func proposalOutcome(p *core.Proposal, attempts []*core.ApplyRecord) string {
	if p.Kind.OnlyRecords() {
		return outcomeRecorded
	}
	n := map[string]int{}
	total := 0
	for _, c := range proposalTargets(p) {
		n[changeOutcome(p.Kind, attempts, c.addr)]++
		total++
	}
	stopped := len(attempts) > 0 && !attempts[len(attempts)-1].Sealed()
	switch {
	case total == 0 && len(attempts) > 0 && !stopped:
		return attempts[len(attempts)-1].Summary.Outcome
	case total > 0 && n[outcomeApplied] == total:
		return outcomeApplied
	case stopped || n[outcomeUnfinished] > 0:
		return outcomeUnfinished
	case n[outcomeApplied] > 0:
		return outcomePartly
	case n[outcomeNotApplied] == total:
		return outcomeNotApplied
	case n[outcomeRefused]+n[outcomeNotApplied] == total:
		return outcomeRefused
	}
	return outcomeFailed
}

type proposalTarget struct {
	addr core.Address
	op   string
}

// proposalTargets is every resource p's delta names, with what it does to
// each. A create that is not shaped like one is left out.
func proposalTargets(p *core.Proposal) []proposalTarget {
	var out []proposalTarget
	for _, raw := range p.Delta.Creates {
		var node struct{ Stack, Type, Name string }
		if json.Unmarshal(raw, &node) == nil && node.Type != "" {
			out = append(out, proposalTarget{core.Address{Stack: node.Stack, Type: node.Type, Name: node.Name}, changeOpCreate})
		}
	}
	for _, m := range p.Delta.Modifies {
		out = append(out, proposalTarget{m.Target, changeOpModify})
	}
	for _, d := range p.Delta.Destroys {
		out = append(out, proposalTarget{d.Address, changeOpDestroy})
	}
	return out
}

// lastError is the last error the attempts recorded for addr, cut to max
// bytes, for a change with this outcome. "" for one that took effect.
func lastError(attempts []*core.ApplyRecord, addr core.Address, outcome string, max int) string {
	if outcome == outcomeApplied || outcome == outcomeRecorded {
		return ""
	}
	msg := ""
	for _, a := range attempts {
		for _, ra := range a.Resources {
			if ra.Address == addr && len(ra.Errors) > 0 {
				msg = ra.Errors[len(ra.Errors)-1].Message
			}
		}
	}
	return cutText(msg, max)
}

// cutText is s, or its first max bytes and a mark that says it was cut.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + " [cut here]"
}

// wordMeanings explains the words that are not plain on their own: the
// outcomes above, and the ones an apply record holds.
var wordMeanings = map[string]string{
	outcomeFailed:     "the change was not made, or is not known to have been; the error says what went wrong. As a step, the detail beside it says whether the provider was asked",
	outcomeRefused:    "ubx stopped before asking the provider for the change, so this did not happen; the error says why",
	outcomeUnknown:    "the provider was asked, and answered with an error or not at all; ubx does not know whether the change was made, so the resource may or may not be as asked. The error says what went wrong",
	outcomeUnfinished: "an apply began and recorded no end: it is still running, or was interrupted",
	outcomeNotApplied: "approved, and no apply has recorded it, so it has not happened",
	outcomeRecorded:   "the approval was all there is to it, and there is nothing to apply: the proposal wrote down infrastructure that was already like this, or, if its kind is settings, the settings of the stack",

	string(core.ResourcePending):            "ubx had not asked the provider for the change yet; as a last step it means it never did",
	string(core.ResourceInFlight):           "ubx was asking the provider for the change",
	string(core.ResourceUnknownPostTimeout): "the call ended without showing whether the change was made. Despite the name it is recorded for any error, and for a destroy that still has to be checked, not only for a timeout; the error beside it, if there is one, says what happened",
	string(core.ResourceStillUnknown):       "ubx could still not tell whether the change was made",

	"inconclusive":                          "among read-backs: this one did not settle whether the change was made",
	executor.OutcomeDestroyed:               "ubx asked for the destroy, and a read after that found nothing there",
	executor.OutcomeAlreadyAbsent:           "it was gone before this change tried to destroy it",
	executor.OutcomeGoneCauseUnknown:        "it is gone, and an earlier attempt had asked for its destroy without learning the result, so nobody can tell whether ubx or someone else removed it",
	executor.OutcomePresentMatches:          "it was there, and as approved",
	executor.OutcomePresentDrifted:          "it was there, but not as approved any more, so ubx did not destroy it",
	executor.OutcomePresentDiffersExcused:   "it was there and not as approved; this change had already run something that depends on it and may have caused the difference, so ubx destroyed it all the same. The detail names what differed",
	executor.OutcomeNeither:                 "an earlier attempt asked for the change and never learned the result, and the resource is now neither as it was nor as asked for, so a person has to look at it. The detail names what differs",
	executor.OutcomeCannotSendAgain:         "the provider returned no value for a sensitive attribute that the change leaves as it is, and ubx could not send that value again, so it did not modify the resource. The error says why",
	executor.OutcomeThere:                   "it was approved to be recorded as gone, and it was there, so nothing was recorded or destroyed",
	executor.OutcomeNotShown:                "an earlier attempt asked for the change and never learned the result, and the provider gives no value back for what it changed, so nobody can tell. The detail names it",
	"provider_reported_success_but_present": "the provider said it had destroyed the resource, and a read still found it",

	wordStateMissing: "the change was made, and what the provider answered couldn't be recorded, so the ledger doesn't have the resource's state. It says why. A scan that a person then records fills it in",

	string(core.ErrorRetryable): "nothing told ubx that applying again would be pointless; it does not mean that it will work",
	string(core.ErrorTerminal):  "applying again would fail the same way until something else changes",

	"cloudtrail_unattributed": "who made this is not on record",
	"audit_unattributed":      "who made this is not on record",

	core.ReasonNoMatchingEvent: "the audit log was read, and holds no matching event",
	core.ReasonDeliveryWindow:  "the audit log was read and held no matching event, but the change may have been too recent to be in it yet",
	core.ReasonNotLogged:       "no audit log was read: the lookup failed, or the provider has none. So it says nothing about who made the change, nor that nobody is on record",
	core.ReasonNoCreationVerbs: "no audit log was searched: ubx does not know which event creates a resource of this type",
	core.ReasonNotRead:         "there is an audit log for this provider, and it could not be read. So who made the change is not known",
	core.ReasonNoAuditLog:      "ubx has no audit log to read for this provider, so nothing was looked up. Who made the change is not known",
	core.ReasonNotConfigured:   "no audit log was read: the stack's settings do not say where it is",
	wordPrograms:               "ubx's own program that ran as the provider, with a version of its own. The version that was approved is that of the provider's schema, and the program worked from that one. The two are numbered apart, so different numbers are no mismatch",
}

// wordStateMissing is the field that says so, and wordPrograms the one with the
// versions of the programs that ran.
const (
	wordStateMissing = "state_missing"
	wordPrograms     = "provider_programs"
)

// words collects the words an answer uses, and explains them.
type words map[string]string

func (w words) add(used ...string) {
	for _, u := range used {
		if meaning, ok := wordMeanings[u]; ok {
			w[u] = meaning
		}
	}
}

// addRecord adds the words of one apply record's entry for a resource.
func (w words) addRecord(ra *core.ResourceApply) {
	for _, t := range ra.Transitions {
		w.add(string(t.State))
	}
	for _, r := range ra.Reconciliation {
		w.add(r.Outcome)
	}
	for _, e := range ra.Errors {
		w.add(string(e.Classification))
	}
	if ra.StateMissing != "" {
		w.add(wordStateMissing)
	}
}
