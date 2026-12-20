// outputs.go is UBI-128's own run-time half: resolving a blueprint call's
// own declared outputs: into real addresses, and rewriting every
// PROVISIONAL output $ref a calling medium (the diagram medium, so far)
// may have emitted into a real one. See ubxfile.go's own Output type and
// docs/blueprint.md's "outputs:" section for the full design.
package blueprint

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ubiquex/ubiquex/core/resolver"
)

// blueprintOutputRefPrefix is resolver.BlueprintOutputRefPrefix (core/
// resolver/resolver.go has the full account of the marker's own shape
// and why it's exported from there rather than owned privately here) --
// aliased locally so every reference below stays as short as before that
// move.
const blueprintOutputRefPrefix = resolver.BlueprintOutputRefPrefix

// resolveCallOutputs builds outputKey -> real resolved "<stack>.<type>.
// <name>.<attr>[.<nested>...]" address for ONE call's own declared
// outputs (ubxfile.Outputs), matched by SLUG against the resources this
// SAME call just produced (real types/names, fresh from actually
// invoking the blueprint -- Ubxfile parsing alone has no type
// information at all, see Output's own doc comment). Returns an empty,
// non-nil map (never an error) when the blueprint declares no outputs --
// the overwhelming common case, completely unaffected.
func resolveCallOutputs(callingStack string, desc *Description, resources []resolver.ResourceIntent, reported map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(desc.Outputs))
	if len(desc.Outputs) == 0 {
		return out, nil
	}

	// A schema-described blueprint resolves its outputs differently, and
	// has to, because the two models know different things.
	//
	// An Ubxfile declared each output as a "<resource-slug>.<attribute>"
	// target, which is exactly the pair needed to build an address
	// without running anything. A blueprint that is code returns a
	// Computed instead, and which attribute of which resource that
	// points at can depend on the blueprint's own branching, so nothing
	// outside the evaluation can derive it. The runtime reports it
	// instead: the synthesized caller passes each returned output to
	// BlueprintOutputs, and the evaluated document carries the resolved
	// addresses (UBI-261, ubiquex-knowledge/docs/engine/schema.md's own "Amendment: blueprint
	// output addresses").
	//
	// The address arrives already fully qualified, since the blueprint
	// evaluated inside the calling stack, so there is nothing to
	// re-qualify here.
	// An output the blueprint did not set on THIS call is recorded as
	// absent rather than refused (UBI-258).
	//
	// This softens a rule UBI-261 shipped, deliberately. That rule
	// refused any declared output with no reported address, and it was
	// written when the only way that could happen was a blueprint
	// forgetting to set one. A blueprint that is CODE has a second,
	// legitimate way: an output produced by a resource it only creates
	// on some branch.
	//
	//	if cfg.WithDeadLetterQueue != nil && *cfg.WithDeadLetterQueue {
	//	    dlq := sdk.Resource(...)
	//	    out.DeadLetterARN = dlq.Field("arn")
	//	}
	//
	// Called without that flag, DeadLetterARN is genuinely nil and the
	// blueprint is correct. The old rule failed the whole call, which
	// made a conditional resource with an output impossible, and that
	// is precisely the dead-letter queue UBI-258 records as designed
	// then dropped.
	//
	// The protection it existed for is kept by moving it: an absent
	// output is recorded as absent, and REFERENCING one fails, at the
	// reference, naming the call and the output
	// (rewriteOutputRefsInValue). Nothing silently gets nothing. A
	// blueprint that genuinely forgot to set an output still fails, at
	// the first place that depends on it, which is also where the
	// person reading the error can see what they expected to be there.
	if desc.Schema != nil {
		for _, o := range desc.Outputs {
			// The zero value is the sentinel: reported[] yields "" for a
			// name the evaluation never reported.
			out[o.Name] = reported[o.Name]
		}
		return out, nil
	}

	byName := map[string]resolver.ResourceIntent{}
	ambiguous := map[string]bool{}
	for _, ri := range resources {
		if _, ok := byName[ri.Name]; ok {
			ambiguous[ri.Name] = true
		}
		byName[ri.Name] = ri
	}

	for _, o := range desc.Outputs {
		slug, attr, ok := strings.Cut(o.Target, ".")
		if !ok {
			return nil, fmt.Errorf("output %q: target %q must be \"<resource-slug>.<attribute>\"", o.Name, o.Target)
		}
		if ambiguous[slug] {
			return nil, fmt.Errorf("output %q: resource slug %q is ambiguous -- more than one resource this call produced shares that name", o.Name, slug)
		}
		ri, found := byName[slug]
		if !found {
			return nil, fmt.Errorf("output %q: no resource with slug %q was produced by this call", o.Name, slug)
		}
		out[o.Name] = fmt.Sprintf("%s.%s.%s.%s", callingStack, ri.Type, ri.Name, attr)
	}
	return out, nil
}

