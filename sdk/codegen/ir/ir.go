// Package ir is the shared, language-neutral type model ubiquex-knowledge/records/retired/sdk.md's own
// "Codegen design" section pins: provider.Schema -> IR, no TS-isms (or
// Go-isms, or Py-isms) baked in anywhere here. FromSchema is the only
// thing that reads a real provider.Schema; everything downstream (a
// per-language template, e.g. sdk/codegen/templates/ts) consumes only
// the types in this file, never provider.Schema directly -- the same
// "one shared core, swappable per-language plugin" shape
// intentprovider.Adapter/core.StateReader/audit/cloudtrail+audit/gcp's
// EventLookup already establish elsewhere in this codebase.
package ir

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/ubiquex/ubiquex/provider"
)

// TypeKind is a field's own shape, independent of any language's own type
// system.
type TypeKind int

const (
	KindInvalid TypeKind = iota
	KindScalar
	KindList
	KindSet
	KindMap
	KindObject
)

// ScalarKind is KindScalar's own sub-shape -- the three primitive cty
// types a real provider schema ever declares (provider/ctyvalue.go's own
// encodePrimitiveValue comment) plus Dynamic, cty's own "type decided at
// the value, not the schema" escape hatch (rare, but a real provider
// schema can declare it -- defensiveness, not a hypothetical, matching
// this project's standing "verified against real schemas, not assumed"
// discipline).
type ScalarKind int

const (
	ScalarInvalid ScalarKind = iota
	ScalarString
	ScalarNumber
	ScalarBool
	ScalarDynamic
)

// TypeRef is one field's own type, recursively -- List/Set/Map carry
// Element, Object carries Object (its own nested fields, recursive).
type TypeRef struct {
	Kind    TypeKind
	Scalar  ScalarKind
	Element *TypeRef
	Object  []Field
}

// Field is one attribute or nested-block-as-a-field of a ResourceType.
//
// WireName is the ONLY name this package ever carries for a field -- the
// provider's real attribute name (or NestedBlock.TypeName), snake_case,
// verbatim from provider.Attribute.Name. No per-language identifier
// convention (TS's own camelCase) exists anywhere in this package; that
// choice belongs entirely to a template, applied at generation time
// (ubiquex-knowledge/records/retired/sdk.md's own "The one rule" -- the emitted intent/v1
// resources[].config a program's resource() call ultimately produces is
// handed straight to the real provider, which expects this exact wire
// name, never a language-idiomatic one).
//
// A field derived from a NestedBlock (rather than a flat Attribute)
// always has Required/Optional/Computed/Sensitive all false -- a
// NestedBlock carries none of these itself in a real provider schema,
// only its own inner Attributes do (provider/schema.go; confirmed by
// provider/ctyvalue.go's encodeNestedBlockValue comment). The same is
// true of Description below -- a NestedBlock's own Description
// (provider.NestedBlock.Block.Description, the container's prose, not
// any inner attribute's) has no home in this flat Field shape and is
// not carried here.
//
// Description is the provider's own real, wire-carried attribute prose
// (UBI-152), carried through verbatim from provider.Attribute -- empty
// string when the real provider genuinely didn't set one (confirmed
// live: hashicorp/aws and hashicorp/azurerm both report this empty for
// nearly every real attribute; hashicorp/google and hashicorp/
// kubernetes both populate it richly). Never invented here.
type Field struct {
	WireName    string
	Type        TypeRef
	Description string
	Required    bool
	Optional    bool
	Computed    bool
	Sensitive   bool

	// DescriptionSource records where Description actually came from --
	// the real, visible integrity guarantee the provider-onboarding
	// pipeline's own founder-set requirement asks for ("the label is the
	// integrity guarantee, make it genuinely visible, not a footnote").
	// FromSchema itself always sets this to DescriptionSourceModel when
	// Description is non-empty (the provider's own real, wire-carried
	// prose) and DescriptionSourceNone when it's empty -- FromSchema
	// itself never calls an LLM or invents text; a caller that DOES fill
	// an empty Description in afterward (sdk/codegen/describe, wired
	// from cli/sdk.go, never from this package) is responsible for
	// setting this to DescriptionSourceAIInferred at the same time it
	// sets Description, and leaving it DescriptionSourceNone when that
	// generation step itself abstained.
	DescriptionSource DescriptionSource
}

// DescriptionSource is Field.DescriptionSource's own closed set --
// exactly three real states, never a bare bool, since "has a
// description" and "where did it come from" are two genuinely different
// real questions a reader of generated documentation needs answered
// separately.
type DescriptionSource string

