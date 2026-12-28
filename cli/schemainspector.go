package cli

import (
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/provider"
)

// schemaInspectorAdapter implements resolver.SchemaInspector against a
// real *provider.Schemas dump -- the one place that needs both packages,
// same "adapter lives at the boundary" posture stateReaderAdapter already
// established for core.StateReader/executor.Applier (UBI-23/26): core and
// core/resolver stay provider-import-free; only cli bridges them.
type schemaInspectorAdapter struct {
	source  string // the provider's, for provider.SensitivityOf
	schemas *provider.Schemas
}

func newSchemaInspector(source string, schemas *provider.Schemas) resolver.SchemaInspector {
	return schemaInspectorAdapter{source: source, schemas: schemas}
}

func (s schemaInspectorAdapter) HasType(typeName string) bool {
	_, ok := s.schemas.Resources[typeName]
	return ok
}

func (s schemaInspectorAdapter) IsComputed(typeName, attrPath string) bool {
	rs, ok := s.schemas.Resources[typeName]
	if !ok {
		return false
	}
	a, ok := attributeAt(rs.Block, attrPath)
	return ok && a.Computed
}

// IsProviderOwned is IsComputed's narrower sibling (UBI-268): Computed AND
// NOT Optional, the attributes a user could not have set even if they
// wanted to. See resolver.SchemaInspector for which question each answers.
func (s schemaInspectorAdapter) IsProviderOwned(typeName, attrPath string) bool {
	rs, ok := s.schemas.Resources[typeName]
	if !ok {
		return false
	}
	a, ok := attributeAt(rs.Block, attrPath)
	return ok && a.Computed && !a.Optional
}

// IsComputedAt satisfies resolver.ComputedPlacer.
func (s schemaInspectorAdapter) IsComputedAt(typeName, path string) bool {
	return s.schemas.Resources[typeName].IsComputedAt(path)
}

// TakesKey satisfies resolver.KeyPlacer.
func (s schemaInspectorAdapter) TakesKey(typeName, path, key string) bool {
	return s.schemas.Resources[typeName].TakesKey(path, key)
}

func (s schemaInspectorAdapter) IsSensitive(typeName, attrPath string) bool {
	rs, ok := s.schemas.Resources[typeName]
	if !ok {
		return false
	}
	return provider.SensitivityOf(s.source, typeName, rs.Block).At(attrPath)
}

// SensitivePlaces satisfies resolver.SensitivePlacer.
func (s schemaInspectorAdapter) SensitivePlaces(typeName string) ([]string, bool) {
	rs, ok := s.schemas.Resources[typeName]
	if !ok {
		return nil, false
	}
	return provider.SensitivityOf(s.source, typeName, rs.Block).Places(), true
}

// UnknownConfigKeys delegates to provider.UnknownConfigKeys (UBI-66)
// against typeName's own real schema Block -- the same recursive,
// suggestion-carrying walk provider/schemakeys.go implements once, not
// reimplemented here. An unknown type or a nil config reports no issues:
// resolver.InferProvider's own ErrUnknownType already refuses the former
// before this is ever asked, and resolveOnce's later "config must be a
// JSON object" check is where the latter is caught instead.
func (s schemaInspectorAdapter) UnknownConfigKeys(typeName string, config map[string]interface{}) []resolver.ConfigKeyIssue {
	rs, ok := s.schemas.Resources[typeName]
	if !ok || config == nil {
		return nil
	}
	issues := provider.UnknownConfigKeys(rs.Block, config)
	if len(issues) == 0 {
		return nil
	}
	out := make([]resolver.ConfigKeyIssue, len(issues))
	for i, iss := range issues {
		out[i] = resolver.ConfigKeyIssue{Path: iss.Path, Suggestion: iss.Suggestion}
	}
	return out
}

// MissingRequiredKeys delegates to provider.MissingRequiredKeys (UBI-90)
// against typeName's own real schema Block -- the same recursive walk
// provider/schemakeys.go implements once, not reimplemented here. An
// unknown type or a nil config reports no issues, same reasoning as
// UnknownConfigKeys immediately above.
func (s schemaInspectorAdapter) MissingRequiredKeys(typeName string, config map[string]interface{}) []resolver.RequiredAttributeIssue {
	rs, ok := s.schemas.Resources[typeName]
	if !ok || config == nil {
		return nil
	}
	issues := provider.MissingRequiredKeys(rs.Block, config)
	if len(issues) == 0 {
		return nil
	}
	out := make([]resolver.RequiredAttributeIssue, len(issues))
	for i, iss := range issues {
		out[i] = resolver.RequiredAttributeIssue{Path: iss.Path}
	}
	return out
}

