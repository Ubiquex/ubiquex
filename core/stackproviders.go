package core

import (
	"errors"
	"fmt"
	"strings"
)

// StackProviders is what the settings of a stack have now: each of its
// providers, by the name that the ledger has for it (ProviderRef.Source).
//
// A nil StackProviders is that nothing is known, and declares
// everything.
type StackProviders map[string]StackProvider

// Declares reports whether the stack has the provider that the ledger calls
// name.
func (s StackProviders) Declares(name string) bool {
	_, ok := s[name]
	return ok || s == nil
}

// ErrOtherProviderVersion means that a stack does not have the version of a
// provider any more that a plan was made and approved with.
var ErrOtherProviderVersion = errors.New("the stack pins another version of a provider than this proposal was made with")

// ErrNoProviderNamed means that a plan does not say which provider and version
// it was made with. ubx makes no such plan. Somebody can write one.
var ErrNoProviderNamed = errors.New("this proposal does not say which provider it was made with, and which version of it")

// Check refuses planned, the provider that a plan names, if the stack has
// another version of it now. The person who approved the plan approved what
// that version does. A provider that the stack does not declare is not this
// check's to refuse. None at all is: nothing can tell which of the stack's it
// would be.
func (s StackProviders) Check(planned *ProviderRef) error {
	if s == nil {
		return nil
	}
	if planned == nil || planned.Source == "" || planned.Version == "" {
		return fmt.Errorf("%w. Plan the change and have that approved", ErrNoProviderNamed)
	}
	now, ok := s[planned.Source]
	if !ok || now.Ref() == *planned {
		return nil
	}
	return fmt.Errorf("%w: provider %q is pinned to %s now, and was pinned to %s then. "+
		"Plan the change again and have that approved, or pin %s again",
		ErrOtherProviderVersion, planned.Source, now.Ref().pinned(), planned.pinned(), planned.pinned())
}

// pinned is the version, after the source of the schema if there is one.
func (r ProviderRef) pinned() string {
	return strings.TrimSpace(r.Schema + " " + r.Version)
}
