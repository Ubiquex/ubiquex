package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// maxWaitingPlans is how many plans of one stack can wait for approval.
// They are all made on the same ledger head, and approving one drops the
// others, so at most one is ever used and the rest are earlier attempts at
// it. 20 is more attempts than a person will go back through, and keeps what a
// stack can take to 20 proposals however often an agent plans (UBI-348).
const maxWaitingPlans = 20

// maxDeclinedPlans is how many declined plans of one stack are remembered.
const maxDeclinedPlans = approval.KeptAnswers

// The plans that the plan tool made for a stack, and nobody has approved yet,
// are in approval.Plans, with the answers of those who declined one (UBI-364).
// They are all the approval page and why know of pending plans
// (ubiquex-knowledge/decisions/0012-the-page-offers-only-its-own-plans.md).
// The file plan writes is a copy, for people and for `ubx ship`, and
// nothing here reads it: anyone who can write to .ubx/plans/ could
// otherwise put a proposal on the page that ubx did not make (UBI-346).
//
// Only this file uses it. Another program can have an approval.Plans of its
// own, so nothing that comes out of it is believed: waitingPlan checks each
// plan, and the limits are kept here. Whatever takes a plan out also tells
// st.waits, which wakes the calls of apply that wait for the answer.

// alteredPlan is the error for something that was kept as a plan of this stack
// and is not that plan.
type alteredPlan struct{ error }

// waitingPlan is the plan of st with that hash, if it waits for a human. It is
// decoded anew for each caller, because accepting a proposal writes to it. ok
// is false if there is none, and never because of an error.
func (st *servedStack) waitingPlan(ctx context.Context, hash string) (p *core.Proposal, ok bool, err error) {
	data, ok, err := st.set.parts.Plans.Get(ctx, st.Name, hash)
	if err != nil {
		return nil, false, fmt.Errorf("plan %s could not be read from where the waiting plans are kept: %w", hash, err)
	}
	if !ok {
		return nil, false, nil
	}
	p = &core.Proposal{}
	if err := json.Unmarshal(data, p); err != nil {
		return nil, false, alteredPlan{fmt.Errorf("plan %s: %w", hash, err)}
	}
	if p.Stack != st.Name {
		return nil, false, alteredPlan{fmt.Errorf("plan %s is for stack %q, not %q", hash, p.Stack, st.Name)}
	}
	computed, err := core.Hash(p)
	if err != nil {
		return nil, false, alteredPlan{fmt.Errorf("plan %s: %w", hash, err)}
	}
	if computed != hash {
		return nil, false, alteredPlan{fmt.Errorf("the plan kept as %s hashes to %s: it was edited or corrupted after it was made. Ask the agent to plan the change again", hash, computed)}
	}
	return p, true, nil
}

// answers is what humans said about the plans of st that were declined last,
// oldest first.
func (st *servedStack) answers(ctx context.Context) ([]approval.Answer, error) {
	answers, err := st.set.parts.Plans.Answers(ctx, st.Name)
	if err != nil {
		return nil, fmt.Errorf("the plans that were declined could not be read: %w", err)
	}
	return answers[max(0, len(answers)-maxDeclinedPlans):], nil
}