// resourceTypeSchemaInspector implements resolver.SchemaInspector against
// the type-erased resourceSchemas map executor.Applier.Schema returns
// (map[string]any, each value a concrete *provider.Schema boxed as any --
// cli/stateadapter.go's own stateReaderAdapter.Schema) -- NOT the
// concrete *provider.Schemas schemaInspectorAdapter needs, which a
// providerPool-launched Applier never hands back (UBI-43 session 5,
// cli/scanfleet.go's own multi-provider fleet-grouping). HasType is a plain
// map lookup; IsComputed/IsProviderOwned/IsSensitive are harmless
// always-false stubs, since resolver.InferProvider -- the only caller this
// adapter is ever used for -- calls HasType alone, never the others. Reusing the
// already-launched pool entry this way avoids launching a second copy of
// every declared provider just to answer "who owns this type."
type resourceTypeSchemaInspector struct {
	resourceSchemas map[string]any
}

func (s resourceTypeSchemaInspector) HasType(typeName string) bool {
	_, ok := s.resourceSchemas[typeName]
	return ok
}

func (s resourceTypeSchemaInspector) IsComputed(typeName, attrPath string) bool      { return false }
func (s resourceTypeSchemaInspector) IsProviderOwned(typeName, attrPath string) bool { return false }

func (s resourceTypeSchemaInspector) IsSensitive(typeName, attrPath string) bool { return false }

// UnknownConfigKeys is an always-nil stub, matching IsComputed/
// IsSensitive above: resolver.InferProvider -- the only caller this
// adapter is ever used for (cli/scanfleet.go's/cli/scanall.go's own
// multi-provider fleet-grouping, never a real resolver.Resolve call) --
// never calls it.
func (s resourceTypeSchemaInspector) UnknownConfigKeys(typeName string, config map[string]interface{}) []resolver.ConfigKeyIssue {
	return nil
}

// MissingRequiredKeys is an always-nil stub, matching UnknownConfigKeys
// immediately above -- resolver.InferProvider, the only caller this
// adapter is ever used for, never calls it either.
func (s resourceTypeSchemaInspector) MissingRequiredKeys(typeName string, config map[string]interface{}) []resolver.RequiredAttributeIssue {
	return nil
}

// attributeAt walks an attribute's path into a schema Block, recursing
// into NestedBlocks the same way provider.Redact/blockObjectType already
// do. A NestedBlock's own bare name (nothing left of the path) has no
// Computed/Sensitive flag of its own to report, so that case still
// misses. A plain Attribute match, though, is always the path's own
// terminal schema node regardless of any remaining segments: ir.go's
// own typeRefFromCty confirms a real provider Attribute's Type is
// always primitive/list/set/map, never an object needing further
// schema-described descent (object shapes only ever arise from
// NestedBlocks, handled by the second loop below) -- so a segment past
// a matched Attribute is always a map key or list index the schema
// doesn't itself describe further, and the Attribute's own
// Computed/Sensitive flags genuinely apply to its whole value, keys and
// all. (UBI-143: kubernetes_secret_v1.data is a real, live-schema-
// confirmed Sensitive map[string]string attribute -- verified directly
// via a real schema fetch, Sensitive=true survives correctly all the
// way through provider.Attribute; the bug was here, not in ingestion --
// this function used to require an EXACT match with nothing left over,
// so `ubx.Secret()` targeting one specific key, "data.DB_PASSWORD",
// looked up "data" with `hasRest=true` and returned not-found even
// though "data" itself is genuinely Sensitive, reproduced with a real
// `ubx plan --from-code` run before this fix: "resolve: $secret placed
// at an attribute the provider schema does not flag Sensitive:
// kubernetes_secret_v1.data.DB_PASSWORD".)
func attributeAt(block provider.Block, path string) (provider.Attribute, bool) {
	keys, err := attrpath.Split(path)
	if err != nil {
		return provider.Attribute{}, false
	}
	return attributeAtKeys(block, keys)
}

func attributeAtKeys(block provider.Block, keys []string) (provider.Attribute, bool) {
	name, rest := keys[0], keys[1:]
	for _, a := range block.Attributes {
		if a.Name == name {
			return a, true
		}
	}
	for _, nb := range block.NestedBlocks {
		if nb.TypeName == name {
			if nb.Nesting == provider.NestingMap && len(rest) > 0 {
				rest = rest[1:] // the block's own key, which the schema doesn't describe
			}
			if len(rest) == 0 {
				return provider.Attribute{}, false
			}
			return attributeAtKeys(nb.Block, rest)
		}
	}
	return provider.Attribute{}, false
}
