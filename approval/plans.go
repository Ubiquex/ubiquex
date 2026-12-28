package approval

import (
	"bytes"
	"context"
	"slices"
	"sync"
)

// Plans keeps the plans that wait for a human, and what humans answered when
// they declined one, for each stack that a server serves. MemoryPlans is the
// one `ubx mcp` has. Another program can have one that outlives its server
// (ubiquex-knowledge/decisions/0015-one-engine-two-binaries.md).
//
// It only keeps them. The engine decides everything about a plan, and checks
// what it gets back each time: a plan that is not the one it asked for is
// refused. Nor does Plans know that a call of apply may be waiting. The engine
// asks again when that wait is over, so an answer that another process has kept
// meanwhile is found then.
//
// Only the plan tool may cause an Add: that is why the approval page can offer
// whatever is here (ADR 0012).
//
// Any of these can fail. An error says that the thing asked for is not known or
// may not have been done, and never stands for "there is none". The engine
// passes its text on to the agent, so it must not have credentials in it.
// Calls can come at the same time.
type Plans interface {
	// Add keeps a plan as the newest of its stack. If there is one with that
	// hash already, it takes its place. If a human declined that very plan
	// before, their Answer stays and gets Again.
	Add(ctx context.Context, stack, hash string, plan []byte) error

	// Get is the plan with that hash, as it was given to Add. ok is false if
	// none waits.
	Get(ctx context.Context, stack, hash string) (plan []byte, ok bool, err error)

	// Waiting is the hashes of the plans that wait, oldest first.
	Waiting(ctx context.Context, stack string) ([]string, error)

	// Remove takes a plan out of those that wait. If it is not there, that is
	// no error.
	Remove(ctx context.Context, stack, hash string) error

	// Decline takes the plan with a.Hash out of those that wait and keeps a, in
	// one step. If that plan does not wait, it does nothing and returns false.
	Decline(ctx context.Context, stack string, a Answer) (bool, error)

	// Answers is what Decline has kept, oldest first. The last KeptAnswers of a
	// stack have to be there.
	Answers(ctx context.Context, stack string) ([]Answer, error)
}

// KeptAnswers is how many of the plans of a stack that were declined last are
// remembered.
const KeptAnswers = 20

// Answer is what a human said when they declined a plan.
type Answer struct {
	Hash string
	Declined

	// Change is the engine's, to recognize a later plan for the same change.
	Change string

	// Again says that the plan with this hash has been added again since.
	Again bool
}

// MemoryPlans is Plans in the memory of one process, gone when it ends.
type MemoryPlans struct {
	mu     sync.Mutex
	stacks map[string]*stackPlans
}

type stackPlans struct {
	waiting []keptPlan
	answers []Answer
}

type keptPlan struct {
	hash string
	data []byte
}

func NewMemoryPlans() *MemoryPlans { return &MemoryPlans{stacks: map[string]*stackPlans{}} }

// of is the plans of stack. The caller calls done when it has finished with them.
func (m *MemoryPlans) of(stack string) (s *stackPlans, done func()) {
	m.mu.Lock()
	s = m.stacks[stack]
	if s == nil {
		s = &stackPlans{}
		m.stacks[stack] = s
	}
	return s, m.mu.Unlock
}

func (s *stackPlans) find(hash string) int {
	return slices.IndexFunc(s.waiting, func(p keptPlan) bool { return p.hash == hash })
}

func (s *stackPlans) remove(hash string) bool {
	i := s.find(hash)
	if i < 0 {
		return false
	}
	s.waiting = slices.Delete(s.waiting, i, i+1)
	return true
}

func (m *MemoryPlans) Add(_ context.Context, stack, hash string, plan []byte) error {
	s, done := m.of(stack)
	defer done()
	s.remove(hash)
	s.waiting = append(s.waiting, keptPlan{hash, bytes.Clone(plan)})
	for i := range s.answers {
		if s.answers[i].Hash == hash {
			s.answers[i].Again = true
		}
	}
	return nil
}

func (m *MemoryPlans) Get(_ context.Context, stack, hash string) ([]byte, bool, error) {
	s, done := m.of(stack)
	defer done()
	i := s.find(hash)
	if i < 0 {
		return nil, false, nil
	}
	return bytes.Clone(s.waiting[i].data), true, nil
}

func (m *MemoryPlans) Waiting(_ context.Context, stack string) ([]string, error) {
	s, done := m.of(stack)
	defer done()
	var hashes []string
	for _, p := range s.waiting {
		hashes = append(hashes, p.hash)
	}
	return hashes, nil
}

func (m *MemoryPlans) Remove(_ context.Context, stack, hash string) error {
	s, done := m.of(stack)
	defer done()
	s.remove(hash)
	return nil
}

func (m *MemoryPlans) Decline(_ context.Context, stack string, a Answer) (bool, error) {
	s, done := m.of(stack)
	defer done()
	if !s.remove(a.Hash) {
		return false, nil
	}
	s.answers = slices.DeleteFunc(s.answers, func(b Answer) bool { return b.Hash == a.Hash })
	s.answers = append(s.answers, a)
	if n := len(s.answers) - KeptAnswers; n > 0 {
		s.answers = slices.Delete(s.answers, 0, n)
	}
	return true, nil
}

func (m *MemoryPlans) Answers(_ context.Context, stack string) ([]Answer, error) {
	s, done := m.of(stack)
	defer done()
	return slices.Clone(s.answers), nil
}
