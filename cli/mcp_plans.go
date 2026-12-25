package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync"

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
type madePlans struct {
	mu     sync.Mutex
	byHash map[string]madePlan
}

type madePlan struct {
	parent string
	data   []byte
}

// keep adds the plan p, whose hash is hash and whose encoding is data.
func (m *madePlans) keep(hash string, p *core.Proposal, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byHash == nil {
		m.byHash = map[string]madePlan{}
	}
	m.byHash[hash] = madePlan{parent: p.Parent, data: append([]byte(nil), data...)}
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

func (m *madePlans) hashes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.byHash))
	for h := range m.byHash {
		out = append(out, h)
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