// answerTo is the answer to the plan with that hash, if a human declined it
// and that very plan has not waited again since. It is nil if not. Ask
// waitingPlan first.
func (st *servedStack) answerTo(ctx context.Context, hash string) (*approval.Declined, error) {
	answers, err := st.answers(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range slices.Backward(answers) {
		if a.Hash == hash && !a.Again {
			return &a.Declined, nil
		}
	}
	return nil, nil
}

// planHashes is the hashes of st's plans that wait or were declined. One can be
// there twice.
func (st *servedStack) planHashes(ctx context.Context) ([]string, error) {
	hashes, err := st.set.parts.Plans.Waiting(ctx, st.Name)
	if err != nil {
		return nil, fmt.Errorf("the waiting plans could not be read: %w", err)
	}
	answers, err := st.answers(ctx)
	if err != nil {
		return nil, err
	}
	hashes = slices.Clone(hashes)
	for _, a := range answers {
		if !a.Again {
			hashes = append(hashes, a.Hash)
		}
	}
	return hashes, nil
}

// changeKey is the same for two plans that differ only in when they were made
// and on which ledger head, with its approval. All of it is part of a plan's hash, so somebody who
// plans the same change a second later gets another hash.
func changeKey(p *core.Proposal) string {
	same := *p
	same.Parent, same.ParentAcceptance, same.Resolution.ResolvedAt = "", "", ""
	key, err := core.Hash(&same)
	if err != nil {
		return "" // p has a hash, so this one has too
	}
	return key
}

// keepPlan puts the plan p, whose hash is hash and whose encoding is data, where
// the approval page looks, as the newest. The plan tool is the only caller, and
// this is the only place that does it (ADR 0012).
//
// It makes room first. Every plan that was not made on the ledger's head goes,
// because it can never be approved, as pruneUnshippablePlans does with the
// files. If there are too many then, the oldest go, and dropped names those,
// oldest first.
//
// before is the last answer if a human declined the same change earlier
// (changeKey), or nil. After an error p does not wait, as far as is known here.
func (st *servedStack) keepPlan(ctx context.Context, ledger *core.Ledger, hash string, p *core.Proposal, data []byte) (before *approval.Declined, dropped []string, err error) {
	st.keeping.Lock()
	defer st.keeping.Unlock()
	plans, change := st.set.parts.Plans, changeKey(p)
	answers, err := st.answers(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range answers {
		if a.Change == change {
			before = &a.Declined
		}
	}
	waiting, err := plans.Waiting(ctx, st.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("the waiting plans could not be read: %w", err)
	}
	drop := func(h string) error {
		if err := plans.Remove(ctx, st.Name, h); err != nil {
			return fmt.Errorf("plan %s, which can't be approved any more, could not be dropped: %w", h, err)
		}
		st.waits.end(h, nil)
		return nil
	}
	head, headErr := ledger.Head()
	var others []string
	for _, h := range waiting {
		if h == hash {
			continue
		}
		if headErr == nil {
			// One that was altered stays, for the page and why to say so.
			switch other, ok, err := st.waitingPlan(ctx, h); {
			case errors.As(err, new(alteredPlan)):
			case err != nil:
				return nil, nil, err
			case !ok:
				continue
			case other.Parent != head:
				if err := drop(h); err != nil {
					return nil, nil, err
				}
				continue
			}
		}
		others = append(others, h)
	}
	dropped = others[:max(0, len(others)+1-maxWaitingPlans)]
	for _, h := range dropped {
		if err := drop(h); err != nil {
			return nil, nil, err
		}
	}
	st.waits.keep(append(others[len(dropped):len(others):len(others)], hash), slices.Contains(waiting, hash))
	if err := plans.Add(ctx, st.Name, hash, data); err != nil {
		if len(dropped) > 0 {
			err = fmt.Errorf("%w. These were dropped to make room for it: %s", err, strings.Join(dropped, ", "))
		}
		return nil, nil, fmt.Errorf("the plan could not be kept, so nobody can approve it: %w", err)
	}
	return before, dropped, nil
}

// declinePlan takes the plan with that hash out of those that wait, and has d
// remembered. It does nothing and returns false if no such plan waits. After an
// error nothing is known to be remembered, and nobody may be told that it was.
func (st *servedStack) declinePlan(ctx context.Context, hash string, d approval.Declined) (bool, error) {
	p, ok, err := st.waitingPlan(ctx, hash)
	if !ok || err != nil {
		return false, err
	}
	ok, err = st.set.parts.Plans.Decline(ctx, st.Name, approval.Answer{Hash: hash, Declined: d, Change: changeKey(p)})
	if err != nil {
		return false, fmt.Errorf("the answer could not be kept: %w", err)
	}
	if ok {
		st.waits.end(hash, &d)
	}
	return ok, nil
}

// tidyTimeout is how long it may take to drop a plan that was approved.
const tidyTimeout = 10 * time.Second

// planApproved drops a plan that was approved. The approval is in the ledger by
// then, so a call that this wakes finds it there. If the plan can't be dropped
// it does no harm: the ledger is asked first everywhere, and the next plan
// drops it.
func (st *servedStack) planApproved(hash string) {
	ctx, cancel := context.WithTimeout(context.Background(), tidyTimeout)
	defer cancel()
	_ = st.set.parts.Plans.Remove(ctx, st.Name, hash)
	st.waits.approved(hash)
}

// planWaits is what one running server knows about the calls of apply that wait
// for a human's answer to a plan (UBI-366), by the plan's hash. None of it is
// about the plan itself, and none has to outlive the server. A hash that is not
// here is one that nobody waited for or opened yet.
type planWaits struct {
	mu     sync.Mutex
	byHash map[string]*planWait

	// The last plans that were approved and declined while a call waited.
	heardYes, heardNo []string
}

// planWait is what the calls that wait for the answer to one plan share.
type planWait struct {
	over     chan struct{} // closed when the plan does not wait any more
	calls    int
	declined *approval.Declined // set before over is closed, if that is why

	opened bool // the page has shown the plan
	asking bool // a call has the client ask the human to open the page
	told   bool // the agent was told to write the link itself
}

// of is the planWait for hash. w.mu is held.
func (w *planWaits) of(hash string) *planWait {
	if w.byHash == nil {
		w.byHash = map[string]*planWait{}
	}
	if w.byHash[hash] == nil {
		w.byHash[hash] = &planWait{over: make(chan struct{})}
	}
	return w.byHash[hash]
}

// join adds a call to those that wait for the answer to the plan with that
// hash. Join before looking whether the plan waits, so that nothing is missed.
// over is closed once this server has taken it out of those that wait. The
// caller calls done when it stops waiting, whatever the reason, and before it
// looks at the ledger. done is the answer if a human declined here, also if the
// same plan waits again by then.
func (w *planWaits) join(hash string) (over <-chan struct{}, done func() *approval.Declined) {
	w.mu.Lock()
	defer w.mu.Unlock()
	wait := w.of(hash)
	wait.calls++
	return wait.over, func() *approval.Declined {
		w.mu.Lock()
		defer w.mu.Unlock()
		wait.calls--
		if w.byHash[hash] == wait && wait.calls == 0 && !wait.opened && !wait.asking && !wait.told {
			delete(w.byHash, hash)
		}
		return wait.declined
	}
}

// end is for a plan that does not wait for a human any more. It wakes the calls
// that wait for the answer. heard says whether there was one.
func (w *planWaits) end(hash string, declined *approval.Declined) (heard bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	wait := w.byHash[hash]
	if wait != nil {
		delete(w.byHash, hash)
		wait.declined = declined
		close(wait.over)
	}
	heard = wait != nil && wait.calls > 0
	if declined != nil && heard {
		w.heardNo = remember(w.heardNo, hash, maxDeclinedPlans)
	}
	return heard
}

// approved is end for a plan that was approved.
func (w *planWaits) approved(hash string) {
	if !w.end(hash, nil) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.heardYes = remember(w.heardYes, hash, maxWaitingPlans)
}

// remember is hashes with hash as the last, and max of them at most.
func remember(hashes []string, hash string, max int) []string {
	hashes = append(hashes, hash)
	if len(hashes) > max {
		hashes = hashes[len(hashes)-max:]
	}
	return hashes
}

// keep is for a new plan, the last of hashes, which are all that wait now. It
// forgets what no plan or call is behind any more. waited says that the new one
// was there already: then its calls go on waiting, and whoever opened it has.
func (w *planWaits) keep(hashes []string, waited bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	hash := hashes[len(hashes)-1]
	for h, wait := range w.byHash {
		if wait.calls == 0 && (!slices.Contains(hashes, h) || h == hash && !waited) {
			delete(w.byHash, h)
		}
	}
	w.heardNo = slices.DeleteFunc(w.heardNo, func(h string) bool { return h == hash })
}

// awaited reports whether a call of apply waits for the answer to the plan with
// that hash, or was waiting when the answer came.
func (w *planWaits) awaited(hash string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if wait := w.byHash[hash]; wait != nil {
		return wait.calls > 0
	}
	return slices.Contains(w.heardYes, hash) || slices.Contains(w.heardNo, hash)
}

// opened notes that the page has shown the plan with that hash. An agent can
// fetch the page too, so this is only about whether to ask somebody to open it.
func (w *planWaits) opened(hash string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.of(hash).opened = true
}

// openStep is what a call of apply does about a page that nobody has opened.
type openStep int

const (
	openNothing openStep = iota // wait
	openAsk                     // have the client ask, and wait
	openTell                    // end, and have the agent write the link
)

// toOpen is what a call that has joined the wait for the plan with that hash
// does. can says whether its client can ask. Of several calls one has it ask at
// a time, and once the agent was told to write the link, none does any more.
//
// After openAsk the caller calls asked when that is over. failed says that the
// client did not open the page: asked then reports whether the agent has to
// write the link, which it has not if somebody opened the page in another way.
func (w *planWaits) toOpen(hash string, can bool) (step openStep, asked func(failed bool) (tell bool)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	wait := w.of(hash)
	if wait.opened || wait.asking || wait.told {
		return openNothing, nil
	}
	if !can {
		wait.told = true
		return openTell, nil
	}
	wait.asking = true
	return openAsk, func(failed bool) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		wait.asking = false
		if !failed || wait.opened {
			return false
		}
		wait.told = true
		return true
	}
}
