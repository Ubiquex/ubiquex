package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// Marker keys -- ubiquex-knowledge/docs/engine/schema.md's value-encoding conventions. $ref/$cross
// are input-only (ubiquex-knowledge/docs/engine/resolver.md: "never appears in the resolved
// output"); $computed/$secret/$ephemeral are the existing, founding-draft
// markers, used exactly as already drafted.
const (
	markerRef       = "$ref"
	markerCross     = "$cross"
	markerSecret    = "$secret"
	markerComputed  = "$computed"
	markerEphemeral = "$ephemeral"
)

// markerKeys is every recognized marker key (ubiquex-knowledge/docs/engine/schema.md's own
// value-encoding vocabulary) -- used generically by isAnyMarkerShape/
// containsMarker/the suspicious-string-literal check below, which don't
// care WHICH specific marker they're looking for, only whether one is
// present at all.
var markerKeys = []string{markerRef, markerCross, markerSecret, markerComputed, markerEphemeral}

// isAnyMarkerShape reports whether v is a single-key object whose one
// key is a recognized marker key -- the shape-only check asMarker/
// isComputedMarker/isEphemeralMarker each already perform for one
// specific key, generalized to "is this ANY marker at all" for
// containsMarker's own walk, which doesn't care which marker it finds.
func isAnyMarkerShape(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	for _, k := range markerKeys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// containsMarker reports whether v (an already-decoded JSON value)
// carries a $ref/$cross/$secret/$computed/$ephemeral marker anywhere
// within it, at any depth -- UBI-63's own "JSON-embedded refs"
// amendment (bug 1): distinguishes a JSON-envelope string that needs
// marker resolution (typically an IAM-policy-shaped document with a
// $ref standing in for what would otherwise be a literal ARN) from an
// ordinary string that merely happens to parse as JSON with nothing to
// resolve at all (a hand-authored, already-concrete literal policy
// document, say) -- the latter is left completely untouched, byte for
// byte, exactly as before this amendment existed. Never descends INTO a
// marker's own inner object once one is found -- a marker's own "to"/
// "from" strings are never themselves further JSON-embedded refs; one
// level of this convention is what's defined, not an arbitrarily
// recursive one.
func containsMarker(v interface{}) bool {
	switch t := v.(type) {
	case map[string]interface{}:
		if isAnyMarkerShape(t) {
			return true
		}
		for _, vv := range t {
			if containsMarker(vv) {
				return true
			}
		}
		return false
	case []interface{}:
		for _, vv := range t {
			if containsMarker(vv) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// unsafeToEmbedSecret reports whether v (a fully-resolved JSON value)
// still carries an unresolved $secret marker anywhere -- no redaction
// path exists for a marker buried inside an opaque string-typed
// attribute's own content (core.Redact's own walk only ever inspects
// attributes the provider's schema itself flags Sensitive, and a
// JSON-embedding attribute like an IAM policy string essentially never
// is, so a $secret reaching here would ship unredacted). $ref/$cross are
// never returned unresolved by resolveRef/resolveCross (an error
// surfaces well before this point if either can't resolve), and
// $ephemeral is a terminal flag with no data to lose from being
// embedded literally, so neither needs blocking here.
//
// $computed is deliberately NOT checked here (UBI-63 session 2's own
// "deferred materialization" amendment, ubiquex-knowledge/docs/engine/resolver.md): this function
// used to also refuse an unresolved $computed marker, on the reasoning
// that there was no real value yet to write in its place. That refusal
// made a real, common AWS pattern unusable -- same-batch resources
// referencing each other's ARNs inside IAM policy JSON (a role's inline
// policy naming a sibling queue's ARN, all created together) is the
// flagship case, and the refusal forced a two-proposal workaround
// (create the queue, ship it, THEN author the policy against its real
// ARN) that was never an acceptable final answer for something this
// common. A JSON-embedded $computed marker is instead allowed to persist
// into the signed proposal as a template, substituted for a real value
// at ship time by core/executor's substituteComputed (extended to walk
// into a JSON-embedded string exactly like this package's own
// containsMarker already does for resolve-time detection) -- the same
// "outputs feed forward into dependents mid-walk" mechanism a top-level
// $computed marker already relies on, now reaching one level into a
// string attribute's own decoded interior too.
func unsafeToEmbedSecret(v interface{}) bool {
	switch t := v.(type) {
	case map[string]interface{}:
		if _, ok := asMarker(t, markerSecret); ok {
			return true
		}
		for _, vv := range t {
			if unsafeToEmbedSecret(vv) {
				return true
			}
		}
		return false
	case []interface{}:
		for _, vv := range t {
			if unsafeToEmbedSecret(vv) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// asMarker reports whether v is exactly {key: inner-object} -- one key,
// mirroring core.RedactedMarkerKey's own "$redacted" recognition
// convention (core/redacted.go's isRedactedMarker): any other shape
// (additional keys, a non-object value under the key) is not a marker.
func asMarker(v interface{}, key string) (map[string]interface{}, bool) {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return nil, false
	}
	inner, ok := m[key]
	if !ok {
		return nil, false
	}
	innerMap, ok := inner.(map[string]interface{})
	if !ok {
		return nil, false
	}
	return innerMap, true
}

// isEphemeralMarker reports whether v is exactly {"$ephemeral": true} --
// atomic, like $redacted: a value that existed but was deliberately
// excluded from what got persisted, so there is nothing else in the
// object to represent (ubiquex-knowledge/docs/engine/resolver.md's own "Ephemeral" section).
func isEphemeralMarker(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	b, ok := m[markerEphemeral].(bool)
	return ok && b
}

// isComputedMarker reports whether v is exactly {"$computed": {...}}.
func isComputedMarker(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	_, ok = m[markerComputed]
	return ok
}

// splitRefTarget splits a "$ref"/"$cross" target string
// "<stack>.<type>.<name>.<attr-path>" into its address portion and
// attribute path (internal/attrpath) -- core.ParseAddress's own SplitN(s, ".", 3) convention,
// extended one component further (the canonical address+path form
// ubiquex-knowledge/docs/engine/schema.md's amendment uses for both $ref.to and $cross.to).
func splitRefTarget(s string) (addr string, path string, err error) {
	parts := strings.SplitN(s, ".", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", "", fmt.Errorf("%w: %q is not a well-formed <stack>.<type>.<name>.<path> reference", ErrRefNotFound, s)
	}
	if path, err = attrpath.Canonical(parts[3]); err != nil {
		return "", "", fmt.Errorf("%w: %q: %w", ErrRefNotFound, s, err)
	}
	return parts[0] + "." + parts[1] + "." + parts[2], path, nil
}

// noAttribute is what a reference to addr's path is refused with if state has
// nothing there. A key with a dot in it that was not quoted is a likely
// mistake.
func noAttribute(addr, path string, state map[string]interface{}) error {
	for _, keys := range attrpath.OldReadings(path) {
		if as := attrpath.Of(keys...); as != path {
			if _, ok := core.AttributeAt(state, as); ok {
				return fmt.Errorf("%w: %s.%s. A key with a dot in it has to be quoted: %s.%s", ErrRefNotFound, addr, path, addr, as)
			}
		}
	}
	return fmt.Errorf("%w: %s.%s", ErrRefNotFound, addr, path)
}

// recordedAttribute is the value that state, addr's recorded one, has at path.
func recordedAttribute(state json.RawMessage, addr core.Address, path string) (interface{}, error) {
	raw, ok, err := core.DotGet(state, path)
	if err != nil {
		return nil, err
	}
	if !ok {
		var decoded map[string]interface{}
		_ = json.Unmarshal(state, &decoded) // DotGet has
		if core.UnsettledOnTheWayTo(decoded, path) {
			return nil, fmt.Errorf("%s.%s: %w", addr, path, core.ErrUnsettled)
		}
		return nil, noAttribute(addr.String(), path, decoded)
	}
	if core.HoldsUnsettled(raw) {
		return nil, fmt.Errorf("%s.%s: %w", addr, path, core.ErrUnsettled)
	}
	var v interface{}
	return v, json.Unmarshal(raw, &v)
}

// scanRefEdges walks a raw (unresolved) config value and returns the
// canonical addresses of every $ref target that's also in this batch --
// the dependency-graph edges for this resource, computed before any value
// is actually resolved (ubiquex-knowledge/docs/engine/resolver.md's own two-pass shape: scan for
// edges, topo-sort, then resolve in that order -- resolving a ref needs to
// know whether its target is already resolved, which needs the order,
// which needs every edge first). $cross never contributes an edge (a
// neighbor stack's resources are never in this batch); $secret/$ephemeral
// are atomic and never walked into.
//
// A string leaf is also checked for a JSON-embedded ref (UBI-63 bug 1):
// without this, a $ref buried inside a JSON-encoded string attribute
// (an IAM policy document referencing another resource's ARN, say)
// would be invisible to edge-scanning even after resolveValue below
// learned to resolve it -- the dependency graph would still miss the
// edge, and the exact "arbitrary walk order" failure this ticket found
// live would still happen, just one layer deeper than before.
func scanRefEdges(v interface{}, batch map[string]*batchEntry) ([]string, error) {
	seen := map[string]bool{}
	var walk func(v interface{}) error
	walk = func(v interface{}) error {
		switch t := v.(type) {
		case map[string]interface{}:
			if inner, ok := asMarker(t, markerRef); ok {
				to, _ := inner["to"].(string)
				addrStr, _, err := splitRefTarget(to)
				if err != nil {
					return err
				}
				if _, inBatch := batch[addrStr]; inBatch {
					seen[addrStr] = true
				}
				return nil
			}
			if _, ok := asMarker(t, markerCross); ok {
				return nil
			}
			if _, ok := asMarker(t, markerSecret); ok {
				return nil
			}
			if isEphemeralMarker(t) {
				return nil
			}
			for _, vv := range t {
				if err := walk(vv); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, vv := range t {
				if err := walk(vv); err != nil {
					return err
				}
			}
		case string:
			var decoded interface{}
			if err := json.Unmarshal([]byte(t), &decoded); err == nil && containsMarker(decoded) {
				return walk(decoded)
			}
		}
		return nil
	}
	if err := walk(v); err != nil {
		return nil, err
	}
	edges := make([]string, 0, len(seen))
	for k := range seen {
		edges = append(edges, k)
	}
	sort.Strings(edges)
	return edges, nil
}

// unionDependsOn merges ri.DependsOn (ubiquex-knowledge/docs/engine/schema.md's own "Amendment:
// ResourceIntent.DependsOn", UBI-47 -- a topology-only dependency signal
// with no config-attribute opinion, the diagram medium's own real need)
// into edges, the same set scanRefEdges already derived from $ref/$cross
// markers found inside config -- one dependency graph, not two.
//
// Exactly the same two-case split scanRefEdges/resolveRef already
// established for $ref: an address inside this batch becomes a real
// dependency-graph edge (execution ordering, cycle detection, and the
// resolved output's own depends_on); an address already recorded in the
// ledger (not in this batch) is validated to exist -- via the identical
// l.FoldState lookup resolveRef's own non-batch $ref case already uses --
// but never added as an edge, since there's nothing to wait for, it
// already exists. resolveOnce records it as a resolution input instead, so
// that a later destroy knows of it (UBI-362). One in another stack is refused,
// also if the two share a ledger: a destroy there does not look here. An
// address that resolves to neither is ErrRefNotFound, the identical sentinel a
// dangling $ref already produces, not a new
// diagram-specific one -- a broken reference is a broken reference
// regardless of which mechanism named it. destroySet mirrors resolveRef's
// own ErrRefToDestroyTarget check: depending on something this same
// proposal is also destroying is never sound, whichever mechanism named
// the dependency.
func unionDependsOn(edges []string, dependsOn []string, batch map[string]*batchEntry, destroySet map[string]bool, l *core.Ledger, from core.Address) ([]string, error) {
	if len(dependsOn) == 0 {
		return edges, nil
	}
	seen := make(map[string]bool, len(edges))
	for _, e := range edges {
		seen[e] = true
	}
	out := append([]string(nil), edges...)
	for _, to := range dependsOn {
		if destroySet[to] {
			return nil, fmt.Errorf("%w: %s (named in %s's own depends_on)", ErrRefToDestroyTarget, to, from)
		}
		if _, inBatch := batch[to]; inBatch {
			if !seen[to] {
				seen[to] = true
				out = append(out, to)
			}
			continue
		}
		addr, ok := core.ParseAddress(to)
		if !ok {
			return nil, fmt.Errorf("%w: %q is not a valid address (named in %s's own depends_on)", ErrRefNotFound, to, from)
		}
		if addr.Stack != from.Stack {
			return nil, fmt.Errorf("%w: %s is in another stack (named in %s's own depends_on)", ErrRefNotFound, to, from)
		}
		_, found, err := l.FoldState(addr)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: depends_on %s: %w", from, to, err)
		}
		if !found {
			return nil, fmt.Errorf("%w: %s (named in %s's own depends_on)", ErrRefNotFound, to, from)
		}
	}
	sort.Strings(out)
	return out, nil
}

// resolveValue walks a resource's raw config (or a sub-value of it) and
// replaces every $ref/$cross/$secret/$ephemeral marker per
// ubiquex-knowledge/docs/engine/resolver.md's own rules. path is the dot-notation attribute path to
// v itself (root call: ""), used only for $secret's IsSensitive check --
// the one place resolution needs to know exactly where in typeName's own
// schema this value sits. from is the CONTAINING resource's own address
// string (the root call's caller, resolveOnce, always passes e.addr.String()
// -- constant across one resource's whole config walk, never re-derived
// per sub-value) -- threaded through purely so resolveCross can stamp
// core.ResolutionInput.From (ubiquex-knowledge/docs/engine/schema.md's "Amendment: cross-stack pin
// attribution", UBI-47 session 4): which local resource's own config held
// the $cross marker, not just which neighbor address it pinned.
// destroyAddrs is the current batch's own destroys[] set
// (ubiquex-knowledge/docs/engine/resolver.md's "Amendment (UBI-30): destroys") -- threaded through
// so resolveRef can refuse a $ref into a resource this same proposal is
// removing (ErrRefToDestroyTarget); nil/empty for a proposal with no
// destroys, same as always.
//
// scope is the WithLedgerScope check, nil when the caller set none, which
// refuses every $cross. resolveCross applies it before opening any neighbour ledger.
func resolveValue(v interface{}, path, typeName, from string, l *core.Ledger, schema SchemaInspector, batch map[string]*batchEntry, destroyAddrs map[string]bool, scope LedgerScope) (interface{}, []core.ResolutionInput, error) {
	switch t := v.(type) {
	case map[string]interface{}:
		if inner, ok := asMarker(t, markerRef); ok {
			return resolveRef(inner, batch, destroyAddrs, l)
		}
		if inner, ok := asMarker(t, markerCross); ok {
			return resolveCross(inner, from, l, scope)
		}
		if inner, ok := asMarker(t, markerSecret); ok {
			if !schema.IsSensitive(typeName, path) {
				return nil, nil, fmt.Errorf("%w: %s.%s", ErrSecretNotSensitive, typeName, path)
			}
			return map[string]interface{}{markerSecret: inner}, nil, nil
		}
		if isEphemeralMarker(t) {
			return t, nil, nil
		}
		out := make(map[string]interface{}, len(t))
		var allInputs []core.ResolutionInput
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPath := attrpath.Join(path, k)
			rv, inputs, err := resolveValue(t[k], childPath, typeName, from, l, schema, batch, destroyAddrs, scope)
			if err != nil {
				return nil, nil, err
			}
			out[k] = rv
			allInputs = append(allInputs, inputs...)
		}
		return out, allInputs, nil
	case []interface{}:
		out := make([]interface{}, len(t))
		var allInputs []core.ResolutionInput
		for i, vv := range t {
			rv, inputs, err := resolveValue(vv, path, typeName, from, l, schema, batch, destroyAddrs, scope)
			if err != nil {
				return nil, nil, err
			}
			out[i] = rv
			allInputs = append(allInputs, inputs...)
		}
		return out, allInputs, nil
	case string:
		return resolveStringValue(t, path, typeName, from, l, schema, batch, destroyAddrs, scope)
	default:
		return v, nil, nil
	}
}

// resolveStringValue handles a config leaf that arrived as a JSON
// string -- UBI-63 bug 1's own two-part fix. First, a hard refusal for
// a string that LOOKS like a mis-encoded marker attempt (starts with a
// recognized marker key + ":", e.g. "$ref:payments.aws_iam_role.
// ci-runner.arn") -- the exact shape an earlier version of this
// project's own md-medium intent pipeline was (wrongly) instructed to
// produce, confirmed live: this must never silently reach a real
// provider as a broken literal, regardless of which upstream producer
// made the mistake or whether intentprovider/claude's own system prompt
// has since been fixed (ubiquex-knowledge/records/resolver-adversarial.md's own "hard
// refusal, not a silent pass-through" standard). Second, the
// "JSON-embedded refs" amendment: a string that parses as JSON AND
// carries a marker somewhere within (typically an IAM policy document
// with a $ref standing in for what would otherwise be a literal ARN,
// since the provider's own schema still wants a single opaque string
// for that attribute) gets decoded, resolved exactly like any other
// config value, then re-serialized back into its own canonical JSON
// string form -- Go's own encoding/json sorts object keys when
// marshaling a map, so this round trip is already deterministic with no
// extra canonicalization helper needed. An ordinary string that merely
// happens to parse as JSON but carries no marker at all (a hand-
// authored, already-concrete literal policy document, say) is left
// completely untouched, byte for byte -- exactly today's behavior for
// every string value that existed before this amendment.
//
// A resolved $computed marker is allowed to persist into the
// re-serialized string as-is (UBI-63 session 2's own "deferred
// materialization" amendment) -- the signed proposal then carries a
// template, filled in for real at ship time by core/executor. Only
// unsafeToEmbedSecret gates this re-encode now; see its own doc comment
// for why $computed was removed from that check and $secret wasn't.
func resolveStringValue(t, path, typeName, from string, l *core.Ledger, schema SchemaInspector, batch map[string]*batchEntry, destroyAddrs map[string]bool, scope LedgerScope) (interface{}, []core.ResolutionInput, error) {
	for _, key := range markerKeys {
		prefix := key + ":"
		if strings.HasPrefix(t, prefix) {
			if schema.IsSensitive(typeName, path) {
				return nil, nil, fmt.Errorf("%w: %s.%s -- wire markers are objects, e.g. {\"$secret\": {\"name\": \"...\"}}, never a string prefixed with %q",
					ErrMarkerStringLiteral, typeName, path, prefix)
			}
			return nil, nil, fmt.Errorf("%w: %s.%s: %q -- wire markers are objects, e.g. {\"$ref\": {\"to\": \"...\"}}, never a string prefixed with %q",
				ErrMarkerStringLiteral, typeName, path, t, prefix)
		}
	}

	var decoded interface{}
	if err := json.Unmarshal([]byte(t), &decoded); err != nil || !containsMarker(decoded) {
		return t, nil, nil
	}

	resolved, inputs, err := resolveValue(decoded, path, typeName, from, l, schema, batch, destroyAddrs, scope)
	if err != nil {
		return nil, nil, err
	}
	if unsafeToEmbedSecret(resolved) {
		return nil, nil, fmt.Errorf("%w: %s.%s",
			ErrSecretEmbeddedInString, typeName, path)
	}
	b, err := json.Marshal(resolved)
	if err != nil {
		return nil, nil, fmt.Errorf("%s.%s: re-encode resolved JSON-embedded value: %w", typeName, path, err)
	}
	return string(b), inputs, nil
}

// resolveRef resolves one $ref marker's inner {"to": "..."} -- either to a
// sibling create/modify in this same batch (already resolved, by topo
// order) or an already-ledgered resource this batch doesn't touch
// (ubiquex-knowledge/docs/engine/resolver.md's own two cases). A target this same proposal is also
// destroying is refused outright (ErrRefToDestroyTarget, ubiquex-knowledge/docs/engine/resolver.md's
// "Amendment (UBI-30): destroys") -- referencing a resource whose value is
// being removed in the same breath is never sound, and rejecting it here
// is what guarantees a same-batch modify that depends on a destroy target
// (the "handled" case in resolveDestroys) provably no longer references it
// by the time that modify's own config is resolved.
//
// A same-batch target's own IsComputed check reads target's own resolved
// provider (target.provider.Schema), not the caller's -- ubiquex-knowledge/docs/engine/resolver.md's
// own "Amendment (2026-07-18, UBI-43): multi-provider stacks" -- since a
// $ref can cross a provider boundary (an aws_db_instance node referenced
// by a helm_release node's own config), the schema that answers "is this
// attribute Computed" must be the REFERENCED resource's own provider, set
// on every batch entry before any value resolution begins (resolveOnce's
// own resources[] loop), never the schema of whichever entry happens to
// be resolving right now.
func resolveRef(inner map[string]interface{}, batch map[string]*batchEntry, destroyAddrs map[string]bool, l *core.Ledger) (interface{}, []core.ResolutionInput, error) {
	to, _ := inner["to"].(string)
	addrStr, attrPath, err := splitRefTarget(to)
	if err != nil {
		return nil, nil, err
	}
	if destroyAddrs[addrStr] {
		return nil, nil, fmt.Errorf("%w: %s.%s", ErrRefToDestroyTarget, addrStr, attrPath)
	}

	if target, inBatch := batch[addrStr]; inBatch {
		if target.resolvedConfig == nil {
			return nil, nil, fmt.Errorf("resolve: internal: %s referenced before it was resolved (topo order bug)", addrStr)
		}
		// UBI-178: the IsComputed-triggered $computed deferral only ever
		// applies to a RESOURCE reference -- a genuinely real gap for a
		// resource (its own schema-Computed attributes, like "id," don't
		// exist yet at resolve time; deferred to real ship-time
		// substitution, ubiquex-knowledge/docs/engine/schema.md's own deferred-materialization
		// amendment). A data source has no such gap: its own real read
		// already happened, synchronously, earlier in this exact topo
		// walk (resolveOnce's own value-resolution loop) -- by the time
		// ANY other entry could reach this branch referencing it, every
		// one of its attributes is already a real, concrete, observed
		// value, never something to defer.
		if target.di == nil && target.provider.Schema.IsComputed(target.ri.Type, attrPath) {
			// An apply would decline it, once the target is created (UBI-361).
			if holdsSensitive(target.provider.Schema, target.ri.Type, attrPath) {
				return nil, nil, fmt.Errorf("%w: %s.%s. ubx keeps no value of a sensitive attribute, so it can't give one to another resource. "+
					"Set both from a secret that the stack's .ubx/config declares: {\"$secret\": {\"name\": \"...\"}}", ErrRefToSensitive, addrStr, attrPath)
			}
			return map[string]interface{}{
				markerComputed: map[string]interface{}{"from": addrStr + "." + attrPath},
			}, nil, nil
		}
		val, ok := core.AttributeAt(target.resolvedConfig, attrPath)
		if !ok {
			return nil, nil, noAttribute(addrStr, attrPath, target.resolvedConfig)
		}
		if isComputedMarker(val) {
			return nil, nil, fmt.Errorf("%w: %s.%s resolved to $computed, but %s's own schema says this attribute is concrete",
				ErrComputedWhereConcreteRequired, addrStr, attrPath, target.typeName())
		}
		return val, nil, nil
	}

	addr, ok := core.ParseAddress(addrStr)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q is not a valid address", ErrRefNotFound, addrStr)
	}
	state, found, err := l.FoldState(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve ref %s: %w", to, err)
	}
	if !found {
		return nil, nil, fmt.Errorf("%w: %s", ErrRefNotFound, addr)
	}
	decoded, err := recordedAttribute(state, addr, attrPath)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve ref %s: %w", to, err)
	}
	return decoded, nil, nil
}

// referencesIn is each $ref in e's config that became a value, from what the
// ledger recorded or from what this change sets itself. One that is not known
// yet is a $computed marker, which says where it comes from by itself.
//
// A data source is no resource, so nothing refers to it once it was read.
func referencesIn(e *batchEntry, batch map[string]*batchEntry) ([]core.Reference, error) {
	var raw interface{}
	if err := json.Unmarshal(e.rawValue(), &raw); err != nil {
		return nil, err
	}
	var out []core.Reference
	var walk func(v interface{}, path string) error
	walk = func(v interface{}, path string) error {
		switch t := v.(type) {
		case map[string]interface{}:
			if inner, ok := asMarker(t, markerRef); ok {
				to, _ := inner["to"].(string)
				addr, attr, err := splitRefTarget(to)
				if err != nil {
					return err
				}
				if from := batch[addr]; from == nil || !from.isDataSource() {
					out = append(out, core.Reference{Resource: e.addr, Path: path, From: addr + "." + attr})
				}
				return nil
			}
			if isAnyMarkerShape(t) {
				return nil
			}
			for _, k := range slices.Sorted(maps.Keys(t)) {
				if err := walk(t[k], attrpath.Join(path, k)); err != nil {
					return err
				}
			}
		case []interface{}:
			for i, el := range t {
				if err := walk(el, attrpath.Join(path, strconv.Itoa(i))); err != nil {
					return err
				}
			}
		case string:
			var doc interface{}
			if json.Unmarshal([]byte(t), &doc) == nil && containsMarker(doc) {
				return walk(doc, path)
			}
		}
		return nil
	}
	return out, walk(raw, "")
}

// holdsSensitive reports whether what typeName has at path is sensitive, is in
// something sensitive, or has something sensitive in it.
func holdsSensitive(schema SchemaInspector, typeName, path string) bool {
	if schema.IsSensitive(typeName, path) {
		return true
	}
	sp, ok := schema.(SensitivePlacer)
	if !ok {
		return false
	}
	places, _ := sp.SensitivePlaces(typeName)
	return slices.ContainsFunc(places, func(place string) bool {
		return attrpath.Within(place, path) || attrpath.Within(path, place)
	})
}

// resolveCross resolves one $cross marker's inner
// {"ledger_dir": "...", "to": "..."} (the legacy, forever-supported,
// explicit-path shape) or {"stack": "...", "to": "..."} (UBI-32 Arc B's
// own "resolve by NAME against the base," ubiquex-knowledge/records/retired/architecture.md --
// Addressing) into the neighbor's own already-applied, already-concrete
// FoldState (ubiquex-knowledge/docs/engine/resolver.md's own "Cross-stack refs" section),
// recording pinned_head as a new resolution.inputs entry (ubiquex-knowledge/docs/engine/schema.md's
// amendment). l is the CURRENT stack's own ledger -- consulted only for
// its own StackAddress (from the addressing metadata set via
// core.OpenStoreForStack), never read or written to otherwise. from is
// the referencing resource's own address string, stamped onto the
// returned ResolutionInput's own From field (UBI-47 session 4) -- see
// resolveValue's own doc comment for why this needed adding.
func resolveCross(inner map[string]interface{}, from string, l *core.Ledger, scope LedgerScope) (interface{}, []core.ResolutionInput, error) {
	c, err := parseCross(inner, l)
	if err != nil {
		return nil, nil, err
	}
	if err := c.inScope(scope); err != nil {
		return nil, nil, err
	}
	to, addr, attrPath := c.to, c.addr, c.attrPath

	neighbor, closeNeighbor, err := scope.OpenNeighbour(context.Background(), addr.Stack, c.ref, true)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
	}
	defer closeNeighbor()
	if !neighbor.Exists() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNeighborLedgerMissing, c.name)
	}
	head, err := neighbor.Head()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
	}
	state, found, err := neighbor.FoldState(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
	}
	if !found {
		return nil, nil, fmt.Errorf("%w: %s not recorded in neighbor ledger %s", ErrCrossStackAddressNotFound, addr, c.name)
	}
	observedHash, err := core.ObservedHash(state)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
	}
	// Not before the hash: VerifyPins has no schema to hide anything by.
	if h, ok := scope.(hidingScope); ok {
		if err := neighbor.HideSensitive(addr.Type, placesOf(h.providers, addr.Type)); err != nil {
			return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
		}
		if state, _, err = neighbor.FoldState(addr); err != nil {
			return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
		}
	}
	decoded, err := recordedAttribute(state, addr, attrPath)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve cross-stack ref %s: %w", to, err)
	}

	// ubiquex-knowledge/docs/engine/resolver.md's own precise edge case: if the neighbor's own
	// FoldState at this path is itself $computed (an accepted-but-unshipped
	// change proposal there), it propagates forward unresolved -- honest,
	// not guessed. No special handling needed here: decoded already IS
	// that marker if so, passed through exactly like any other value.
	return decoded, []core.ResolutionInput{{
		Kind:         "cross_stack_pin",
		Resource:     addr.String(),
		From:         from,
		ObservedHash: observedHash,
		PinnedHead:   head,
		LedgerDir:    c.name,
	}}, nil
}

