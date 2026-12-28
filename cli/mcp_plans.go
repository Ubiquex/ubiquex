package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// madePlans is the plans the plan tool of this running server made for one
// stack and nobody has approved yet, by proposal hash. It is all the
// approval page and why know of pending plans
// (ubiquex-knowledge/decisions/0012-the-page-offers-only-its-own-plans.md).
// The file plan writes is a copy, for people and for `ubx ship`, and
// nothing here reads it: anyone who can write to .ubx/plans/ could
// otherwise put a proposal on the page that ubx did not make (UBI-346).
//
// A plan is kept as the bytes plan wrote, and decoded anew for each reader,
// because accepting a proposal writes to it.
//
// At most maxWaitingPlans are kept (UBI-348).
//
// It also remembers the last maxDeclinedPlans that a human declined, and why
// (UBI-364). That is nowhere else, and is lost when the server stops.
//
// A call of apply can wait until a plan is answered (UBI-366). Whatever takes
// a plan out of byHash wakes it, which is why only leave does that.
type madePlans struct {
	mu       sync.Mutex
	byHash   map[string]madePlan
	made     int // how many keep and decline have added, which orders them
	declines map[string]declinedPlan
	pickedUp []string // see drop
}

// planWait is what the calls that wait for the answer to one plan share.
type planWait struct {
	over     chan struct{} // closed when the plan has left madePlans.byHash
	calls    int
	declined *approval.Declined // set before over is closed, if that is why

	opened bool // the page has shown the plan
	asking bool // a call has the client ask the human to open the page
	told   bool // the agent was told to write the link itself
}

type declinedPlan struct {
	approval.Declined
	change string // see changeKey
	order  int
	again  bool // the plan with this very hash waits again, or did
	heard  bool // a call of apply was waiting for the answer, and got it
}

type madePlan struct {
	parent string
	data   []byte
	change string // see changeKey
	order  int
	wait   *planWait
}

// changeKey is the same for two plans that differ only in when they were made
// and on which ledger head. Both are part of a plan's hash, so somebody who
// plans the same change a second later gets another hash.
func changeKey(p *core.Proposal) string {
	same := *p
	same.Parent, same.Resolution.ResolvedAt = "", ""
	key, err := core.Hash(&same)
	if err != nil {
		return "" // p has a hash, so this one has too
	}
	return key
}

// maxWaitingPlans is how many plans of one stack can wait for approval.
// They are all made on the same ledger head, and approving one drops the
// others, so at most one is ever used and the rest are earlier attempts at
// it. 20 is more attempts than a person will go back through, and keeps the
// memory a stack can take to 20 proposals however often an agent plans.
const maxWaitingPlans = 20

// maxDeclinedPlans is how many declined plans of one stack are remembered.
const maxDeclinedPlans = maxWaitingPlans

// keep adds the plan p, whose hash is hash and whose encoding is data, as
// the newest. It is that too if p was there already. before is the last answer
// if a human declined the same change earlier (changeKey), or nil.
func (m *madePlans) keep(hash string, p *core.Proposal, data []byte) (before *approval.Declined) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byHash == nil {
		m.byHash = map[string]madePlan{}
	}
	m.made++
	wait := &planWait{over: make(chan struct{})}
	if there, ok := m.byHash[hash]; ok {
		wait = there.wait
	}
	m.byHash[hash] = madePlan{parent: p.Parent, data: append([]byte(nil), data...), change: changeKey(p), order: m.made, wait: wait}
	if d, ok := m.declines[hash]; ok {
		d.again = true
		m.declines[hash] = d
	}
	last := 0
	for _, d := range m.declines {
		if d.change == m.byHash[hash].change && d.order > last {
			before, last = &d.Declined, d.order
		}
	}
	return before
}

// leave takes the plan with that hash out of those that wait for a human, and
// wakes the calls that wait for the answer. m.mu is held.
func (m *madePlans) leave(hash string, declined *approval.Declined) {
	plan, ok := m.byHash[hash]
	if !ok {
		return
	}
	delete(m.byHash, hash)
	plan.wait.declined = declined
	close(plan.wait.over)
}

// await joins the calls that wait for the answer to the plan with that hash.
// over is closed once the plan does not wait for a human any more. The caller
// calls done when it stops waiting, whatever the reason, and before it looks at
// the ledger. done is the answer if a human declined, also if the same plan
// waits again by then. ok is false if no such plan waits.
func (m *madePlans) await(hash string) (over <-chan struct{}, done func() *approval.Declined, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	plan, ok := m.byHash[hash]
	if !ok {
		return nil, nil, false
	}
	wait := plan.wait
	wait.calls++
	return wait.over, func() *approval.Declined {
		m.mu.Lock()
		defer m.mu.Unlock()
		wait.calls--
		return wait.declined
	}, true
}

