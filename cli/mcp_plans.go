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
type madePlans struct {
	mu       sync.Mutex
	byHash   map[string]madePlan
	made     int // how many keep and decline have added, which orders them
	declines map[string]declinedPlan
}

type declinedPlan struct {
	approval.Declined
	change string // see changeKey
	order  int
	again  bool // the plan with this very hash waits again, or did
}

type madePlan struct {
	parent string
	data   []byte
	change string // see changeKey
	order  int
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
	m.byHash[hash] = madePlan{parent: p.Parent, data: append([]byte(nil), data...), change: changeKey(p), order: m.made}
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

// decline takes the plan with that hash out of those that wait, and remembers
// d. It does nothing and returns false if no such plan waits.
func (m *madePlans) decline(hash string, d approval.Declined) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	plan, ok := m.byHash[hash]
	if !ok {
		return false
	}
	delete(m.byHash, hash)
	if m.declines == nil {
		m.declines = map[string]declinedPlan{}
	}
	m.made++
	m.declines[hash] = declinedPlan{Declined: d, change: plan.change, order: m.made}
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
		delete(m.byHash, h)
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

func (m *madePlans) drop(hash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.byHash, hash)
}

// prune drops every plan not made on head, which can never be approved, as
// pruneUnshippablePlans does for the files. keepHash is the plan just made,
// kept for the reason given there.
func (m *madePlans) prune(head, keepHash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, made := range m.byHash {
		if h != keepHash && made.parent != head {
			delete(m.byHash, h)
		}
	}
}