const (
	// DescriptionSourceModel means Description is the real provider's
	// own, wire-carried prose -- FromSchema's own default whenever
	// Description is non-empty.
	DescriptionSourceModel DescriptionSource = "source"
	// DescriptionSourceAIInferred means Description was generated by
	// sdk/codegen/describe because the real provider left it empty --
	// never set by this package itself.
	DescriptionSourceAIInferred DescriptionSource = "ai-inferred"
	// DescriptionSourceNone means there is no description at all --
	// either FromSchema's own default (nothing has tried to fill it in
	// yet) or a real, honest LLM abstention (insufficient signal to say
	// something real) -- both real, legitimate, expected states, not
	// distinguished further here (a caller that cares which one applies
	// already knows, from whether it ran the description-generation step
	// at all).
	DescriptionSourceNone DescriptionSource = ""
)

// ResourceType is one provider resource type's own IR -- WireType is the
// real provider type string (e.g. "aws_db_instance"), not carried by
// provider.Schema itself, so every caller of FromSchema supplies it
// explicitly (the caller already knows it -- it's the map key in
// provider.Schemas.Resources).
type ResourceType struct {
	WireType string
	Fields   []Field

	// SkippedFields records every real, dot-path-named field (or nested
	// block) this resource's own real schema declared but that FromSchema
	// could not safely represent -- never silently dropped without a
	// trace. Real, confirmed finding: Kubernetes' own real
	// CustomResourceDefinition type embeds JSONSchemaProps, its own
	// real, official representation of "an arbitrary JSON Schema as
	// data" -- whose own real property list literally includes "$ref"
	// and "$schema" as genuine field names (JSON Schema's own real
	// keywords, modeled as K8s API fields, not a translation artifact).
	// Every per-language template's own splitWireName already refuses
	// (never guesses/coerces) a wire name outside plain ASCII
	// lowercase+digit+underscore -- this is that same real, deliberate
	// "abstain rather than silently mangle" discipline applied one layer
	// up: skip the individual unrepresentable field, keep generating
	// every other real, valid field on the same resource, and report
	// exactly what was skipped rather than either failing the whole
	// resource type or inventing an unverified rename.
	SkippedFields []string

	// RealNamespace is UBI-98's own fix: a real, authoritative per-
	// resource-type service identity (CloudFormation's own namespace
	// field for AWS, e.g. "ec2"; Smithy's own endpointPrefix trait for
	// AWS data sources later), when the schema source has one to give.
	// Empty for every provider that never had this problem in the first
	// place (Azure/GCP/Kubernetes/GitHub/Datadog build their wire type
	// fresh from real identity already, confirmed live this session
	// against 1,096 real Azure and 1,543 real Google wire types: zero
	// true mismatches) -- ServiceAndLocalNameForType falls back to the
	// existing mechanical WireType split whenever this is empty, so
	// those five providers are byte-for-byte unaffected. Populated by
	// writeGeneratedSDK (cli/sdk.go) from ubx-provider-dynamic's own
	// --dump-namespaces output, not by FromSchema itself, which has no
	// access to any source outside the one *provider.Schema it's given.
	RealNamespace string

	// IsDataSource marks this ResourceType as derived from
	// provider.Schemas.DataSources rather than .Resources (UBI-178 piece
	// 4, ubiquex-knowledge/docs/engine/schema.md's own "Amendment: data sources"). Threaded in by
	// the caller (writeGeneratedSDK, cli/sdk.go) after FromSchema
	// returns, exactly like RealNamespace above -- FromSchema itself has
	// no access to which of provider.Schemas' two maps a given
	// (typeName, schema) pair came from. A real provider's data source
	// and resource can share the identical WireType (e.g. hashicorp/aws's
	// own "aws_instance" names both a resource and a data source) --
	// this bit, not WireType, is what ServiceAndLocalNameForType reads to
	// keep the two from landing at the same generated path.
	IsDataSource bool
}

