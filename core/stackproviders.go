package core

import (
	"errors"
	"fmt"
	"strings"
)

// StackProviders is what the settings of a stack have now: each of its
// providers, by the name that the ledger has for it (ProviderRef.Source).
//
// An empty Version or Schema is one that nobody knows here, and it is not
// compared. A nil StackProviders is that nothing is known, and declares
// everything.
type StackProviders map[string]ProviderRef

// Declares reports whether the stack has the provider that the ledger calls
// name.
func (s StackProviders) Declares(name string) bool {
	_, ok := s[name]
	return ok || s == nil
}

// ErrOtherProviderVersion means that a stack does not have the version of a
// provider any more that a plan was made and approved with.
var ErrOtherProviderVersion = errors.New("the stack pins another version of a provider than this proposal was made with")

// ErrUnnamedProvider means that a plan does not say which provider it was made
// with. An older ubx planned so with a program on the local disk.
var ErrUnnamedProvider = errors.New("this proposal does not say which provider it was made with")

// Check refuses planned, the provider that a plan names, if the stack has
// another version of it now. The person who approved the plan approved what
// that version does. A provider that the stack does not declare is not this
// check's to refuse. One with no name is: nothing can tell which of the
// stack's it would be.
//
// A plan from before UBI-381 has no version of ubx's own providers. That
// means "not recorded", and it is applied with what the stack has.
func (s StackProviders) Check(planned *ProviderRef) error {
	if planned == nil {
		return nil
	}
	now, ok := s[planned.Source]
	if !ok && s != nil && planned.Source == "" {
		return fmt.Errorf("%w, as an older ubx made it with a program that it was given by path. Plan the change again and have that approved", ErrUnnamedProvider)
	}
	differs := func(a, b string) bool { return a != "" && b != "" && a != b }
	if !ok || !differs(now.Version, planned.Version) && !differs(now.Schema, planned.Schema) {
		return nil
	}
	return fmt.Errorf("%w: provider %q is pinned to %s now, and was pinned to %s then. "+
		"Plan the change again and have that approved, or pin %s again",
		ErrOtherProviderVersion, planned.Source, now.pinned(), planned.pinned(), planned.pinned())
}

// pinned is the version, after the source of the schema if there is one.
func (r ProviderRef) pinned() string {
	return strings.TrimSpace(r.Schema + " " + r.Version)
}
