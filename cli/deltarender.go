package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"

	"github.com/ubiquex/ubiquex/core"
)

// How the terminal shows what a proposal does and where it came from: what
// plan, promote, accept and ship print of a delta and of its sources, and the
// words that scan and accept have for a change that nobody can be named for.

// renderCreates prints each Delta.Creates entry -- rendered for the
// first time ever this session (ubiquex-knowledge/records/retired/cli-output-spec.md's plan mockup:
// creates get their own "+ type.name    create" block, same as modifies/
// destroys already had): before this, a create was only ever counted
// (delta/blast-radius numbers), never itemized, the one asymmetry left
// once modifies/destroys both got their own content-visible rendering
// (UBI-27/UBI-30). Decodes the same permissive {stack,type,name,config}
// shape core.createNodeAddress uses internally (unexported there, so
// re-decoded locally rather than reaching into core) -- a node this
// can't make sense of is skipped, never a panic or a blank line, mirroring
// every other renderer's own "make the content visible" but never fail
// posture here.
func renderCreates(out io.Writer, st *styler, creates []json.RawMessage, indent string) {
	for i, raw := range creates {
		var node struct {
			Type    string                     `json:"type"`
			Name    string                     `json:"name"`
			Config  map[string]json.RawMessage `json:"config"`
			Sources []core.IntentSource        `json:"sources"`
		}
		if err := json.Unmarshal(raw, &node); err != nil || node.Type == "" || node.Name == "" {
			continue
		}
		// ubiquex-knowledge/records/retired/cli-output-spec.md §v2 (UBI-63): "+ <type>.<name> create"
		// renders green AND bold (GreenBold, not a plain Green "+" the way
		// this looked before); one empty line separates resource blocks.
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "%s%s\n", indent, st.GreenBold(fmt.Sprintf("+ %s.%s create", node.Type, node.Name)))
		// UBI-74 Slice 6: a resource's own per-resource sources render
		// right under the create header, before its attributes, with the
		// same prominence the header line gets.
		for _, s := range node.Sources {
			renderIntentSource(out, st, s, indent+"  ")
		}
		attrIndent := indent + "    "
		// Flattened, one leaf per line, in the ratified palette: name
		// yellow, value red. This used to open a JSON block for any
		// object-valued attribute, so three tags cost six lines and the
		// reader tracked indentation to know which key they were under.
		//
		// A resolved $computed marker still renders as the friendly
		// $ref:<address> notation, which formatConfigValueV2 owns and
		// this defers to for any value it recognises.
		for _, k := range sortedRawKeys(node.Config) {
			renderConfigAttr(out, st, attrIndent, k, node.Config[k])
		}
	}
}

// renderModifies prints each Delta.Modifies entry as ONE header line --
// "~ <address> change", yellow AND bold (YellowBold, the same general
// "+/~/- <address> <op>" header rule renderCreates' GreenBold and
// renderDestroys' RedBold already apply, UBI-88) -- with its changed
// attributes (current -> new; drift_adopt's before/after convention, or
// drift_revert's own reversed one -- Kind already prints verbatim above,
// so this needs no kind-specific branching) indented beneath it, one
// shared indent level subordinate to the header, matching renderCreates'
// own attrIndent. Before this, a modify rendered as a flat "~ change:
// <address>: <path>: <before> -> <after>" line per changed attribute,
// with no header/body structure at all -- the one asymmetry left once
// create/destroy both got their own header+body shape (UBI-27/30/78). A
// $redacted value (UBI-23) renders "(redacted)" via rawOrAbsent, the same
// rule revert-plan's own printPlan uses -- so a proposal involving a
// sensitive attribute change is visibly a change without ever surfacing
// the salted hash next to a human-readable attribute name. One empty line
// separates consecutive modify blocks, the same i>0 convention
// renderCreates/renderDestroys already use.
func renderModifies(out io.Writer, st *styler, modifies []core.Modification, indent string) {
	for i, m := range modifies {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "%s%s\n", indent, st.YellowBold(fmt.Sprintf("~ %s change", m.Target)))
		// Under the header, before the attributes, exactly where
		// renderCreates already puts them. Until UBI-281 a modify had no
		// sources to render, and when the field arrived this renderer was
		// not taught about it, so a change with sources showed the attributes that moved and
		// nothing about what moved them.
		//
		// The asymmetry was invisible from the code: the two renderers sit
		// next to each other, one loops over sources and the other does
		// not, and only a reader comparing them would notice. It took
		// someone walking a real stack and seeing a create explain itself
		// while the very next modify said nothing.
		for _, s := range m.Sources {
			renderIntentSource(out, st, s, indent+"  ")
		}
		attrIndent := indent + "    "
		for _, path := range sortedAttributePaths(m.Before, m.After) {
			before := rawOrAbsent(m.Before[path])
			if was, ok := m.BeforeSecrets[path]; ok {
				before += " " + rawOrAbsent(was)
			}
			// The whole list is one line, in which one change is hard to find.
			changed, gone := core.InList(m, path)
			for _, in := range []struct {
				head  string
				lines []string
			}{{"what changes in ", changed}, {"taken out of ", gone}} {
				if len(in.lines) > 0 {
					_, _ = fmt.Fprintf(out, "%s%s%s:\n", attrIndent, in.head, path)
				}
				for _, line := range in.lines {
					_, _ = fmt.Fprintln(out, attrIndent+"  "+line)
				}
			}
			fmt.Fprintln(out, attrIndent+st.AttrChange(path, before, rawOrAbsent(m.After[path])))
		}
		if len(m.UnchangedSecrets) > 0 {
			fmt.Fprintln(out, attrIndent+core.MaySendAgain)
		}
		for _, path := range slices.Sorted(maps.Keys(m.UnchangedSecrets)) {
			fmt.Fprintln(out, attrIndent+"  "+path+" "+rawOrAbsent(m.UnchangedSecrets[path]))
		}
	}
}