// ServiceAndLocalName splits a real provider wire type name into the
// derived package-boundary UBI-98's per-provider-repo/per-service-package
// restructure uses (e.g. "aws_ecr_repository" -> service "ecr", local
// "repository"; "aws_iam_role" -> "iam"/"role") and the resource's own
// LOCAL wire name within that boundary -- language-neutral, wire-name-
// only, the same "no per-language identifier convention lives here"
// posture as the rest of this package (a template still owns turning
// "repository" into "Repository"/"repository"/whatever its own language
// idiom is).
//
// Deliberately mechanical, not a curated AWS-service taxonomy lookup:
// token[0] is the provider's own wire prefix (whatever it is -- "aws" for
// hashicorp/aws, "google" for hashicorp/google, etc., never hardcoded
// here), token[1] is the service slug, and every remaining token is the
// resource's own local name within that service. This MUST stay a pure
// function of the wire type string alone -- ubx sdk gen is required to
// stay 100% local/offline (ubiquex-knowledge/records/retired/sdk.md's own "local, pinned,
// offline-after-generation"), so this cannot ever consult an external,
// network-fetched AWS-service taxonomy (the registry's own per-service
// doc grouping, e.g. -- real, but not available from a provider's own
// GetProviderSchema response, and fetching it would be exactly the
// network dependency ubx sdk gen exists to avoid).
//
// Verified directly against the real, full hashicorp/aws@6.54.0 schema
// (1,682 types) before this derivation was trusted, not assumed clean:
// zero (service, local) collisions across all 1,682 real wire types --
// this scheme is genuinely unambiguous, mechanically. It is NOT, however,
// a faithful reproduction of AWS's own real service taxonomy -- confirmed
// the same way, not assumed: 11 real wire types are bare two-token names
// (e.g. "aws_vpc", "aws_instance", "aws_route", "aws_subnet") with no
// third token to serve as a local name at all (handled below: local name
// falls back to the service token itself, non-empty, still valid), and a
// much larger group -- roughly 130 of the 1,682, dominated by AWS's own
// EC2/VPC "core" resource family (aws_vpc, aws_subnet, aws_instance,
// aws_security_group, aws_route_table, aws_internet_gateway, aws_eip, and
// more) -- carry NO explicit service token in their wire name at all
// (Terraform's own AWS provider predates its later services'
// "aws_<service>_*" naming convention for exactly this resource family),
// so this mechanical split fragments them into many small,
// idiosyncratically-named single/few-type packages (e.g. a package named
// "key" for aws_key_pair alone, "flow" for aws_flow_log alone) rather
// than the one curated "ec2" package a hand-maintained taxonomy (Pulumi's
// own bridge, for one real example) would produce. This is a real,
// deliberate scope boundary for this session, not a silently-dropped
// gap: it does not block either of this restructure's two hard
// requirements (a full-provider `go build` compiling clean -- MORE,
// smaller packages only helps that; and the founder's own locked
// per-package naming scheme, which holds regardless of how the boundary
// lines are drawn) -- but a hand-curated wire-type -> canonical-AWS-
// service exception table, matching real per-service reviewability more
// closely, remains real, separately-scopable follow-up work. See
// STATE.md and the UBI-98 Linear thread for the full account.
// apiVersionSuffixPattern matches a bare Kubernetes/Terraform-style API
// version marker token -- "v1", "v2beta2", "v1alpha1", and so on. Used only
// to detect the UBI-112 finding below; not a Kubernetes-specific check --
// any future provider whose wire names carry the same trailing-version
// convention hits the same fold.
var apiVersionSuffixPattern = regexp.MustCompile(`^v[0-9]+(alpha|beta)?[0-9]*$`)

func ServiceAndLocalName(wireType string) (service, localWireName string, err error) {
	tokens := strings.Split(wireType, "_")
	if len(tokens) < 2 || tokens[0] == "" || tokens[1] == "" {
		return "", "", fmt.Errorf("sdk/codegen/ir: ServiceAndLocalName(%q): wire type must be at least \"<provider>_<service>\"", wireType)
	}
	service = tokens[1]
	switch {
	case len(tokens) == 2:
		localWireName = service
	case len(tokens) == 3 && apiVersionSuffixPattern.MatchString(tokens[2]):
		// UBI-112 (hashicorp/kubernetes@3.2.0): a bare version-marker
		// remainder (e.g. "kubernetes_deployment_v1" -> service
		// "deployment", tokens[2:] just "v1") would otherwise become the
		// ENTIRE local name -- a generated file literally named "v1.go",
		// carrying zero information about which resource it defines.
		// Folding the service token back in ("deployment_v1") costs
		// nothing for providers that never hit this shape (AWS/Google's
		// real full schemas confirmed to have zero wire types ending in a
		// bare version token) and fixes every real instance found across
		// Kubernetes' own 81 real resource types.
		localWireName = service + "_" + tokens[2]
	default:
		localWireName = strings.Join(tokens[2:], "_")
	}
	return service, localWireName, nil
}

