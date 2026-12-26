package cli

import (
	"context"
	"encoding/json"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// What why says about how a change was applied (UBI-349): what
// `ubx why` prints under each attempt, so that nothing about a failed apply
// is left to a command only a person can run.

// servedSteps is what every attempt recorded, newest attempt first, for
// each resource or for addr alone.
func servedSteps(attempts []*core.ApplyRecord, addr *core.Address) []whyServedSteps {
	var out []whyServedSteps
	for i := len(attempts) - 1; i >= 0; i-- {
		for _, ra := range attempts[i].Resources {
			if addr != nil && ra.Address != *addr {
				continue
			}
			out = append(out, whyServedSteps{Attempt: attempts[i].Attempt, Address: ra.Address.String(),
				Steps: ra.Transitions, ReadBacks: ra.Reconciliation, Errors: ra.Errors,
				SentAgainUnchanged: ra.SentAgainUnchanged, NotKnown: ra.NotKnown})
		}
	}
	return out
}

// servedRuns is each attempt's own outcome, newest first: what it did, not
// what the change had come to by then.
func servedRuns(p *core.Proposal, attempts []*core.ApplyRecord) []whyServedRun {
	var out []whyServedRun
	for i := len(attempts) - 1; i >= 0; i-- {
		run := whyServedRun{Attempt: attempts[i].Attempt, Outcome: proposalOutcome(p, attempts[i:i+1])}
		if s := attempts[i].Summary; s != nil {
			run.FinishedAt = s.FinishedAt
		}
		out = append(out, run)
	}
	return out
}

// limitAnswer leaves out of records what does not fit in one answer.
func limitAnswer(records []whyServedRecord) error {
	if err := limitSteps(records, whyMaxStepBytes); err != nil {
		return err
	}
	return limitValues(records, whyMaxValueBytes)
}

// limitSteps leaves out the steps that do not fit in max bytes. Those with
// an error go in first, over all the records, and then the rest, newest
// first both times: an apply that worked has little to say.
func limitSteps(records []whyServedRecord, max int) error {
	left := max
	keep := map[[2]int]bool{}
	for _, withError := range []bool{true, false} {
		for i := range records {
			if records[i].Applied == nil {
				continue
			}
			for j, s := range records[i].Applied.Steps {
				if (len(s.Errors) > 0) != withError {
					continue
				}
				b, err := json.Marshal(s)
				if err != nil {
					return err
				}
				if len(b) <= left {
					left -= len(b)
					keep[[2]int{i, j}] = true
				}
			}
		}
	}
	for i := range records {
		a := records[i].Applied
		if a == nil {
			continue
		}
		var kept []whyServedSteps
		for j, s := range a.Steps {
			if keep[[2]int{i, j}] {
				kept = append(kept, s)
			}
		}
		a.StepsOmitted, a.Steps = len(a.Steps)-len(kept), kept
	}
	return nil
}

// whyWords explains the words records use.
func whyWords(records []whyServedRecord) words {
	w := words{}
	for _, rec := range records {
		if rec.Attribution != nil {
			w.add(rec.Attribution.UnattributedReason)
		}
		for _, s := range rec.Sources {
			w.add(s.Kind, s.Reason)
		}
		for _, c := range rec.Changes {
			w.add(c.Outcome)
		}
		if rec.Applied == nil {
			continue
		}
		w.add(rec.Applied.Outcome)
		for _, run := range rec.Applied.Runs {
			w.add(run.Outcome)
		}
		for _, s := range rec.Applied.Steps {
			w.addRecord(&core.ResourceApply{Transitions: s.Steps, Reconciliation: s.ReadBacks, Errors: s.Errors})
		}
	}
	return w
}

// servedPins walks the ledgers p's $cross references read, as `ubx why`
// does, through the served stacks only. unread is why it could not.
func servedPins(ctx context.Context, st *servedStack, p *core.Proposal) (pins []whyServedPin, unread string) {
	hops, err := resolver.WalkPinChain(ctx, p, st.set.ledgerScope())
	if err != nil {
		return nil, err.Error()
	}
	for _, h := range hops {
		pins = append(pins, whyServedPin{Resource: h.Resource, Ledger: core.LedgerName(h.LedgerDir), PinnedHead: h.PinnedHead, CurrentHead: h.CurrentHead, Moved: h.Stale})
	}
	return pins, ""
}
