package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// References to the secrets a stack's config declares (ADR 0013). Nothing
// here reads a value, and no error says more than the attribute: what is
// written there may be a secret.

var (
	// ErrSecretShape means something with the $secret key is not a
	// reference to a declared secret.
	ErrSecretShape = errors.New("resolve: malformed $secret")

	// ErrSecretUndeclared means a $secret names a secret that the stack's
	// config does not declare.
	ErrSecretUndeclared = errors.New("resolve: $secret names a secret this stack does not declare")

	// ErrTypedSecret means a sensitive attribute has a value written into
	// the intent, at any depth and in any form. It would be in the plan,
	// which is shown and kept, and in the ledger for good.
	ErrTypedSecret = errors.New("resolve: a value is written into a sensitive attribute")
)

// WithSecrets gives Resolve the names of the secrets the stack's config
// declares. Without it there are none, and every $secret is refused.
func WithSecrets(declared []string) ResolveOption {
	return func(o *resolveOptions) { o.secrets = declared }
}

// WithSecretsInSettings is WithSecrets for a stack whose ledger has its
// settings, and names the secrets there.
func WithSecretsInSettings(names []string) ResolveOption {
	return func(o *resolveOptions) { o.secrets, o.inSettings = names, true }
}

// secretInstead is err with what to do about it, if it is that a sensitive
// attribute can't be taken from somewhere.
func (o resolveOptions) secretInstead(err error) error {
	which := ""
	switch {
	case errors.Is(err, ErrRefToSensitive):
		which = "both"
	case errors.Is(err, ErrRedactedValue):
		which = "the attribute"
	default:
		return err
	}
	return fmt.Errorf("%w. Set %s from a secret that %s: %s", err, which, o.declares(), secretForm(nil))
}

// declares is what says which secrets there are, for a text about one.
func (o resolveOptions) declares() string {
	if o.inSettings {
		return "the stack's settings name"
	}
	return "the stack's .ubx/config declares"
}

// SensitivePlacer is an optional SchemaInspector capability, what
// core.SensitivePlacer is for a StateReader.
type SensitivePlacer interface {
	SensitivePlaces(typeName string) (places []string, ok bool)
}

// LearnSensitive tells l what the providers' schemas call sensitive, so that
// a value it holds in clear is hidden (core.Ledger.LearnSensitive). Resolve
// does it. Who folds the ledger before Resolve does calls it first.
func LearnSensitive(l *core.Ledger, providers []DeclaredProvider) error {
	types, err := l.ResourceTypes()
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	byType := map[string][]string{}
	for _, t := range types {
		byType[t] = placesOf(providers, t)
	}
	if err := l.LearnSensitive(byType); err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	return nil
}

func placesOf(providers []DeclaredProvider, typeName string) []string {
	var all []string
	for _, p := range providers {
		if sp, ok := p.Schema.(SensitivePlacer); ok {
			places, _ := sp.SensitivePlaces(typeName)
			all = append(all, places...)
		}
	}
	return all
}

// hidingScope is a LedgerScope with the providers whose schemas say what is
// sensitive in a neighbour's ledger. That one is only read, and may never
// have been told.
type hidingScope struct {
	LedgerScope
	providers []DeclaredProvider
}

// DeclaredSecrets says which secrets a stack declares, for an error. inSettings
// is that the settings in its ledger name them.
func DeclaredSecrets(names []string, inSettings bool) string {
	switch {
	case inSettings && len(names) == 0:
		return "The stack's settings name none. Propose settings that name it, with the plan tool of ubx mcp, and have them approved"
	case inSettings:
		return "The stack's settings name: " + strings.Join(names, ", ")
	case len(names) == 0:
		return "It declares none. A person has to add one to its .ubx/config"
	}
	return "It declares: " + strings.Join(names, ", ")
}

// secretForm is how to refer to a secret, with a name from declared if
// there is one.
func secretForm(declared []string) string {
	name := "..."
	if len(declared) > 0 {
		name = declared[0]
	}
	return fmt.Sprintf(`{"$secret": {"name": %q}}`, name)
}

// checkIntentSecrets is checkSecrets for every resource of intent. One whose
// type or config can't be read is left for resolveOnce to report.
func checkIntentSecrets(providers []DeclaredProvider, intent *IntentFile, opts resolveOptions) error {
	var errs []error
	for _, ri := range intent.Resources {
		prov, err := InferProvider(providers, ri.Type, ri.Provider)
		if err != nil {
			continue
		}
		var config interface{}
		if json.Unmarshal(ri.Config, &config) != nil {
			continue
		}
		errs = append(errs, checkSecrets(core.Address{Stack: intent.Stack, Type: ri.Type, Name: ri.Name}, ri.Type, config, prov.Schema, opts)...)
	}
	return errors.Join(errs...)
}