// ServiceAndLocalNameForType is ServiceAndLocalName's own real fix
// (UBI-98): when rt.RealNamespace is set, use it directly as service
// instead of guessing from a mechanical split of rt.WireType. Confirmed
// live this session against the real, published AWS CFN registry: 60 of
// 408 confirmed real HashiCorp-name resources land in the wrong package
// under the plain split (aws_instance -> "instance," never "ec2"; every
// multi-word real AWS service -- API Gateway, Amazon MQ, Elastic
// Beanstalk -- truncated to its first word alone). rt.RealNamespace is
// empty for every provider that never had this problem (see its own doc
// comment) -- this function falls straight through to
// ServiceAndLocalName(rt.WireType) in that case, so Azure/GCP/
// Kubernetes/GitHub/Datadog templates get byte-for-byte the same output
// they always did.
//
// The real namespace string alone only replaces the SERVICE half of the
// answer -- localWireName still has to be derived from rt.WireType,
// since that's the only place the resource's own local name lives. A
// naive "always strip len(namespace) leading tokens" would break the
// common case where the real namespace and the wire type's own
// remainder never actually share a prefix at all (aws_instance's own
// remainder is "instance," which shares nothing with the real
// namespace "ec2" -- the historical HashiCorp name simply never encoded
// which service "instance" belongs to). So this only strips a REAL,
// confirmed token-run match: accumulate rt.WireType's own remainder
// tokens (after the provider prefix) one at a time, comparing the
// underscore-free run against RealNamespace itself (CFN's real
// namespace strings -- "apigateway," "amazonmq" -- carry no internal
// separator, but HashiCorp's own Terraform convention word-splits them:
// "api_gateway," "amazon_mq"), and only strips the tokens that
// genuinely accumulate to an exact match. No match found (aws_instance
// vs "ec2"): the entire remainder is kept as localWireName, unchanged --
// exactly the real, correct outcome, just filed under the real
// namespace instead of the wrong mechanical guess. Match found (aws_api_gateway_deployment
// vs "apigateway"): "api"+"gateway" accumulates to "apigateway," so
// those two tokens are stripped and localWireName is "deployment," not
// "gateway_deployment." A match that consumes every remaining token
// (localWireName would otherwise be empty) falls back to the namespace
// itself, mirroring ServiceAndLocalName's own len(tokens)==2 case
// directly above.
//
// namespace is UBI-178 piece 4's own real extension of this same
// function, not a separate wrapper: rt.IsDataSource is the one input
// that decides it ("data" when true, "" for an ordinary resource), read
// here so every per-language template asks this ONE function where a
// type belongs, in every dimension, rather than each template carrying
// its own copy of "and also check IsDataSource" -- the exact kind of
// duplicated-in-multiple-files namespace logic that let the Azure/GCP
// service-doubling bugs (UBI-98) go unfound for as long as they did.
// service/localWireName are derived completely unchanged by
// rt.IsDataSource -- a data source's own service/local split is governed
// by the identical RealNamespace-or-mechanical-split logic below, since a
// data source and its same-named resource counterpart (hashicorp/aws's
// own "aws_instance" is both) genuinely belong to the same real service.
// namespace is the only new axis, and it alone is what keeps the two from
// landing at the same generated path.
func ServiceAndLocalNameForType(rt *ResourceType) (namespace, service, localWireName string, err error) {
	if rt.IsDataSource {
		namespace = "data"
	}
	if rt.RealNamespace == "" {
		service, localWireName, err = ServiceAndLocalName(rt.WireType)
		return namespace, service, localWireName, err
	}

	tokens := strings.Split(rt.WireType, "_")
	if len(tokens) < 2 || tokens[0] == "" {
		return "", "", "", fmt.Errorf("sdk/codegen/ir: ServiceAndLocalNameForType(%q): wire type must be at least \"<provider>_<local>\"", rt.WireType)
	}
	service = strings.ToLower(rt.RealNamespace)
	remainder := tokens[1:]

	normNamespace := service
	acc := ""
	matchedThrough := -1
	for i, tok := range remainder {
		acc += strings.ToLower(tok)
		if acc == normNamespace {
			matchedThrough = i
			break
		}
		if len(acc) > len(normNamespace) {
			break
		}
	}

	if matchedThrough == -1 {
		localWireName = strings.Join(remainder, "_")
	} else if matchedThrough == len(remainder)-1 {
		localWireName = service
	} else {
		localWireName = strings.Join(remainder[matchedThrough+1:], "_")
	}
	return namespace, service, localWireName, nil
}

