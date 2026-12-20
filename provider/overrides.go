package provider

// SensitiveOverride names one attribute path ubx treats as sensitive
// regardless of what a provider's own schema says (UBI-24,
// ubiquex-knowledge/records/retired/architecture.md -- "Sensitive overrides"). Data, not code -- the
// same posture core/lookuphints already established for teaching-error
// hints (UBI-20): a small, committed, human-readable table.
//
// Path is dot-notation into a resource's OBSERVED JSON (the same
// convention Modification.Before/After and core.dotSet already use),
// not a provider.Attribute reference -- an override exists precisely for
// an attribute the schema itself doesn't (or, for a compound-typed
// attribute like helm_release's own metadata, structurally CAN'T) mark
// Sensitive, so there's no Attribute.Sensitive field to point at. If a
// path segment along the way is a JSON array (a NestingList/NestingSet
// block, or a compound list(object(...))-typed attribute -- Redact's own
// path-walker doesn't distinguish the two, see redactOverridePaths),
// the remaining path is applied to every element.
type SensitiveOverride struct {
	Source string // e.g. "hashicorp/helm" -- matches conformance.Registry/core/lookuphints' own keying (UBI-21)
	Type   string // e.g. "helm_release"
	Path   string // e.g. "metadata.values"
}

// SensitiveOverrides is the whole table. Seeded from UBI-22's own
// finding: helm_release's manifest (the chart's full rendered YAML) and
// metadata.values/metadata.notes (the release's resolved values and any
// chart notes) can carry a Sensitive value's plaintext once a chart
// template renders it into output, yet none of the three is
// Sensitive-flagged in the real hashicorp/helm 2.17.0 schema. A direct
// audit of both hashicorp/kubernetes's ~20 registered types and
// hashicorp/helm (UBI-24) found no further candidates -- every other
// computed attribute checked is structural/identity data the provider
// itself derives, never a rendering of operator-supplied values the way
// these three are (see ubiquex-knowledge/records/retired/architecture.md for the full audit writeup).
var SensitiveOverrides = []SensitiveOverride{
	{Source: "hashicorp/helm", Type: "helm_release", Path: "manifest"},
	{Source: "hashicorp/helm", Type: "helm_release", Path: "metadata.values"},
	{Source: "hashicorp/helm", Type: "helm_release", Path: "metadata.notes"},

	// UBI-37 Stage 2's own sensitive-attribute audit finding, a
	// structurally different justification from the Helm entries above
	// (those are COMPUTED echoes of a template render; these are
	// OPTIONAL, operator-authored config): azurerm_linux_web_app/
	// azurerm_linux_function_app's own "app_settings" is a free-form
	// map[string]string -- Azure App Service's real, documented
	// mechanism for environment variables, and a well-known real-world
	// pattern for stashing connection strings/API keys/secrets in
	// plaintext (there is no azurerm-native "secret app setting" concept
	// separate from this map; Key Vault references are themselves just
	// specially-formatted string VALUES inside it). Terraform's own
	// schema has no way to flag individual map entries Sensitive -- the
	// whole attribute is a flat bag of arbitrary, user-defined keys, the
	// same structural ceiling helm_release's own metadata.values hits.
	// Full-attribute redaction is the same conservative choice made
	// there: "secrets never in the ledger" wins over "some legitimate
	// non-secret settings also get redacted."
	{Source: "hashicorp/azurerm", Type: "azurerm_linux_web_app", Path: "app_settings"},
	{Source: "hashicorp/azurerm", Type: "azurerm_linux_function_app", Path: "app_settings"},
}

// OverridePathsFor returns the dot-notation paths to force-redact for
// (source, type), or nil if none are registered.
func OverridePathsFor(source, typeName string) []string {
	var out []string
	for _, o := range SensitiveOverrides {
		if o.Source == source && o.Type == typeName {
			out = append(out, o.Path)
		}
	}
	return out
}
