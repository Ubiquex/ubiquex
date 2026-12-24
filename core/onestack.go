package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// onlyStack is what OnlyStack binds a Ledger view to.
type onlyStack struct {
	stack   string
	refusal error
}

// refuses reports whether an entry of stack is one the view must not
// serve. Safe on nil, which is a Ledger bound to no stack.
func (o *onlyStack) refuses(stack string) bool {
	return o != nil && stack != o.stack
}

// OnlyStack returns a view of l for a caller that may use the ledger only
// if every proposal in its chain is stack's. A git-local ledger can hold
// several stacks in one chain; `ubx mcp` does not serve one that does
// (ubiquex-knowledge/decisions/0011-mcp-serves-one-stack-per-ledger.md).
//
// Every walk of the chain through the view (Chain, ChainFrom and all the
// folds built on them, and VerifyChain) returns refusal, wrapped, as soon
// as it meets another stack's proposal. So a caller that folds the chain
// before it uses anything needs no walk of its own to check. One that
// answers from a single entry or from the head calls CheckOnlyStack first:
// Read and Head look at no more than they are asked for.
//
// An entry is another stack's only if it still hashes to its id. The stack
// field of an altered entry is as untrusted as the rest of it, so such an
// entry keeps the error it has without the view.
//
// l itself is not changed, and the CLI, which works on a shared ledger as
// it always has, never calls this.
func (l *Ledger) OnlyStack(stack string, refusal error) *Ledger {
	view := *l
	view.only = &onlyStack{stack: stack, refusal: refusal}
	return &view
}

// CheckOnlyStack walks the chain now and returns OnlyStack's refusal if it
// holds another stack's proposal. It decodes each entry's stack and parent
// and nothing else, and hashes only an entry that names another stack, so
// it costs much less than a fold.
//
// It reports nothing about an entry that is missing, does not parse or no
// longer hashes to its id: those have their own errors, which the reads
// that need the entry give. Past an altered entry it follows the parent
// the entry names, since the rest of the chain can still show another
// stack. A store that fails to answer is an error, because then nothing
// has been checked.
//
// On a Ledger that is not an OnlyStack view there is nothing to check.
func (l *Ledger) CheckOnlyStack() error {
	if l.only == nil {
		return nil
	}
	head, err := l.Head()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for id := head; id != "" && !seen[id]; {
		seen[id] = true
		b, err := l.store.ReadProposal(context.Background(), id)
		if errors.Is(err, ErrStoreObjectNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read proposal %s: %w", id, err)
		}
		var entry struct {
			Stack  string `json:"stack"`
			Parent string `json:"parent"`
		}
		if json.Unmarshal(b, &entry) != nil {
			return nil
		}
		if l.only.refuses(entry.Stack) {
			if _, err := l.Read(id); err == nil {
				return l.only.refusal
			}
		}
		id = entry.Parent
	}
	return nil
}