// ServiceLocalName is one resource type's own resolved (namespace,
// service, localWireName) triple, ResolveServiceAndLocalNames' own
// per-type result.
type ServiceLocalName struct {
	Namespace, Service, LocalWireName string
}

// ResolveServiceAndLocalNames is ServiceAndLocalNameForType's own
// collision-aware batch form (UBI-250 follow-up): calling
// ServiceAndLocalNameForType one resource at a time, as every template
// did before this existed, has no way to know that stripping ONE
// resource's own real-namespace prefix produces the identical
// (namespace, service, localWireName) triple ANOTHER, unrelated
// resource already has -- confirmed real and live, not theoretical:
// DigitalOcean's own data_digitalocean_accelerator (no namespace
// prefix to strip, local name "accelerator" from the start) and
// data_digitalocean_dedicated_inference_accelerator (RealNamespace
// "dedicatedinference", whose own "dedicated_inference" prefix strips
// clean, per this function's own stripping rule) both resolve to
// service "dedicatedinference", local "accelerator" -- two real,
// distinct data sources (one lists every accelerator for a dedicated
// inference deployment, the other gets a single one by ID) collapsed
// onto the same generated file path, caught only because
// sdk/codegen/templates/ts's own collision guard refuses to generate
// rather than silently overwrite.
//
// The fix: resolve every resource type's own triple first via
// ServiceAndLocalNameForType, unchanged, then find any (namespace,
// service, localWireName) more than one resource type maps to. For
// every resource type in a colliding group, recompute localWireName
// WITHOUT the real-namespace-prefix strip (the full, unstripped
// remainder of rt.WireType past the provider token) -- the one real
// piece of information the strip was discarding that would have kept
// them apart. A resource type that never had anything stripped in the
// first place (like data_digitalocean_accelerator above) is
// unaffected: its unstripped and stripped forms are already identical.
// Every resource type NOT in a colliding group keeps
// ServiceAndLocalNameForType's own original, unchanged result -- this
// only ever widens a name where doing so is the one thing that
// resolves a real collision, never as a blanket policy change.
//
// Deliberately still local/offline-only (ServiceAndLocalName's own doc
// comment): this only ever looks at the resource types the caller
// already has in memory for one provider's own generation pass, no
// network or external taxonomy involved.
//
// A collision that survives this widening (two resource types whose
// own unstripped remainders are ALSO identical, a genuinely duplicate
// wire type or a real naming clash this function has no basis to
// invent a third name for) is left as ServiceAndLocalNameForType
// already resolved it -- sdk/codegen/templates/ts's own existing
// collision guard is still the real, correct backstop for that case,
// exactly as before this function existed.
func ResolveServiceAndLocalNames(rts []*ResourceType) (map[*ResourceType]ServiceLocalName, error) {
	type key struct{ namespace, service, local string }

	resolved := make(map[*ResourceType]ServiceLocalName, len(rts))
	groups := map[key][]*ResourceType{}

	for _, rt := range rts {
		namespace, service, local, err := ServiceAndLocalNameForType(rt)
		if err != nil {
			return nil, err
		}
		sln := ServiceLocalName{namespace, service, local}
		resolved[rt] = sln
		k := key{namespace, service, local}
		groups[k] = append(groups[k], rt)
	}

	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		for _, rt := range members {
			tokens := strings.Split(rt.WireType, "_")
			unstripped := strings.Join(tokens[1:], "_")
			sln := resolved[rt]
			sln.LocalWireName = unstripped
			resolved[rt] = sln
		}
	}

	return resolved, nil
}

// maxFileStem caps a generated file's own base name (never the exported
// identifier -- pascalCase always derives from the full, untruncated
// localWireName, in every template, so this never touches a package's
// public API surface). JSR's own publish policy caps the last path
// component at 95 characters (jsr.io/docs/quotas-and-limits); this is
// deliberately well under that, not flush against it -- found live
// (UBI-143) against real ARM compound operation-group names: one Azure
// resource was already at 103 characters, and 7 more were already within
// 20 characters of the 95-char cap the day this was added. Applied in
// ir.FileStem, called identically by every language template (ts/go/py),
// so a long resource's file name stays in lockstep across all three --
// never special-cased in just one template.
const maxFileStem = 80