// rewriteBlueprintOutputRefs walks every resource's own Config
// (recursively) looking for a PROVISIONAL $ref (blueprintOutputRefPrefix)
// and replaces it with the real resolved address from outputAddr
// (aggregated across every call in this document, keyed "<CallName>:
// <outputKey>" -- ExpandCalls' own doc comment). Runs ONCE, after every
// BlueprintCalls entry has already been expanded into real resources --
// a placeholder can legitimately be embedded in ANY resource's own
// config, not only ones the SAME call produced (an ordinary
// hand-authored resource referencing a blueprint's own output is exactly
// the point). A placeholder that doesn't resolve against outputAddr is a
// hard, named error -- never silently left as an unresolved marker or
// dropped.
//
// Deliberately does NOT walk into a JSON-embedded ref one level down
// inside a string value (gogen.go's own renderEmbeddedRefString/
// embeddedRefPattern handle that for an ordinary $ref) -- a real,
// narrower scope than ordinary $ref resolution, named here rather than
// silently assumed to work: an output reference nested inside a
// stringified JSON policy document, say, isn't supported yet.
func rewriteBlueprintOutputRefs(intent *resolver.IntentFile, outputAddr map[string]string) error {
	if len(outputAddr) == 0 {
		return nil
	}
	for i := range intent.Resources {
		var v any
		if err := json.Unmarshal(intent.Resources[i].Config, &v); err != nil {
			return fmt.Errorf("resource %s.%s: decode config: %w", intent.Resources[i].Type, intent.Resources[i].Name, err)
		}
		rewritten, changed, err := rewriteOutputRefsInValue(v, outputAddr)
		if err != nil {
			return fmt.Errorf("resource %s.%s: %w", intent.Resources[i].Type, intent.Resources[i].Name, err)
		}
		if !changed {
			continue
		}
		raw, err := json.Marshal(rewritten)
		if err != nil {
			return fmt.Errorf("resource %s.%s: %w", intent.Resources[i].Type, intent.Resources[i].Name, err)
		}
		intent.Resources[i].Config = raw
	}
	return nil
}

func rewriteOutputRefsInValue(v any, outputAddr map[string]string) (any, bool, error) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 1 {
			if refObj, ok := t["$ref"]; ok {
				if refMap, ok := refObj.(map[string]any); ok && len(refMap) == 1 {
					if to, ok := refMap["to"].(string); ok && strings.HasPrefix(to, blueprintOutputRefPrefix) {
						key := strings.TrimPrefix(to, blueprintOutputRefPrefix)
						real, found := outputAddr[key]
						if !found {
							return nil, false, fmt.Errorf("output reference %q: no such blueprint call/output declared in this document", to)
						}
						if real == "" {
							// Declared, but the blueprint did not set it
							// on this call (UBI-258). Distinguished from
							// "no such output" above on purpose: the two
							// send a reader to completely different
							// places, and conflating them is what made
							// the earlier version of this check unhelpful.
							return nil, false, fmt.Errorf("output reference %q: that blueprint declares this output but did not set it on this call -- an output produced by a resource the blueprint creates only on some branch is absent when that branch did not run, so either pass whatever argument makes it exist or stop referencing it", to)
						}
						return map[string]any{"$ref": map[string]any{"to": real}}, true, nil
					}
				}
			}
		}
		changedAny := false
		out := make(map[string]any, len(t))
		for k, vv := range t {
			rv, changed, err := rewriteOutputRefsInValue(vv, outputAddr)
			if err != nil {
				return nil, false, err
			}
			out[k] = rv
			changedAny = changedAny || changed
		}
		return out, changedAny, nil
	case []any:
		changedAny := false
		out := make([]any, len(t))
		for i, vv := range t {
			rv, changed, err := rewriteOutputRefsInValue(vv, outputAddr)
			if err != nil {
				return nil, false, err
			}
			out[i] = rv
			changedAny = changedAny || changed
		}
		return out, changedAny, nil
	default:
		return v, false, nil
	}
}
