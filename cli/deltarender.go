package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"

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
		// same prominence the header line gets. In entries written before
		// ADR 0008 these are mostly "blueprint" sources, which a blueprint
		// call stamped; nothing in ubx produces that kind now.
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
		// not taught about it, so a change with sources (then, a
		// blueprint-produced one) showed the attributes that moved and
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
// signing it away can see what's being lost (ubiquex-knowledge/docs/engine/resolver.md's own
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
// proposal targeted. Every other kind (dialogue/manual_edit/issue) is
// unchanged from before this session.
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
	case "blueprint":
		// History only. Blueprints were removed in ADR 0008 and nothing
		// writes this kind any more (resolver.RefuseBlueprintContent
		// refuses it), but ledger entries written before then carry it
		// and are read as recorded. Ref is "<name>:sha256:<hex>", the
		// content hash of the blueprint the call expanded at the time,
		// split so the hex gets the same --full-hashes-aware styling as
		// every other hash here.
		//
		// The closing line says what such a record is and is not. The
		// resource was signed by the acceptance of the proposal that
		// carried it. The
		// blueprint itself was never a ledger entry and never signed, and
		// ubx can no longer fetch or expand it, so the hash is a record
		// of what was used rather than something ubx can check again.
		name, hash, ok := strings.Cut(s.Ref, ":")
		hash = strings.TrimPrefix(hash, "sha256:") // truncate the hex itself, not the "sha256:" label eating into the budget
		if !ok {
			fmt.Fprintf(out, "%s%s blueprint %s\n", indent, label, s.Ref)
		} else {
			fmt.Fprintf(out, "%s%s blueprint %s:sha256:%s\n", indent, label, name, st.Hash(hash))
		}
		writeBlueprintDeclaration(out, indent, s)
		writeBlueprintArgs(out, indent, s)
		fmt.Fprintf(out, "%s  (recorded by a blueprint call before blueprints were removed in ADR 0008: the change was signed by "+
			"its proposal's acceptance; the blueprint itself was never signed, and ubx can no longer fetch it to check this hash)\n", indent)
	default:
		fmt.Fprintf(out, "%s%s %s %s (content_hash=%s)\n", indent, label, s.Kind, s.Ref, s.ContentHash)
	}
}

// writeBlueprintDeclaration renders what ASKED for a blueprint, beneath
// the ref naming which bytes it resolved to (UBI-282).
//
// The ref alone answers the wrong half of the question. Someone who runs
// `ubx ship` on an old proposal wants to know which tag or path produced
// this, and a content hash cannot be reversed into one.
//
// The parsed rev and path are printed even though the verbatim
// declaration usually contains them. That redundancy is the point: it
// shows how ubx UNDERSTOOD the string, which is exactly why both forms
// are stored, and a disagreement between the two lines is worth seeing
// rather than hiding.
func writeBlueprintDeclaration(out io.Writer, indent string, s core.IntentSource) {
	switch {
	case s.Declaration != "":
		fmt.Fprintf(out, "%s  declared as %s%s\n", indent, s.Declaration, declaredParts(s))
	case s.DeclaredSource != "":
		// The call named its source inline rather than through the
		// blueprints table stack config had then, so there is no verbatim
		// declaration to quote. Said differently rather than dressed up
		// as one.
		fmt.Fprintf(out, "%s  called directly: %s%s\n", indent, s.DeclaredSource, declaredParts(s))
	default:
		// Every proposal resolved before UBI-282. Named rather than left
		// blank: "nothing recorded this" and "this had no declaration"
		// are different answers, and silence reads as the second.
		fmt.Fprintf(out, "%s  (no declaration recorded -- resolved before ubx recorded one)\n", indent)
	}
}

// declaredParts renders the derived rev/path clause, empty when the
// source form has neither -- an oci:// reference embeds its own tag, and
// a local path has nothing to embed.
//
// Suppressed per part when the verbatim declaration already says it
// literally. Printing "git+https://x/y.git#ref=v2.1.0&path=ci at v2.1.0,
// path ci" spends a line repeating the line above it, and a reader
// reasonably takes that for a bug rather than for corroboration.
//
// The point of storing both forms survives the trim: the clause still
// appears wherever the parse is NOT evident from the string, which is
// exactly where a reader cannot check it themselves and where a future
// change to the URL parsing would show up.
func declaredParts(s core.IntentSource) string {
	var b strings.Builder
	if s.DeclaredRev != "" && !strings.Contains(s.Declaration, s.DeclaredRev) {
		fmt.Fprintf(&b, " at %s", s.DeclaredRev)
	}
	if s.DeclaredPath != "" && s.DeclaredPath != "." && !strings.Contains(s.Declaration, s.DeclaredPath) {
		fmt.Fprintf(&b, ", path %s", s.DeclaredPath)
	}
	// A leading ", path ..." with no "at ..." before it reads as a
	// fragment; make it a clause of its own.
	return strings.TrimPrefix(b.String(), ",")
}

// writeBlueprintArgs renders what a blueprint call was made with
// (UBI-287), beneath the declaration naming what was called.
//
// The ref says which bytes, the declaration says what asked for them,
// and this says what they were given. The third is the one that changes
// most often and the one a reader is most likely to be chasing: the same
// blueprint at the same version with a different argument produces a
// different result, and until UBI-287 the ledger recorded the result and
// discarded the input that produced it.
//
// # Withheld is not absent, and the rendering says which
//
// An argument whose parameter is declared sensitive has its value
// recorded nowhere, deliberately: a ledger entry cannot be edited, so a
// credential written there is written forever. But the FACT that the
// argument was given survives, and a reader needs those two apart.
//
// "This call passed nothing for api_token" and "this call passed
// something for api_token that ubx will not repeat" are different
// answers to the same question, and collapsing them would make a
// credential's absence look like a parameter nobody set.
func writeBlueprintArgs(out io.Writer, indent string, s core.IntentSource) {
	if len(s.DeclaredArgs) > 0 {
		names := make([]string, 0, len(s.DeclaredArgs))
		for k := range s.DeclaredArgs {
			names = append(names, k)
		}
		// Sorted: the stored map has no order of its own, and a listing
		// that reshuffled between runs would read as change.
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, n := range names {
			parts = append(parts, fmt.Sprintf("%s = %q", n, s.DeclaredArgs[n]))
		}
		fmt.Fprintf(out, "%s  called with %s\n", indent, strings.Join(parts, ", "))
	}
	if len(s.WithheldArgs) == 0 {
		return
	}
	// Named individually rather than counted. "1 argument withheld" tells
	// a reader that something is missing without telling them what, which
	// is the position this whole arc exists to get people out of.
	fmt.Fprintf(out, "%s  %s %s declared sensitive, so %s value%s recorded\n",
		indent, strings.Join(s.WithheldArgs, " and "),
		pick(len(s.WithheldArgs), "was", "were"),
		pick(len(s.WithheldArgs), "its", "their"),
		pick(len(s.WithheldArgs), " was never", "s were never"))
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
		return "no audit log was read: the config does not say where it is"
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

// pick chooses between a singular and plural form.
//
// The singular case is the common one here, and "1 argument were
// withheld" would put a reader's attention on the tool rather than on
// their own infrastructure.
func pick(n int, singular, pluralForm string) string {
	if n == 1 {
		return singular
	}
	return pluralForm
}
