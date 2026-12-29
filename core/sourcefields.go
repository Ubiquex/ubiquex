package core

import (
	"fmt"
	"sort"
	"strings"
)

// sourcefields.go refuses an IntentSource carrying a field its kind does
// not use.
//
// IntentSource has general fields and fields that belong to one kind or
// another, and only a comment says which. So a cloudtrail field on a promotion
// source would be accepted in silence.
//
// # What it deliberately does not do
//
// It does not require a kind to populate its fields. A cloudtrail source
// with no event id is incomplete, not malformed, and attribution
// legitimately produces partial records. This refuses only the reverse: a
// field set by a kind that has no use for it, which is always either a
// mistake or a misunderstanding of the type.

// sourceFieldsByKind names the kind-specific fields each IntentSource
// kind may carry. A kind absent from this map may carry none of them.
//
// Kind, Ref and ContentHash are general and belong to every kind, so they
// are not listed.
var sourceFieldsByKind = map[string][]string{
	"promotion":  {"base"},
	"cloudtrail": {"event_id", "event_name", "event_time", "actor_arn", "source_ip", "session_context"},
	// GCP reuses the same fields rather than declaring parallel ones, a
	// decision core.IntentSource's own doc comment records: both backends
	// implement one interface and produce one event shape. ActorARN
	// carries a principal email there, and SessionContext is always
	// empty, which is incompleteness rather than a violation.
	"gcp_audit":               {"event_id", "event_name", "event_time", "actor_arn", "source_ip", "session_context"},
	"azure_activity_log":      {"event_id", "event_name", "event_time", "actor_arn", "source_ip", "session_context"},
	"k8s_audit":               {"event_id", "event_name", "event_time", "actor_arn", "source_ip", "session_context"},
	"cloudtrail_unattributed": {"reason", "backend"},
	"audit_unattributed":      {"reason", "backend"},
}

// setSourceFields lists the kind-specific fields this source actually
// carries, in a stable order.
func setSourceFields(s IntentSource) []string {
	var set []string
	add := func(name string, isSet bool) {
		if isSet {
			set = append(set, name)
		}
	}
	add("base", s.Base != "")
	add("event_id", s.EventID != "")
	add("event_name", s.EventName != "")
	add("event_time", s.EventTime != "")
	add("actor_arn", s.ActorARN != "")
	add("source_ip", s.SourceIP != "")
	add("session_context", len(s.SessionContext) > 0)
	add("reason", s.Reason != "")
	add("backend", s.Backend != "")
	sort.Strings(set)
	return set
}

// validateSourceFields refuses any source in p carrying a field its kind
// does not use.
func validateSourceFields(p *Proposal) error {
	check := func(where string, sources []IntentSource) error {
		for _, s := range sources {
			allowed := map[string]bool{}
			for _, f := range sourceFieldsByKind[s.Kind] {
				allowed[f] = true
			}
			var stray []string
			for _, f := range setSourceFields(s) {
				if !allowed[f] {
					stray = append(stray, f)
				}
			}
			if len(stray) > 0 {
				return fmt.Errorf("%s: source kind %q carries %s, which %s",
					where, s.Kind, strings.Join(stray, ", "), noUseFor(s.Kind))
			}
		}
		return nil
	}
	if err := check("intent.sources", p.Intent.Sources); err != nil {
		return err
	}
	for i := range p.Delta.Modifies {
		if err := check(fmt.Sprintf("delta.modifies[%d].sources", i), p.Delta.Modifies[i].Sources); err != nil {
			return err
		}
	}
	for i := range p.Delta.Destroys {
		if err := check(fmt.Sprintf("delta.destroys[%d].sources", i), p.Delta.Destroys[i].Sources); err != nil {
			return err
		}
	}
	// Creates are not checked here. Delta.Creates is []json.RawMessage
	// and its sources are opaque bytes this never decodes, deliberately:
	// decoding them to validate would be the one place in the system that
	// reads a create's node shape, and the reason they stay opaque is
	// that nothing should.
	return nil
}

// noUseFor renders the tail of the message, naming what the kind may
// carry so the reader does not have to go and look.
func noUseFor(kind string) string {
	allowed := sourceFieldsByKind[kind]
	if len(allowed) == 0 {
		return "uses no kind-specific fields at all (only kind, ref and content_hash)"
	}
	return "does not use: it carries " + strings.Join(allowed, ", ")
}
