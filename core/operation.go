package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"sync"
)

// Operation returns a view of l for one operation: one call of a tool, or one
// command. It reads the ledger once and folds each resource once, however often it
// is asked (UBI-418). It shares l's store; closing whatever opened l closes it too.
//
// The memory is the operation's, never the process's. A Ledger from Open
// or OpenStore remembers nothing, so the MCP server, which is long-lived
// while the ledger files under it can change (a git pull, a sync, another
// process), checks everything again in the next call. Within an operation:
//
//   - Head always asks the store. Everything is forgotten if it is not the head
//     that was last seen, on Append, and when more becomes known of what the files
//     hold in clear (clear.go).
//   - Nothing is remembered of a chain before all of it has passed ChainFrom's
//     checks. From then on what was checked is used, and not the files.
//   - Read and ReadForExecution read the files each time, so an apply finds an
//     entry that was altered since it began. They hash one again only if its bytes
//     are not those that have passed (UBI-325).
//   - An apply record that a view of l writes is read again. One that somebody else
//     writes is not seen, unless recordedSince is asked.
//
// What it returns is shared by all who ask, so nobody may change it.
//
// Call it once, at the start of the operation, and pass the result to
// everything that operation does.
func (l *Ledger) Operation() *Ledger {
	op := *l
	op.verified = &verifiedSet{}
	op.verified.forget()
	return &op
}

// onContentVerified, when set, is called with the id of every entry Read
// hashes (checkFiledUnder). Tests use it to count how many times an
// operation verifies each entry. Nil in production.
var onContentVerified func(id string)

// verifiedSet is one operation's memory. Every method is safe on a nil set, which
// is how a Ledger outside an operation behaves: it holds nothing and remembers
// nothing.
type verifiedSet struct {
	mu       sync.Mutex
	head     string
	headSeen bool
	clear    int                          // clearPlaces.changes, when this was read
	wrote    int64                        // Ledger.wrote, then
	epoch    int                          // counts what makes something here out of date
	ids      map[string][sha256.Size]byte // the bytes that each entry passed with

	chains   map[string]*knownChain // by the id of the last entry
	whose    map[**Proposal]*knownChain
	creates  map[*Proposal]map[string][]int // which of its creates are of an address
	attempts map[string]*knownAttempts      // by proposal
	numbers  map[string][]int64             // of all attempts, by proposal, or nil
	folds    map[foldKey]foldResult
}

// knownChain is a chain that has passed every check.
type knownChain struct {
	proposals []*Proposal
	at        map[string]int   // each entry's place
	about     map[string][]int // the places of all that name an address
}

type knownAttempts struct {
	inFiles, masked []*ApplyRecord
	sums            map[int64][sha256.Size]byte
}

// foldKey is a chain, which is the first n entries of a known one, and a resource.
type foldKey struct {
	chain **Proposal
	n     int
	addr  Address
}

// forget is for a caller that holds the lock.
func (v *verifiedSet) forget() {
	v.epoch++
	v.ids = map[string][sha256.Size]byte{}
	v.chains, v.whose = map[string]*knownChain{}, map[**Proposal]*knownChain{}
	v.creates = map[*Proposal]map[string][]int{}
	v.attempts, v.numbers = map[string]*knownAttempts{}, nil
	v.folds = map[foldKey]foldResult{}
}

// forgetApplies is for a caller that holds the lock.
func (v *verifiedSet) forgetApplies() {
	v.epoch++
	v.attempts, v.numbers = map[string]*knownAttempts{}, nil
	v.folds = map[foldKey]foldResult{}
}

// holds reports whether id passed Read's check during this operation
// with exactly these bytes.
func (v *verifiedSet) holds(id string, raw []byte) bool {
	if v == nil {
		return false
	}
	sum := sha256.Sum256(raw)
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.ids[id]
	return ok && got == sum
}

// add records that id passed Read's check with these bytes.
func (v *verifiedSet) add(id string, raw []byte) {
	if v == nil {
		return
	}
	sum := sha256.Sum256(raw)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.ids[id] = sum
}