// crossTarget is one $cross marker, parsed: what it reads (addr and
// attrPath), and the address of the ledger it reads it from: ref to open
// it, and name to record or show. They differ if the address has
// credentials (UBI-340).
type crossTarget struct {
	to       string
	stack    string // the "stack" form's name; empty for "ledger_dir"
	addr     core.Address
	attrPath string
	ref      string
	name     string
}

// parseCross validates a $cross marker's inner object and derives the
// ledger address it names, without opening anything. resolveCross and
// the WithLedgerScope pre-pass (checkCrossScope) both use it, so the
// address checked against the scope is exactly the one that is opened.
func parseCross(inner map[string]interface{}, l *core.Ledger) (*crossTarget, error) {
	ledgerDir, _ := inner["ledger_dir"].(string)
	stackName, _ := inner["stack"].(string)
	to, _ := inner["to"].(string)
	if ledgerDir != "" && stackName != "" {
		return nil, fmt.Errorf("%w: $cross takes exactly one of \"ledger_dir\" or \"stack\", not both", ErrRefNotFound)
	}
	if to == "" || (ledgerDir == "" && stackName == "") {
		return nil, fmt.Errorf("%w: $cross requires \"to\" and either \"ledger_dir\" (an explicit path) or \"stack\" (a name resolved against this stack's own base store)", ErrRefNotFound)
	}
	addrStr, attrPath, err := splitRefTarget(to)
	if err != nil {
		return nil, err
	}
	addr, ok := core.ParseAddress(addrStr)
	if !ok {
		return nil, fmt.Errorf("%w: %q is not a valid address", ErrRefNotFound, addrStr)
	}

	ref := ledgerDir
	if stackName != "" {
		if ref, err = l.StackAddress(stackName); err != nil {
			return nil, fmt.Errorf("$cross \"stack\": %q: %w", stackName, err)
		}
		if ref == "" {
			return nil, fmt.Errorf("%w: $cross \"stack\": %q has no base store to resolve against -- this stack's own [ledger] store is git-local (use \"ledger_dir\" directly instead), and no [ledger.external] entry names %q", ErrRefNotFound, stackName, stackName)
		}
	}
	name, err := core.RecordedLedgerAddress(ref)
	if err != nil {
		return nil, fmt.Errorf("$cross to %s: %w", to, err)
	}
	return &crossTarget{to: to, stack: stackName, addr: addr, attrPath: attrPath, ref: ref, name: name}, nil
}