// checkSecrets is what is wrong with the secrets in config, a resource's as
// it was written.
func checkSecrets(addr core.Address, typeName string, config interface{}, schema SchemaInspector, opts resolveOptions) []error {
	var errs []error
	say := func(shown string, sentinel error, format string, args ...interface{}) {
		errs = append(errs, fmt.Errorf("%w: %s: %s: %s", sentinel, addr, shown, fmt.Sprintf(format, args...)))
	}
	// path is what the schema knows an attribute by. shown has the index of
	// each list element as well. checked is set once a sensitive attribute
	// that v is in has been looked at for typed values.
	var walk func(v interface{}, path, shown string, checked bool)
	walk = func(v interface{}, path, shown string, checked bool) {
		if !checked && path != "" && schema.IsSensitive(typeName, path) {
			checked = true
			if holdsTyped(v) {
				say(shown, ErrTypedSecret, "the value is not repeated here, and it must not be sent again. Refer to a secret by the name that %s: %s. %s", opts.declares(), secretForm(opts.secrets), DeclaredSecrets(opts.secrets, opts.inSettings))
			}
		}
		switch t := v.(type) {
		case map[string]interface{}:
			if _, has := t[markerSecret]; has {
				name, ok := core.SecretName(t)
				switch {
				case !ok:
					say(shown, ErrSecretShape, "it has to be exactly %s", secretForm(opts.secrets))
				case !slices.Contains(opts.secrets, name):
					say(shown, ErrSecretUndeclared, "%s", DeclaredSecrets(opts.secrets, opts.inSettings))
				}
				return
			}
			for _, k := range sortedMapKeys(t) {
				childPath, childShown := attrpath.Join(path, k), attrpath.Join(shown, k)
				if checked {
					childShown = shown // a key in a sensitive value is part of it
				}
				walk(t[k], childPath, childShown, checked)
			}
		case []interface{}:
			for i, el := range t {
				childShown := attrpath.Join(shown, strconv.Itoa(i))
				if checked {
					childShown = shown
				}
				walk(el, path, childShown, checked)
			}
		}
	}
	walk(config, "", "", false)
	return errs
}

func sortedMapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// holdsTyped reports whether v has a value of its own in it. A marker is
// none, and neither is null or an empty object or list.
func holdsTyped(v interface{}) bool {
	switch t := v.(type) {
	case nil:
		return false
	case map[string]interface{}:
		if _, secret := t[markerSecret]; secret || pointsElsewhere(t) {
			return false
		}
		if _, redacted := asMarker(t, core.RedactedMarkerKey); redacted {
			return false // refused as what it is, a fingerprint
		}
		for _, el := range t {
			if holdsTyped(el) {
				return true
			}
		}
		return false
	case []interface{}:
		return slices.ContainsFunc(t, holdsTyped)
	}
	return true
}

// pointsElsewhere reports whether t is a well-formed marker for a value that
// is in another resource. One that is not may be something else that was
// typed there.
func pointsElsewhere(t map[string]interface{}) bool {
	if isEphemeralMarker(t) {
		return true
	}
	for key, fields := range map[string][]string{markerRef: {"to"}, markerCross: {"to", "stack", "ledger_dir"}, markerComputed: {"from"}} {
		inner, ok := asMarker(t, key)
		if !ok {
			continue
		}
		for k := range inner {
			if !slices.Contains(fields, k) {
				return false
			}
		}
		at, _ := inner[fields[0]].(string)
		_, _, err := splitRefTarget(at)
		return err == nil
	}
	return false
}

// checkSecretPlaces refuses a resolved config with a $secret at an attribute
// that is not sensitive. resolveValue does that for one written there, and
// this for one that a $ref brought from another resource.
func checkSecretPlaces(typeName string, v interface{}, path string, schema SchemaInspector) error {
	switch t := v.(type) {
	case map[string]interface{}:
		if _, has := t[markerSecret]; has {
			if !schema.IsSensitive(typeName, path) {
				return fmt.Errorf("%w: %s.%s", ErrSecretNotSensitive, typeName, path)
			}
			return nil
		}
		for _, k := range sortedMapKeys(t) {
			if err := checkSecretPlaces(typeName, t[k], attrpath.Join(path, k), schema); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, el := range t {
			if err := checkSecretPlaces(typeName, el, path, schema); err != nil {
				return err
			}
		}
	}
	return nil
}