// observeHead forgets everything if head differs from the head last seen.
// The first head seen is only recorded.
func (v *verifiedSet) observeHead(head string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.headSeen && head != v.head {
		v.forget()
	}
	v.head, v.headSeen = head, true
}

// reset forgets everything: this operation has appended, and newHead is
// the head its append left.
func (v *verifiedSet) reset(newHead string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.forget()
	v.head, v.headSeen = newHead, true
}

// memory is l's, locked, and without what was read before more became known of what
// the files hold in clear. It is nil outside an operation.
func (l *Ledger) memory() *verifiedSet {
	v := l.verified
	if v == nil {
		return nil
	}
	changes := l.clear.count()
	v.mu.Lock()
	if v.clear != changes {
		ids := v.ids // what the files hold is the same
		v.forget()
		v.ids, v.clear = ids, changes
	}
	if l.wrote != nil && v.wrote != l.wrote.Load() { // through another view
		v.forgetApplies()
		v.wrote = l.wrote.Load()
	}
	return v
}

// now is for a reader who is about to read files. What it finds is remembered only
// if the epoch is still the same then.
func (l *Ledger) now() int {
	v := l.memory()
	if v == nil {
		return 0
	}
	defer v.mu.Unlock()
	return v.epoch
}

// knownChainTo is the chain that ends at headID, if l has read that.
func (l *Ledger) knownChainTo(headID string) ([]*Proposal, bool) {
	v := l.memory()
	if v == nil {
		return nil, false
	}
	defer v.mu.Unlock()
	if c := v.chains[headID]; c != nil {
		return slices.Clip(c.proposals), true
	}
	// Every earlier one is the beginning of the one that ends at the head.
	if c := v.chains[v.head]; c != nil {
		if i, ok := c.at[headID]; ok {
			return slices.Clip(c.proposals[:i+1]), true
		}
	}
	return nil, false
}

// rememberChain is chain, or the one with the same entries that is known already.
func (l *Ledger) rememberChain(chain []*Proposal, epoch int) []*Proposal {
	if len(chain) == 0 {
		return chain
	}
	v := l.memory()
	if v == nil {
		return chain
	}
	defer v.mu.Unlock()
	if v.epoch != epoch {
		return chain
	}
	last := chain[len(chain)-1].ID
	if c := v.chains[last]; c != nil {
		return slices.Clip(c.proposals)
	}
	c := &knownChain{proposals: chain, at: make(map[string]int, len(chain)), about: map[string][]int{}}
	for i, p := range chain {
		c.at[p.ID] = i
		note := func(addr string) {
			if at := c.about[addr]; len(at) == 0 || at[len(at)-1] != i {
				c.about[addr] = append(at, i)
			}
		}
		creates := map[string][]int{}
		for j, raw := range p.Delta.Creates {
			if addr, ok := createNodeAddress(raw); ok {
				creates[addr.String()] = append(creates[addr.String()], j)
				note(addr.String())
			}
		}
		v.creates[p], v.creates[p.InFiles()] = creates, creates
		for j := range p.Delta.Modifies {
			note(p.Delta.Modifies[j].Target.String())
		}
		for j := range p.Delta.Destroys {
			note(p.Delta.Destroys[j].Address.String())
		}
		for _, in := range p.Resolution.Inputs {
			note(in.Resource)
		}
	}
	v.chains[last], v.whose[&chain[0]] = c, c
	return slices.Clip(chain)
}

// about is where chain has something of addr: a create, a modify, a destroy or an
// input. It is all of chain if that is not one that l has read in this operation.
func (l *Ledger) about(chain []*Proposal, addr Address) []int {
	if len(chain) > 0 {
		if v := l.memory(); v != nil {
			defer v.mu.Unlock()
			if c := v.whose[&chain[0]]; c != nil {
				at := c.about[addr.String()]
				n, _ := slices.BinarySearch(at, len(chain))
				return at[:n:n]
			}
		}
	}
	all := make([]int, len(chain))
	for i := range all {
		all[i] = i
	}
	return all
}

