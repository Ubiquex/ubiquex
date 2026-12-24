package core

import (
	"crypto/sha256"
	"sync"
)

// Operation returns a view of l for one operation, an apply say, that
// remembers which proposals Read has already checked against their ids
// (ADR 0009 part 1), so walking the chain a second or third time in the
// same operation does not hash every entry again (UBI-325). It shares l's
// store; closing whatever opened l closes it too.
//
// The memory is the operation's, never the process's. A Ledger from Open
// or OpenStore remembers nothing, so the MCP server, which is long-lived
// while the ledger files under it can change (a git pull, a sync, another
// process), always checks. Within an operation it is still conservative:
//
//   - It remembers the raw bytes each entry passed with, as a digest, and
//     hashes an entry in full again whenever its bytes differ. So a file
//     altered between two reads in the same operation is checked, not
//     trusted.
//   - It forgets everything on Append, and whenever Head returns a head
//     other than the one it last saw.
//
// Call it once, at the start of the operation, and pass the result to
// everything that operation does: the gate (ReadForExecution), and
// executor.Ship, whose own gate and state folds then read through it.
func (l *Ledger) Operation() *Ledger {
	op := *l
	op.verified = &verifiedSet{ids: map[string][sha256.Size]byte{}}
	return &op
}

// onContentVerified, when set, is called with the id of every entry Read
// hashes (checkFiledUnder). Tests use it to count how many times an
// operation verifies each entry. Nil in production.
var onContentVerified func(id string)

// verifiedSet is one operation's memory of verified entries. Every method
// is safe on a nil set, which is how a Ledger outside an operation
// behaves: it holds nothing and remembers nothing.
type verifiedSet struct {
	mu       sync.Mutex
	head     string
	headSeen bool
	ids      map[string][sha256.Size]byte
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
		v.ids = map[string][sha256.Size]byte{}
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
	v.ids = map[string][sha256.Size]byte{}
	v.head, v.headSeen = newHead, true
}
