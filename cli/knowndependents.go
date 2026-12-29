package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
)

// known_dependents: where the cross-stack orphan check gets its
// neighbours from.
//
// Resolving a destroy walks each named neighbour ledger for a
// cross_stack_pin naming the address being destroyed, and refuses if it
// finds one (core/resolver/destroys.go). The neighbours have to be named
// by hand, because the producing stack has no index of who has pinned
// against it: pins are recorded in the CONSUMING stack's ledger, so the
// stack being asked to destroy something cannot enumerate its own
// dependents. ubiquex-knowledge/docs/engine/resolver.md's UBI-30 amendment chose an explicit list
// over inventing a registry, and ubiquex-knowledge/docs/engine/schema.md still carries the
// missing piece ("cross-stack workspace index format") as an open
// question.
//
// Until this existed, that list was `--known-dependent` and nothing
// else: a repeatable flag, remembered per invocation, by a human, at the
// exact moment they were destroying something. Naming zero neighbours is
// recorded honestly as status "not_performed" rather than passed off as
// a real check, but an honest record of a check nobody ran is not the
// same as running it.
//
// So the settings of a stack say which those are. The flag adds to them and
// takes none away: one that dropped them would turn "check here too" into "check
// only here", which is the wrong direction for a safety check to fail in. There is
// no flag that skips the check, and a ledger that can't be opened refuses the
// destroy (resolver.crossStackOrphanCheck).

const knownDependentUsage = "the ledger of a stack that may depend on this one, to look at before anything is destroyed: a directory, or the address of a remote store " +
	"(repeatable; added to those that the stack's settings name). If one can't be read, nothing is destroyed"

// knownDependentsFor is the ledgers that cfg names and those from the flag
// --known-dependent, without duplicates. Each is a whole address: what the check
// looked at is recorded, and a path that starts anywhere else says nothing in
// another directory. A path is taken from the working directory.
//
// These ledgers are opened whether or not they are served stacks. That is the
// stated exception to "the served set is the only scope" in
// ubiquex-knowledge/decisions/0010-the-served-set-is-the-only-scope.md: a human
// has approved them, and they are read only to refuse a destroy that would orphan
// a dependant, so nothing from the other stack enters a proposal. If one ever
// starts contributing data rather than a refusal, the exception ends and this
// has to go through the served set's LedgerScope like $cross does.
func knownDependentsFor(cfg *Config, flagValues []string) ([]string, error) {
	var all []string
	for _, ref := range slices.Concat(cfg.KnownDependents, flagValues) {
		if ref == "" {
			return nil, errors.New("a known dependent is empty. It takes the directory that has the ledger, or the address of the ledger in a remote store")
		}
		at, err := placeOf(ref)
		if err != nil {
			return nil, fmt.Errorf("a known dependent: %w", err)
		}
		whole := at.address
		if !at.remote() {
			if whole, err = filepath.Abs(at.dir); err != nil {
				return nil, fmt.Errorf("a known dependent: %w", err)
			}
		}
		if !slices.Contains(all, whole) {
			all = append(all, whole)
		}
	}
	return all, nil
}