// FileStem derives a filesystem- and registry-safe base file name for
// one resource type's own generated file, from ServiceAndLocalName's own
// localWireName. Short names pass through unchanged (every real name
// across AWS/Datadog/GitHub/Google/Kubernetes today, and all but one
// Azure name). A name over maxFileStem is truncated and given a
// deterministic, content-derived suffix -- never a counter or insertion
// index, which would silently renumber every OTHER long name the moment
// one new resource type is added earlier in a provider's own sorted
// list (GeneratedRepo sorts by WireType before iterating; a counter
// would violate ubiquex-knowledge/docs/engine/schema.md's own "anything feeding generated output
// must be canonical and reproducible" the same way an unhashed timestamp
// would). The suffix is 8 hex characters of SHA-256(localWireName) -- at
// this file count (thousands, not millions, per provider) collision odds
// are astronomically low, and every template's own GeneratedRepo still
// hard-fails on any real path collision regardless (never trusts the
// hash alone).
func FileStem(localWireName string) string {
	if len(localWireName) <= maxFileStem {
		return localWireName
	}
	sum := sha256.Sum256([]byte(localWireName))
	suffix := hex.EncodeToString(sum[:])[:8]
	truncated := localWireName[:maxFileStem-len(suffix)-1]
	return truncated + "_" + suffix
}

// FromSchema translates one real provider resource schema
// (provider.Schema, already-shipped, unchanged) into this package's own
// IR model. wireType is the provider's own type string for this schema.
func FromSchema(wireType string, schema *provider.Schema) (*ResourceType, error) {
	if schema == nil {
		return nil, fmt.Errorf("sdk/codegen/ir: FromSchema(%q): nil schema", wireType)
	}
	fields, skipped, err := blockFields(schema.Block, "")
	if err != nil {
		return nil, fmt.Errorf("sdk/codegen/ir: FromSchema(%q): %w", wireType, err)
	}
	return &ResourceType{WireType: wireType, Fields: fields, SkippedFields: skipped}, nil
}

// blockFields walks one schema block's own Attributes and NestedBlocks
// into IR Fields -- Attributes first, then NestedBlocks, both in the
// schema's own declared order (provider.Block's slices, not a map --
// already deterministic, nothing to sort here; sorting only becomes
// necessary once a cty.Type's own AttributeTypes() map is walked, inside
// typeRefFromCty, below). pathPrefix is this block's own dot-path
// location within the resource (e.g. "spec.versions" for a nested block
// reached that way) -- purely for SkippedFields' own reporting, never
// consulted for translation itself.
func blockFields(b provider.Block, pathPrefix string) ([]Field, []string, error) {
	fields := make([]Field, 0, len(b.Attributes)+len(b.NestedBlocks))
	var skipped []string

	for _, a := range b.Attributes {
		if !isValidWireName(a.Name) {
			skipped = append(skipped, dotPath(pathPrefix, a.Name))
			continue
		}
		cty, err := ctyjson.UnmarshalType(a.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("attribute %q: parse type: %w", a.Name, err)
		}
		ref, innerSkipped, err := typeRefFromCty(cty, dotPath(pathPrefix, a.Name), attrsByName(a.NestedAttributes))
		if err != nil {
			return nil, nil, fmt.Errorf("attribute %q: %w", a.Name, err)
		}
		skipped = append(skipped, innerSkipped...)
		fields = append(fields, Field{
			WireName:          a.Name,
			Type:              ref,
			Description:       a.Description,
			Required:          a.Required,
			Optional:          a.Optional,
			Computed:          a.Computed,
			Sensitive:         a.Sensitive,
			DescriptionSource: descriptionSourceFor(a.Description),
		})
	}

	for _, nb := range b.NestedBlocks {
		if !isValidWireName(nb.TypeName) {
			// The whole nested object is unrepresentable without a valid
			// container name, regardless of whether its own inner fields
			// would individually be fine -- reported as one skip, not
			// descended into.
			skipped = append(skipped, dotPath(pathPrefix, nb.TypeName))
			continue
		}
		inner, innerSkipped, err := blockFields(nb.Block, dotPath(pathPrefix, nb.TypeName))
		if err != nil {
			return nil, nil, fmt.Errorf("nested block %q: %w", nb.TypeName, err)
		}
		skipped = append(skipped, innerSkipped...)
		object := TypeRef{Kind: KindObject, Object: inner}
		var ref TypeRef
		switch nb.Nesting {
		case provider.NestingList:
			ref = TypeRef{Kind: KindList, Element: &object}
		case provider.NestingSet:
			ref = TypeRef{Kind: KindSet, Element: &object}
		case provider.NestingMap:
			ref = TypeRef{Kind: KindMap, Element: &object}
		default: // Single, Group -- both surface as a bare object field,
			// exactly matching provider/ctyvalue.go's own blockObjectType
			// switch (the same two nesting modes fall through to "inner"
			// unwrapped there, for the same real-schema reason).
			ref = object
		}
		fields = append(fields, Field{WireName: nb.TypeName, Type: ref})
	}

	return fields, skipped, nil
}