// opened notes that the page has shown the plan with that hash. An agent can
// fetch the page too, so this is only about whether to ask somebody to open it.
func (m *madePlans) opened(hash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if plan, ok := m.byHash[hash]; ok {
		plan.wait.opened = true
	}
}

// openStep is what a call of apply does about a page that nobody has opened.
type openStep int

const (
	openNothing openStep = iota // wait
	openAsk                     // have the client ask, and wait
	openTell                    // end, and have the agent write the link
)

// toOpen is what a call that waits for the plan with that hash does. can says
// whether its client can ask. Of several calls one has it ask at a time, and
// once the agent was told to write the link, none does any more.
//
// After openAsk the caller calls asked when that is over. failed says that the
// client did not open the page: asked then reports whether the agent has to
// write the link, which it has not if somebody opened the page in another way.
func (m *madePlans) toOpen(hash string, can bool) (step openStep, asked func(failed bool) (tell bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	plan, ok := m.byHash[hash]
	if !ok || plan.wait.opened || plan.wait.asking || plan.wait.told {
		return openNothing, nil
	}
	wait := plan.wait
	if !can {
		wait.told = true
		return openTell, nil
	}
	wait.asking = true
	return openAsk, func(failed bool) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		wait.asking = false
		if !failed || wait.opened {
			return false
		}
		wait.told = true
		return true
	}
}

// awaited reports whether a call of apply waits for the answer to the plan with
// that hash, or was waiting when the answer came.
func (m *madePlans) awaited(hash string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if plan, ok := m.byHash[hash]; ok {
		return plan.wait.calls > 0
	}
	if d, ok := m.declines[hash]; ok && !d.again {
		return d.heard
	}
	return slices.Contains(m.pickedUp, hash)
}

// decline takes the plan with that hash out of those that wait, and remembers
// d. It does nothing and returns false if no such plan waits.
func (m *madePlans) decline(hash string, d approval.Declined) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	plan, ok := m.byHash[hash]
	if !ok {
		return false
	}
	m.leave(hash, &d)
	if m.declines == nil {
		m.declines = map[string]declinedPlan{}
	}
	m.made++
	m.declines[hash] = declinedPlan{Declined: d, change: plan.change, order: m.made, heard: plan.wait.calls > 0}
	for len(m.declines) > maxDeclinedPlans {
		delete(m.declines, slices.MinFunc(slices.Collect(maps.Keys(m.declines)), func(a, b string) int { return m.declines[a].order - m.declines[b].order }))
	}
	return true
}

// declined is the answer to the plan with that hash, if a human declined it
// and that very plan has not waited again since. It is nil if not.
func (m *madePlans) declined(hash string) *approval.Declined {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.declines[hash]; ok && !d.again {
		return &d.Declined
	}
	return nil
}

// dropOldest drops plans until max are left, and returns the hashes of those
// it dropped, oldest first.
func (m *madePlans) dropOldest(max int) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	hashes := slices.SortedFunc(maps.Keys(m.byHash), func(a, b string) int { return m.byHash[a].order - m.byHash[b].order })
	dropped := hashes[:len(hashes)-min(max, len(hashes))]
	for _, h := range dropped {
		m.leave(h, nil)
	}
	return dropped
}

// get is the plan with that hash. ok is false if this server made none, or
// has dropped it.
func (m *madePlans) get(hash string) (p *core.Proposal, ok bool, err error) {
	m.mu.Lock()
	made, ok := m.byHash[hash]
	m.mu.Unlock()
	if !ok {
		return nil, false, nil
	}
	p = &core.Proposal{}
	if err := json.Unmarshal(made.data, p); err != nil {
		return nil, true, fmt.Errorf("plan %s: %w", hash, err)
	}
	return p, true, nil
}

// hashes is the plans that wait, and declinedHashes those that declined has.
func (m *madePlans) hashes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.byHash))
}

func (m *madePlans) declinedHashes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for h, d := range m.declines {
		if !d.again {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}

// drop takes out a plan that was approved. The approval is in the ledger by
// then, so a call that this wakes finds it there. The page can say for the last
// maxWaitingPlans of them whether there was such a call.
func (m *madePlans) drop(hash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if plan, ok := m.byHash[hash]; ok && plan.wait.calls > 0 {
		m.pickedUp = append(m.pickedUp, hash)
		m.pickedUp = m.pickedUp[max(0, len(m.pickedUp)-maxWaitingPlans):]
	}
	m.leave(hash, nil)
}

// prune drops every plan not made on head, which can never be approved, as
// pruneUnshippablePlans does for the files. keepHash is the plan just made,
// kept for the reason given there.
func (m *madePlans) prune(head, keepHash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, made := range m.byHash {
		if h != keepHash && made.parent != head {
			m.leave(h, nil)
		}
	}
}