// createsOf is those of delta's creates, which is p's, that can be of addr.
func (l *Ledger) createsOf(p *Proposal, delta *Delta, addr Address) []json.RawMessage {
	v := l.memory()
	if v == nil {
		return delta.Creates
	}
	defer v.mu.Unlock()
	known, ok := v.creates[p]
	if !ok {
		return delta.Creates
	}
	var out []json.RawMessage
	for _, i := range known[addr.String()] {
		out = append(out, delta.Creates[i])
	}
	return out
}

// foldStateOverChain is foldOver, once for each resource and chain in an operation.
func (l *Ledger) foldStateOverChain(chain []*Proposal, addr Address) (foldResult, error) {
	v := l.memory()
	if v == nil || len(chain) == 0 {
		if v != nil {
			v.mu.Unlock()
		}
		return l.foldOver(chain, addr)
	}
	key := foldKey{&chain[0], len(chain), addr}
	known := v.whose[key.chain] != nil
	r, ok := v.folds[key]
	epoch := v.epoch
	v.mu.Unlock()
	if ok {
		return r, nil
	}
	r, err := l.foldOver(chain, addr)
	if err == nil && known {
		v.mu.Lock()
		if v.epoch == epoch {
			v.folds[key] = r
		}
		v.mu.Unlock()
	}
	return r, err
}

// attemptNumbers is ListApplyAttempts. An operation asks a store that is an
// ApplyLister for those of all proposals, the first time.
func (l *Ledger) attemptNumbers(proposalID string) ([]int64, error) {
	ctx := context.Background()
	lister, ok := l.store.(ApplyLister)
	v := l.memory()
	if v == nil || !ok {
		if v != nil {
			v.mu.Unlock()
		}
		return l.store.ListApplyAttempts(ctx, proposalID)
	}
	defer v.mu.Unlock()
	if v.numbers == nil {
		all, err := lister.ListAllApplyAttempts(ctx)
		if err != nil {
			return nil, err
		}
		if v.numbers = all; all == nil {
			v.numbers = map[string][]int64{}
		}
	}
	return slices.Clone(v.numbers[proposalID]), nil
}

func (l *Ledger) knownAttemptsOf(proposalID string) *knownAttempts {
	v := l.memory()
	if v == nil {
		return nil
	}
	defer v.mu.Unlock()
	return v.attempts[proposalID]
}

func (l *Ledger) rememberAttempts(proposalID string, a *knownAttempts, epoch int) {
	if v := l.memory(); v != nil {
		if v.epoch == epoch {
			v.attempts[proposalID] = a
		}
		v.mu.Unlock()
	}
}

// wroteApply forgets what an apply record that l has written changes.
func (l *Ledger) wroteApply(proposalID string, attempt int64) {
	v := l.memory()
	if v != nil {
		defer v.mu.Unlock()
	}
	if l.wrote != nil {
		l.wrote.Add(1)
	}
	if v == nil {
		return
	}
	v.wrote++
	v.epoch++
	delete(v.attempts, proposalID)
	if v.numbers != nil && !slices.Contains(v.numbers[proposalID], attempt) {
		v.numbers[proposalID] = append(v.numbers[proposalID], attempt)
	}
	v.folds = map[foldKey]foldResult{}
}

// recordedSince reports whether the apply records about addr are others than those
// that this operation has read, because another process applies something or has
// done so. Then they are read again. It is for what compares the ledger with the
// resource itself, which can be long after the ledger was read.
func (l *Ledger) recordedSince(addr Address) (bool, error) {
	if l == nil || l.verified == nil {
		return false, nil
	}
	chain, err := l.Chain()
	if err != nil {
		return false, err
	}
	now := l.Operation()
	for _, i := range l.about(chain, addr) {
		p := chain[i]
		if !p.Kind.NeedsApply() {
			continue
		}
		was, err := l.applyRecords(p.ID)
		if err != nil {
			return false, err
		}
		is, err := now.applyRecords(p.ID)
		if err != nil {
			return false, err
		}
		if !maps.Equal(was.sums, is.sums) {
			l.verified.mu.Lock()
			l.verified.forgetApplies()
			l.verified.mu.Unlock()
			return true, nil
		}
	}
	return false, nil
}