// renderDestroys prints each Delta.Destroys entry (UBI-30, ubiquex-knowledge/docs/engine/resolver.md's
// "Amendment: destroys") -- the resolve-time content of what's being
// removed, the same "make the content visible, not just the decision"
// role renderModifies already plays for delta.modifies. Before this,
// nothing rendered delta.destroys at all: a destroy proposal's own
// address, and the full state it carries inline specifically so a human
// approving it can see what's being lost (ubiquex-knowledge/docs/engine/resolver.md's own
// reasoning for why it's the whole state, not just changed attributes),
// were both invisible. The whole
// "- <address> destroy" header renders red AND bold (st.RedBold, UBI-61
// comment thread's "general +/-/~ header rule") --
// ubiquex-knowledge/records/retired/cli-output-spec.md: red = destroys, "red-led" full-state block -- matching
// renderCreates' own whole-line GreenBold treatment, not just the
// leading "-" glyph colored on its own as this used to render. UBI-88:
// address-then-op word order, matching the "<symbol> <address> <op>"
// shape create's "+ <type>.<name> create" and modify's "~ <address>
// change" both use -- this was the one op-renderer left as the
// "<symbol> <op>: <address>" pre-existing odd one out (the op word
// itself stays "destroy" here, unchanged; the vocabulary sweep's
// change(s)/terminate(s) rename is scoped to the delta line and the
// three other flagged surfaces, not this header).
func renderDestroys(out io.Writer, st *styler, destroys []core.DestroyEntry, indent string) {
	// UBI-77: one blank line between consecutive destroy blocks -- the
	// identical i>0 convention renderCreates already uses (its own doc
	// comment: "one empty line separates resource blocks"). Before this,
	// nothing separated the receipt of several destroys' own
	// destroy entries at all: the first block's own leading blank comes
	// from the section header above it, the last block's own trailing
	// blank comes from renderPlanReceipt's post-delta spacer below it, but
	// every block in between had neither -- confirmed empirically (a
	// throwaway 2-address repro) to run straight into the next block's
	// own "- <address> destroy" header with zero separation.
	for i, d := range destroys {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "%s%s\n", indent, st.RedBold(fmt.Sprintf("- %s destroy", d.Address)))
		if d.StateMissing != "" {
			fmt.Fprintf(out, "%s    %s\n", indent, core.DestroyWithoutState(d.StateMissing))
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(d.State, &state); err != nil {
			continue
		}
		keys := make([]string, 0, len(state))
		for k := range state {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// UBI-88: 4-space extra indent, matching renderCreates/
		// renderModifies' own attrIndent -- every attribute/diff line under
		// a "+/~/- <address> <op>" header shares ONE indent level now,
		// visually subordinate to its header (this used to be only 2
		// spaces here, the one op-renderer left inconsistent with the
		// other two).
		attrIndent := indent + "    "
		for _, k := range keys {
			// The identical treatment renderCreates gives a create's own
			// config: flattened leaves, and a JSON-valued string still a
			// formatted block. UBI-78 fixed this renderer's own escaped
			// single-line-string bug by routing it through
			// formatConfigValueV2; renderConfigAttr now owns both halves,
			// so a destroy's full-state block and a create's config cannot
			// diverge again.
			renderConfigAttr(out, st, attrIndent, k, state[k])
		}
	}
}

// renderIntentSource prints one intent.sources entry. cloudtrail sources
// render the human story inline — actor, what they did, when, from where —
// with the event id/content_hash demoted to an indented detail line; that
// story, not the event id, is what "who changed this" is actually asking
// for. cloudtrail_unattributed sources render their reason in words rather
// than a bare enum value. "promotion" sources (UBI-55) render the exact
// human story ubiquex-knowledge/records/retired/architecture.md's own "Environments & promotion"
// names literally ("promoted from staging/8f3c…") — see ubiquex-knowledge/docs/engine/schema.md's
// "Amendment: promotion evidence" for the field shape. "restore" sources
// (UBI-227) render just as directly ("restored ledger head 8f3c...") --
// the same provenance-not-equality posture "promotion" already
// established, applied to naming which earlier head a restore
// proposal targeted. Every other kind is
// what the author of the change wrote.
func renderIntentSource(out io.Writer, st *styler, s core.IntentSource, indent string) {
	label := st.Purple("source:")
	switch s.Kind {
	case "cloudtrail", "gcp_audit", "azure_activity_log", "k8s_audit":
		fmt.Fprintf(out, "%s%s %s -- %s %s at %s", indent, label, s.Kind, s.ActorARN, s.EventName, s.EventTime)
		if s.SourceIP != "" {
			fmt.Fprintf(out, " from %s", s.SourceIP)
		}
		fmt.Fprintln(out)
		fmt.Fprintf(out, "%s  event %s (content_hash=%s)\n", indent, s.EventID, s.ContentHash)
	case "cloudtrail_unattributed":
		fmt.Fprintf(out, "%s%s cloudtrail_unattributed -- %s\n", indent, label, unattributedReason(s.Reason, ""))
	case "audit_unattributed":
		which := ""
		if s.Backend != "" {
			which = " (" + s.Backend + ")"
		}
		fmt.Fprintf(out, "%s%s who made this is not known -- %s%s\n", indent, label, unattributedReason(s.Reason, s.Backend), which)
	case "promotion":
		fmt.Fprintf(out, "%s%s promoted from %s/%s\n", indent, label, s.Base, st.Hash(s.Ref))
	case "restore":
		// UBI-227: Ref is the target head this proposal restored -- a
		// provenance claim, never an equality claim, exactly like
		// "promotion" above (core/proposal.go's own doc comment).
		fmt.Fprintf(out, "%s%s restored ledger head %s\n", indent, label, st.Hash(s.Ref))
	default:
		fmt.Fprintf(out, "%s%s %s %s (content_hash=%s)\n", indent, label, s.Kind, s.Ref, s.ContentHash)
	}
}

// unattributedReason renders IntentSource.Reason (ubiquex-knowledge/docs/engine/schema.md's
// CloudTrail attribution amendment) in words rather than a bare enum value.
// Falls back to the raw reason string for anything unrecognized (a future
// reason added to the schema shouldn't render as nothing). backend is the log
// that was asked, if that is another one than CloudTrail.
func unattributedReason(reason, backend string) string {
	log := "CloudTrail"
	if backend != "" {
		log = "the audit log"
	}
	switch reason {
	case core.ReasonNotRead:
		return "the audit log could not be read"
	case core.ReasonNoAuditLog:
		return "ubx has no audit log to read for this provider"
	case core.ReasonNotConfigured:
		return "no audit log was read: the stack does not say where it is"
	case core.ReasonNoMatchingEvent:
		return "no matching " + log + " event found in the correlation window"
	case core.ReasonDeliveryWindow:
		return "too recent for " + log + " to have delivered a matching event yet"
	case core.ReasonNotLogged:
		return log + " visibility unavailable (denied access or not logged)"
	default:
		return reason
	}
}