// isValidWireName reports whether name is safe to carry through into a
// generated identifier in every real, supported target language -- the
// identical real character set each language template's own
// splitWireName already enforces (plain ASCII lowercase letters, digits,
// underscore), checked once here so an unrepresentable field is skipped
// before it ever reaches template generation, rather than failing the
// whole resource type there.
//
// Real, structural finding, checkpoint 10: a character-set check alone
// is not sufficient -- a name whose own first non-underscore character
// is a digit produces an INVALID Go/Python identifier once translated,
// even though every individual character in it is individually allowed.
// Confirmed live, GitHub's own real, published "reaction-rollup" schema
// (github_commit_comment.reactions, among others): the real wire
// property "-1" (GitHub's own thumbs-down reaction count) is
// ToSnakeCase'd, upstream in ubx-provider-dynamic, into "_1" (the
// leading "-" becomes "_", identical to every other separator
// character) -- "_1" passes THIS check (both "_" and "1" are
// individually allowed), but pascalCase's own segment-splitting (on
// "_") then treats the leading underscore as an empty first segment,
// silently drops it, and emits a bare "1" as the exported Go field
// name -- a real Go parse failure ("expected '}', found 1"), not caught
// until this field's own PARENT ("reactions") -- itself computed-only
// at the top level -- became reachable for the first time via the new
// Attrs struct (sdk/codegen/templates/go and .../py); Go/Python's own
// prior, settable-fields-only nested-struct collection had never
// visited this real field at all before.
func isValidWireName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' {
			return false
		}
	}
	// A name that is entirely underscores, or whose first non-underscore
	// character is a digit, has no real, safe identifier to become in
	// any target language -- pascalCase's own leading-underscore-strip
	// (every language template applies the identical rule) would either
	// produce an empty identifier or one starting with a digit.
	trimmed := strings.TrimLeft(name, "_")
	if trimmed == "" || (trimmed[0] >= '0' && trimmed[0] <= '9') {
		return false
	}
	return true
}

// descriptionSourceFor is FromSchema's own default DescriptionSource --
// see Field.DescriptionSource's own doc comment for why this package
// only ever sets Model/None, never AIInferred.
func descriptionSourceFor(description string) DescriptionSource {
	if description == "" {
		return DescriptionSourceNone
	}
	return DescriptionSourceModel
}

// dotPath joins a path prefix and a field name for SkippedFields'
// own reporting -- "" prefix means top-level, no leading dot.
func dotPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

