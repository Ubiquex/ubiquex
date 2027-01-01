package resolver

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// A provider of the stack that can't be loaded doesn't stop a change that doesn't
// need it (UBI-423). Nobody knows then which types it has. So a type goes to a
// provider only if it would have gone there with all of them loaded, or if that
// would have been refused as ambiguous and can't be known. It never goes to another
// one than it would have.

// ErrProviderNotLoaded means a type may belong to a provider of the stack that
// couldn't be loaded, so it can't be said which provider takes it.
var ErrProviderNotLoaded = errors.New("resolve: a provider of the stack could not be loaded")

// NotLoadedError is ErrProviderNotLoaded for one type.
type NotLoadedError struct {
	Type string
	// Owner is the loaded provider that has the type, "" if none has.
	Owner string
	// NotLoaded are the ones that may have it.
	NotLoaded []DeclaredProvider
}

func (e *NotLoadedError) Error() string {
	why := NotLoadedText(e.NotLoaded)
	if e.Owner == "" {
		return fmt.Sprintf("%v: no provider that was loaded has the type %q, and one that was not may have it. %s", ErrProviderNotLoaded, e.Type, why)
	}
	return fmt.Sprintf("%v: %s has the type %q, and one that was not loaded may have it too. %s. To use %s, say so in the resource: \"provider\": {\"source\": %q}",
		ErrProviderNotLoaded, e.Owner, e.Type, why, e.Owner, e.Owner)
}

func (e *NotLoadedError) Unwrap() error { return ErrProviderNotLoaded }

// NotLoadedText names each of providers that could not be loaded, with the reason.
func NotLoadedText(providers []DeclaredProvider) string {
	var each []string
	for _, p := range providers {
		if p.NotLoaded != nil {
			each = append(each, fmt.Sprintf("%s: %v", p.Source, p.NotLoaded))
		}
	}
	return "Not loaded: " + strings.Join(each, "; ")
}

// hasType is whether p is known to have the type.
func (p DeclaredProvider) hasType(typeName string) bool {
	return p.NotLoaded == nil && p.Schema.HasType(typeName)
}

// mayHave is whether p, which was not loaded, may have a type that another provider
// has. A type begins with the name of its provider. That is so for each of ubx's own,
// and it is the rule by which Terraform finds the provider of a resource that names
// none. The provider google-beta has google_ types, so only the first word counts.
func (p DeclaredProvider) mayHave(typeName string) bool {
	word, _, _ := strings.Cut(typeName, "_")
	for _, name := range []string{p.Source, p.SchemaSource} {
		name = strings.TrimPrefix(name[strings.LastIndex(name, "/")+1:], core.ProviderSchemaRepo)
		first, _, _ := strings.Cut(strings.ReplaceAll(name, "-", "_"), "_")
		if first != "" && strings.EqualFold(first, word) {
			return true
		}
	}
	return false
}

// withNotLoaded is what InferProvider does if some of the providers were not loaded.
// owners are the loaded ones that have the type. ok is false if the others change
// nothing.
func withNotLoaded(providers, owners []DeclaredProvider, typeName string, hint *ProviderHint) (chosen DeclaredProvider, err error, ok bool) {
	var not []DeclaredProvider
	for _, p := range providers {
		if p.NotLoaded != nil {
			not = append(not, p)
		}
	}
	if len(not) == 0 {
		return chosen, nil, false
	}
	refuse := &NotLoadedError{Type: typeName, NotLoaded: not}
	if len(owners) == 0 {
		return chosen, refuse, true
	}
	refuse.Owner = owners[0].Source
	if hint != nil {
		named := func(p DeclaredProvider) bool { return p.Source == hint.Source }
		if i := slices.IndexFunc(owners, named); i >= 0 {
			return owners[i], nil, true
		}
		if i := slices.IndexFunc(not, named); i >= 0 {
			refuse.NotLoaded = not[i : i+1]
			return chosen, refuse, true
		}
	}
	if len(owners) > 1 {
		return chosen, nil, false // ambiguous already
	}
	refuse.NotLoaded = slices.DeleteFunc(not, func(p DeclaredProvider) bool { return !p.mayHave(typeName) })
	if len(refuse.NotLoaded) == 0 {
		return chosen, nil, false
	}
	return chosen, refuse, true
}

// inferFor is InferProvider for the resource at addr. If l has it as live and recorded
// the one loaded provider that has its type, it stays with that one, whatever a
// provider that was not loaded has. If l recorded one that was not loaded, no other
// takes it, also if the type doesn't look like one of its own.
func inferFor(l *core.Ledger, providers []DeclaredProvider, addr core.Address, hint *ProviderHint) (DeclaredProvider, error) {
	chosen, err := InferProvider(providers, addr.Type, hint)
	if hint != nil || !slices.ContainsFunc(providers, func(p DeclaredProvider) bool { return p.NotLoaded != nil }) {
		return chosen, err
	}
	recorded, lerr := l.ProviderSource(addr)
	if lerr != nil {
		return chosen, fmt.Errorf("resolve %s: %w", addr, lerr)
	}
	if !slices.ContainsFunc(providers, func(p DeclaredProvider) bool { return p.Source == recorded }) {
		return chosen, err
	}
	return InferProvider(providers, addr.Type, &ProviderHint{Source: recorded})
}

// knowsSensitive refuses a reference to addr, which l has, if only a provider that was
// not loaded can say what is sensitive there: the one that l recorded for it, or any of
// them if no other has the type.
func knowsSensitive(l *core.Ledger, providers []DeclaredProvider, addr core.Address) error {
	recorded, err := l.ProviderSource(addr)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", addr, err)
	}
	var unknown []DeclaredProvider
	if i := slices.IndexFunc(providers, func(p DeclaredProvider) bool { return p.NotLoaded != nil && p.Source == recorded }); i >= 0 {
		unknown = providers[i : i+1]
	} else if !slices.ContainsFunc(providers, func(p DeclaredProvider) bool { return p.hasType(addr.Type) }) {
		unknown = slices.DeleteFunc(slices.Clone(providers), func(p DeclaredProvider) bool { return p.NotLoaded == nil })
	}
	if len(unknown) == 0 {
		return nil
	}
	return fmt.Errorf("%w: what is sensitive in %s is not known, so no value can be taken from it. %s", ErrProviderNotLoaded, addr, NotLoadedText(unknown))
}

// checkReferences is knowsSensitive for each resource that e takes a value from and
// that is not in the change itself.
func checkReferences(l *core.Ledger, providers []DeclaredProvider, e *batchEntry, batch map[string]*batchEntry) error {
	if !slices.ContainsFunc(providers, func(p DeclaredProvider) bool { return p.NotLoaded != nil }) {
		return nil
	}
	refs, err := referencesIn(e, batch)
	if err != nil {
		return err
	}
	for _, r := range refs {
		for _, from := range r.Sources() {
			to, _, err := splitRefTarget(from)
			if err != nil {
				return err
			}
			if addr, ok := core.ParseAddress(to); ok && batch[to] == nil {
				if err := knowsSensitive(l, providers, addr); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