// typeRefFromCty converts a parsed cty.Type (already verified against a
// real provider schema by ctyjson.UnmarshalType -- reused, never
// hand-reimplemented) into this package's own TypeRef, recursively.
//
// The IsObjectType case is real, checked defensiveness, not a
// hypothetical: provider/ctyvalue.go's own encodeGenericValue comment
// notes a schema Attribute's Type is always primitive/list/set/map in
// every real provider schema this codebase has seen (object shapes only
// ever arise from NestedBlocks, handled separately in blockFields,
// above) -- this branch exists so a future protocol version or an
// unusual provider that DOES declare an object-typed attribute directly
// degrades to a correct IR translation instead of an opaque error,
// mirroring encodeGenericValue's own "defensiveness, never actually
// exercised" posture exactly.
// typeRefFromCty also returns skipped -- real field names encountered
// inside the IsObjectType branch, below, that isValidWireName rejects
// (the identical real "$ref"/"$schema" case blockFields' own attribute
// loop already handles, but reachable a SECOND, genuinely different way
// here: a schema-level object appearing as the VALUE of a List/Set/Map
// element or another Object's own attribute, never wrapped in a
// NestedBlock at all -- confirmed live against Kubernetes' own real
// CustomResourceDefinition, whose JSONSchemaProps-shaped fields reach
// this branch, not blockFields' own NestedBlocks one). pathPrefix
// threads the same dot-path SkippedFields reporting blockFields already
// establishes down through this recursion too.
// meta carries the real per-nested-attribute metadata
// (Description/Required/Optional/Computed/Sensitive) provider.Attribute.NestedAttributes
// preserves for whatever real tfplugin6 NestedType attribute ty was
// derived from -- ty itself, being a plain cty.Type, has no room for any
// of this (see provider.Attribute.NestedAttributes' own doc comment for
// the full real finding: this data was silently discarded here before
// checkpoint 11, for every real dynamic-provider-sourced nested field,
// confirmed live against Kubernetes' own real
// kubernetes_apps_deployment.spec.replicas, which has a real, rich
// source description that never survived past this exact point). meta
// is nil (not an error) for a scalar/list/set/map-of-scalar ty, or for
// any real provider whose own nested shape came from the legacy
// NestedBlock mechanism instead (v5, or a v6 provider that never used
// NestedType at all) -- both real, honest "no extra metadata available"
// cases, not failures; every field in that case simply keeps its own
// real, honest zero-value Required/Optional/Computed/Description,
// unchanged from before this fix.
func typeRefFromCty(ty cty.Type, pathPrefix string, meta map[string]provider.Attribute) (TypeRef, []string, error) {
	switch {
	case ty == cty.String:
		return TypeRef{Kind: KindScalar, Scalar: ScalarString}, nil, nil
	case ty == cty.Number:
		return TypeRef{Kind: KindScalar, Scalar: ScalarNumber}, nil, nil
	case ty == cty.Bool:
		return TypeRef{Kind: KindScalar, Scalar: ScalarBool}, nil, nil
	case ty == cty.DynamicPseudoType:
		return TypeRef{Kind: KindScalar, Scalar: ScalarDynamic}, nil, nil
	case ty.IsListType():
		el, skipped, err := typeRefFromCty(ty.ElementType(), pathPrefix, meta)
		if err != nil {
			return TypeRef{}, nil, err
		}
		return TypeRef{Kind: KindList, Element: &el}, skipped, nil
	case ty.IsSetType():
		el, skipped, err := typeRefFromCty(ty.ElementType(), pathPrefix, meta)
		if err != nil {
			return TypeRef{}, nil, err
		}
		return TypeRef{Kind: KindSet, Element: &el}, skipped, nil
	case ty.IsMapType():
		el, skipped, err := typeRefFromCty(ty.ElementType(), pathPrefix, meta)
		if err != nil {
			return TypeRef{}, nil, err
		}
		return TypeRef{Kind: KindMap, Element: &el}, skipped, nil
	case ty.IsObjectType():
		atys := ty.AttributeTypes()
		names := make([]string, 0, len(atys))
		for name := range atys {
			names = append(names, name)
		}
		// Determinism is a feature (CLAUDE.md's own standing rule):
		// cty.Type.AttributeTypes() returns a Go map, so its keys are
		// walked in sorted order here -- codegen output (and the
		// conformance suite's own byte-identical comparison, ubiquex-knowledge/records/retired/sdk.md)
		// must never depend on map iteration order, the same discipline
		// cli/providerpool.go's sortedProviderSources already applies.
		sort.Strings(names)
		fields := make([]Field, 0, len(names))
		var skipped []string
		for _, name := range names {
			if !isValidWireName(name) {
				skipped = append(skipped, dotPath(pathPrefix, name))
				continue
			}
			// m is the real, honest zero-value provider.Attribute{} when
			// meta itself is nil or has no entry for this real name --
			// exactly the same "no extra metadata available" case
			// documented above, at every recursion depth, not just the
			// top one.
			m := meta[name]
			el, innerSkipped, err := typeRefFromCty(atys[name], dotPath(pathPrefix, name), attrsByName(m.NestedAttributes))
			if err != nil {
				return TypeRef{}, nil, err
			}
			skipped = append(skipped, innerSkipped...)
			fields = append(fields, Field{
				WireName:          name,
				Type:              el,
				Description:       m.Description,
				Required:          m.Required,
				Optional:          m.Optional,
				Computed:          m.Computed,
				Sensitive:         m.Sensitive,
				DescriptionSource: descriptionSourceFor(m.Description),
			})
		}
		return TypeRef{Kind: KindObject, Object: fields}, skipped, nil
	default:
		return TypeRef{}, nil, fmt.Errorf("unsupported cty type %s", ty.FriendlyName())
	}
}

// attrsByName indexes attrs (provider.Attribute.NestedAttributes, in
// real, deterministic wire order already) by name for typeRefFromCty's
// own real per-recursion-level lookups -- nil in, nil out, the common
// "no nested metadata at this level" case.
func attrsByName(attrs []provider.Attribute) map[string]provider.Attribute {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]provider.Attribute, len(attrs))
	for _, a := range attrs {
		out[a.Name] = a
	}
	return out
}
