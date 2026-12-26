package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// proposalIDPattern matches a full 64-hex-char content hash — the only
// legal shape for a proposal ID (ubiquex-knowledge/docs/engine/schema.md: "id is a content hash...
// no sequential numbering"). Anything else passed to `ubx why` is tried as
// a resource address instead.
var proposalIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newWhyCmd() *cobra.Command {
	var (
		ledgerDir  string
		stack      string
		jsonOut    bool
		dialogue   bool
		fullHashes bool
	)

	cmd := &cobra.Command{
		Use:   "why <proposal-id-or-alias> | <stack>.<type>.<name>",
		Short: "Explain an accepted proposal, or a resource's full proposal history",
		Args:  cobra.ExactArgs(1),
		// Exit code is a CI contract (UBI-20, docs/exit-codes.mdx): 0 or
		// 2 (error). Exit 1 belonged to --verify-acceptance, which
		// re-derived a pr_merge acceptance and went with that method
		// (UBI-300); `ubx verify` re-checks every acceptance that can still
		// be re-checked. SilenceUsage/Errors: same reasoning as status.go.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := LoadConfig(cmd.ErrOrStderr())
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
			}
			applyStackDefault(cmd, &stack, cfg)

			out := cmd.OutOrStdout()
			st := newStylerFull(cmd, fullHashes)

			// UBI-228: args[0] may be a human-readable alias (ubx alias
			// set) rather than a hash or an address -- tried only when it
			// matches neither existing shape, so a raw hash or a real
			// <stack>.<type>.<name> address behaves exactly as before
			// this ticket. A failed alias lookup falls through silently;
			// the existing "not a valid proposal ID or resource address"
			// error below is still the single source of truth for
			// "neither shape matched," now also naming alias as a third
			// option.
			whyArg := args[0]
			if !proposalIDPattern.MatchString(whyArg) {
				if _, ok := core.ParseAddress(whyArg); !ok {
					resolved, resolvedStack, aerr := resolveHeadOrAlias(ledgerDir, stack, whyArg)
					switch {
					case aerr == nil:
						whyArg = resolved
						if resolvedStack != "" {
							stack = resolvedStack
						}
					case errors.Is(aerr, ErrRefAmbiguous), errors.Is(aerr, ErrRefTooShort):
						// These two carry their own advice and have to
						// survive: one names the candidates, the other says
						// how many characters are missing. The generic
						// message below would throw both away and tell the
						// reader their hash was malformed when it was merely
						// short or shared.
						return &ExitCodeError{Code: 2, Err: aerr}
					}
				}
			}

			if proposalIDPattern.MatchString(whyArg) {
				// A bare proposal ID carries no stack of its own -- unlike
				// the address branch below, which derives one directly
				// from the argument -- so --stack (or its config default)
				// is what a remote store needs to know which chain to
				// open at all (ubiquex-knowledge/records/retired/architecture.md -- Addressing).
				ledger, closeLedger, err := openLedgerForStack(cmd.Context(), ledgerDir, stack, cfg)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
				}
				defer closeLedger()

				p, err := ledger.Read(whyArg)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: err}
				}
				// UBI-26/27: a drift_revert or change proposal's own "full
				// story" includes what ubx ship actually did, not just the
				// decision -- fetched for every shippable kind regardless
				// of whether it was ever shipped (an empty/nil slice
				// renders nothing, see renderApplies).
				var attempts []*core.ApplyRecord
				if p.Kind == core.KindDriftRevert || p.Kind == core.KindChange {
					attempts, err = ledger.ApplyAttempts(p.ID)
					if err != nil {
						return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
					}
				}
				var dlg *resolver.Dialogue
				if dialogue {
					dlg = loadDialogueSource(ledgerDir, p)
				}

				places, err := wrongPlaces(ledger, p.ID)
				if err != nil {
					return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
				}

				if !jsonOut {
					renderProposal(out, st, p)
					renderPinChain(out, st, cmd.Context(), ledger, p)
					renderApplies(out, st, attempts)
					renderWrongPlaces(out, st.Hash, places, "")
					if dialogue {
						renderDialogue(out, p, dlg)
					}
				}
				if jsonOut {
					if err := writeJSON(out, whyJSON{Format: jsonFormatVersion, Proposal: p, Applies: attempts, Dialogue: dlg, WrongPlace: places}); err != nil {
						return &ExitCodeError{Code: 2, Err: err}
					}
				}
				return nil
			}

			addr, ok := core.ParseAddress(whyArg)
			if !ok {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("%q is not a proposal hash or a prefix of one, a resource address (<stack>.<type>.<name>), or a known alias -- `ubx history` lists real candidates", args[0])}
			}
			// The address itself already names its own stack -- used
			// directly, regardless of --stack/config's own default, since
			// it's unambiguous by construction.
			ledger, closeLedger, err := openLedgerForStack(cmd.Context(), ledgerDir, addr.Stack, cfg)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
			}
			defer closeLedger()

			proposals, err := ledger.ProposalsForAddress(addr)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: err}
			}
			if len(proposals) == 0 {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("no proposals found for %s", addr)}
			}

			// Newest first, matching the human view's own order.
			chain := make([]*core.Proposal, len(proposals))
			for i, p := range proposals {
				chain[len(proposals)-1-i] = p
			}

			ids := make([]string, len(chain))
			for i, p := range chain {
				ids[i] = p.ID
			}
			places, err := wrongPlaces(ledger, ids...)
			if err != nil {
				return &ExitCodeError{Code: 2, Err: fmt.Errorf("why: %w", err)}
			}
			places = slices.DeleteFunc(places, func(w wrongPlaceJSON) bool { return w.Address != addr.String() })

			if jsonOut {
				payload := whyJSON{Format: jsonFormatVersion, Chain: chain, WrongPlace: places}
				if err := writeJSON(out, payload); err != nil {
					return &ExitCodeError{Code: 2, Err: err}
				}
				return nil
			}

			fmt.Fprintf(out, "%s: %d proposal(s), newest first\n", addr, len(proposals))
			for _, p := range chain {
				if err := renderProposalCompact(out, st, ledger, p); err != nil {
					return &ExitCodeError{Code: 2, Err: err}
				}
				of := slices.DeleteFunc(slices.Clone(places), func(w wrongPlaceJSON) bool { return w.Proposal != p.ID })
				renderWrongPlaces(out, st.Hash, of, "    ")
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&ledgerDir, "ledger-dir", ".", "root directory containing ledger/ and .ubx/")
	cmd.Flags().StringVar(&stack, "stack", "", "which stack's ledger to open, for a bare proposal-id argument -- required only when .ubx/config's [ledger] store is a remote store (a resource-address argument already names its own stack); unused for the default git store")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit one JSON document instead of human text; the chain view emits a JSON array under \"chain\"")
	cmd.Flags().BoolVar(&dialogue, "dialogue", false, "if this proposal's intent.sources names a captured dialogue (ubx chat), read and render the actual conversation behind it -- change proposal -> the draft it came from -> the real conversation")
	cmd.Flags().BoolVar(&fullHashes, "full-hashes", false, "render every hash in full instead of the default 12-char short form")
	return cmd
}

// whyJSON is `ubx why --json`'s payload (UBI-20 workstream 2,
// docs/exit-codes.mdx). Exactly one of Proposal (single-id form) or Chain
// (resource-address form) is set, never both -- the two `ubx why` input
// forms are genuinely different views, not one view with an optional
// extra field.
type whyJSON struct {
	Format   int                 `json:"format"`
	Proposal *core.Proposal      `json:"proposal,omitempty"`
	Chain    []*core.Proposal    `json:"chain,omitempty"`
	Applies  []*core.ApplyRecord `json:"applies,omitempty"`
	Dialogue *resolver.Dialogue  `json:"dialogue,omitempty"`
	// WrongPlace is as in verifyJSON.
	WrongPlace []wrongPlaceJSON `json:"wrong_place,omitempty"`
}

// renderProposal is the full single-proposal view, unchanged from before
// this session except that intent.sources now goes through
// renderIntentSource (see its doc comment) instead of a bare kind/ref/hash
// line — dialogue/manual_edit/issue sources render byte-identically to
// before; only cloudtrail/cloudtrail_unattributed sources look different.
func renderProposal(out io.Writer, st *styler, p *core.Proposal) {
	now := time.Now().UTC()
	fmt.Fprintln(out, readHeader(st, "Why", st.Hash(p.ID),
		string(p.Kind), string(p.Status), p.Stack))
	if p.Intent.Summary != "" {
		fmt.Fprintf(out, "\n%s\n", p.Intent.Summary)
	}

	facts := []string{deltaCounts(st, p.BlastRadius.Creates, p.BlastRadius.Modifies, p.BlastRadius.Destroys)}
	if p.Acceptance != nil {
		facts = append(facts,
			st.Approver(strings.Join(p.Acceptance.Approvers, ", "))+st.Dim(" via "+methodLabel(p.Acceptance.Method)),
			st.Dim(relativeTime(p.Acceptance.AcceptedAt, now)))
	} else {
		facts = append(facts, st.Dim("not yet accepted"))
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, readGroup(st, st.Dim("decision"), facts...))
	if note := settledNote(p); note != "" {
		fmt.Fprintf(out, "    %s\n", note)
	}
	for _, s := range p.Intent.Sources {
		renderIntentSource(out, st, s, "    ")
	}
	renderCreates(out, st, p.Delta.Creates, "    ")
	renderModifies(out, st, p.Delta.Modifies, "    ")
	renderDestroys(out, st, p.Delta.Destroys, "    ", true)
}

// renderPinChain is UBI-57 Part 2's own addition: renders the FULL,
// walked cross-stack pin chain p depends on (A pins B, which itself
// pins C, ...), via resolver.WalkPinChain -- purely informational, never
// a reason `ubx why` itself would fail or refuse anything. Silence for
// the common case (no cross-stack pin at all), matching this file's own
// existing terseness elsewhere (renderApplies).
//
// A real error walking the chain (a neighbor 2+ hops away being
// unreachable, say) is rendered as its own line rather than aborting
// the rest of `ubx why`'s otherwise-working output -- this is
// visibility, not the real blocking check (verifyPins, called from `ubx
// accept`/`ubx ship`, an entirely separate code path this never touches
// or influences).
func renderPinChain(out io.Writer, st *styler, ctx context.Context, l *core.Ledger, p *core.Proposal) {
	hops, err := resolver.WalkPinChain(ctx, p, allowAllLedgers{l})
	if err != nil {
		fmt.Fprintf(out, "pin chain: %v\n", err)
		return
	}
	if len(hops) == 0 {
		return
	}
	fmt.Fprintf(out, "pin chain (%d hop%s):\n", len(hops), plural(len(hops)))
	for i, h := range hops {
		status := st.Green("fresh")
		if h.Stale {
			status = st.Red(fmt.Sprintf("STALE (pinned %s, now %s)", st.Hash(h.PinnedHead), st.Hash(h.CurrentHead)))
		}
		fmt.Fprintf(out, "  %d. %s -> %s: %s\n", i+1, h.Resource, h.LedgerDir, status)
	}
	for _, h := range hops {
		if h.Stale {
			fmt.Fprintf(out, "  (an indirect ancestor has moved -- informational only, this never blocks %s itself; only its own direct neighbor's staleness does)\n", st.Hash(p.ID))
			break
		}
	}
}

// plural is a tiny, local pluralization helper -- "1 hop" vs "2 hops",
// no dependency worth adding for a single call site.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// renderApplies is UBI-26's own addition to `ubx why`'s single-proposal
// view: a drift_revert's full story includes what `ubx ship` actually did,
// not just the decision to revert. A nil/empty attempts (never shipped, or
// not a drift_revert at all) renders nothing -- silence, not a "no applies"
// line, matching this command's existing terseness. Every attempt is
// shown, sealed or not, oldest first (ubiquex-knowledge/docs/engine/schema.md: an unsealed attempt
// is a real, honest artifact of an interrupted run, not something to hide).
func renderApplies(out io.Writer, st *styler, attempts []*core.ApplyRecord) {
	if len(attempts) == 0 {
		return
	}
	now := time.Now().UTC()
	for _, a := range attempts {
		status := st.Dim("unsealed (interrupted or still in progress)")
		if a.Sealed() {
			shown := displayOutcome(string(a.Summary.Outcome))
			if shown == "shipped" {
				status = st.Green(shown)
			} else {
				status = st.Red(shown)
			}
		}
		fmt.Fprintln(out)
		fmt.Fprintln(out, readGroup(st, st.Dim(fmt.Sprintf("attempt %d", a.Attempt)), status))
		for _, ra := range a.Resources {
			fmt.Fprintf(out, "    %s\n", ra.Address)
			// UBI-30: a destroy's own terminal "applied"/"shipped" transition
			// means "destroyed", "already_absent" or "gone_cause_unknown" -- none of
			// which reads as a create/modify's own plain "shipped" at all,
			// so this is called out explicitly on that exact line rather
			// than leaving a reader to notice and interpret the reconcile:
			// lines below on their own.
			outcome := destroyOutcome(ra.Reconciliation)
			// A resource's pending, in_flight and shipped transitions all
			// land inside the same second on any ordinary ship, so printing
			// one line each printed the same timestamp three times and said
			// nothing. Collapsed to the path plus one relative time, unless
			// a transition carries a real detail of its own, which is the
			// only case where the individual steps say anything.
			for _, line := range collapseTransitions(st, transitionViews(ra.Transitions), outcome, now) {
				fmt.Fprintf(out, "      %s\n", line)
			}
			for _, r := range ra.Reconciliation {
				fmt.Fprintf(out, "      %s %s %s", st.Dim("reconcile:"), r.Outcome, st.Dim(relativeTime(r.At, now)))
				if r.Detail != "" {
					fmt.Fprintf(out, " %s %s", st.Dim("--"), r.Detail)
				}
				fmt.Fprintln(out)
			}
			for _, path := range slices.Sorted(maps.Keys(ra.SentAgainUnchanged)) {
				fmt.Fprintf(out, "      %s %s %s\n", st.Dim("sent again, not changed:"), path, rawOrAbsent(ra.SentAgainUnchanged[path].Reference))
			}
			for _, path := range ra.NotKnown {
				fmt.Fprintf(out, "      %s %s\n", st.Dim("not known, the provider made it and does not return it:"), path)
			}
			for _, e := range ra.Errors {
				fmt.Fprintf(out, "      %s %s\n", st.Red(fmt.Sprintf("error (%s):", e.Classification)), e.Message)
			}
		}
	}
}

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
		// `ubx blame` already flattened and was the most readable of the
		// four read commands because of it, so the receipt adopts its
		// form rather than the other way round.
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
// were both invisible in `ubx why`'s output. showState controls whether
// each attribute is printed too (the full single-proposal view) or just
// the address (the terser per-entry chain view, matching
// renderProposalCompact's own existing terseness elsewhere). The whole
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
func renderDestroys(out io.Writer, st *styler, destroys []core.DestroyEntry, indent string, showState bool) {
	// UBI-77: one blank line between consecutive destroy blocks -- the
	// identical i>0 convention renderCreates already uses (its own doc
	// comment: "one empty line separates resource blocks"). Before this,
	// nothing separated a multi-address `ubx terminate` receipt's own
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
		if !showState {
			continue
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

// destroyOutcome returns reconciliation's own last entry's Outcome if it's
// one of the values a finished destroy ends on (UBI-30, ubiquex-knowledge/docs/engine/executor.md's
// "shipping destroys" amendment: destroyed | already_absent, and
// gone_cause_unknown since UBI-350) -- "" for a
// create/modify (whose own Reconciliation outcomes, if ever recorded at
// all, are always applied/failed/inconclusive) or for a destroy resource
// with no reconciliation recorded (shouldn't happen once a destroy
// reaches ResourceApplied, core/executor's own shipDestroyNode always
// records at least one entry first, but never misrepresented as one of
// them if it somehow did).
func destroyOutcome(reconciliation []core.ReconciliationAttempt) string {
	if len(reconciliation) == 0 {
		return ""
	}
	switch last := reconciliation[len(reconciliation)-1].Outcome; last {
	case executor.OutcomeDestroyed, executor.OutcomeAlreadyAbsent, executor.OutcomeGoneCauseUnknown:
		return last
	default:
		return ""
	}
}

// settledNote says what p's approval was about, if somebody made the change
// outside ubx, so that nobody takes it for one that ubx made.
func settledNote(p *core.Proposal) string {
	_, action, _ := p.Reconciles()
	switch {
	case p.Kind == core.KindDriftAdopt:
		return "changed outside ubx; what was approved is keeping it"
	case action == core.ReconcileGone:
		return "gone outside ubx; what was approved is recording that"
	}
	return ""
}

// renderProposalCompact is why's per-entry rendering for a resource
// address's full proposal chain — terser than renderProposal (a short id,
// one summary line) since a chain view shows several entries at once, but
// still renders attribution in full (see renderIntentSource): "who/when
// changed this" is exactly what a chain view over a resource is for.
//
// Apply history is also rendered for drift_revert/change entries (UBI-29)
// -- the same condition the single-proposal-ID view already gates on --
// so a resource whose genesis is a shipped create (rather than an
// adoption) shows the full resolve -> accept -> ship story in its own
// chain view, not just the accepted decision.
func renderProposalCompact(out io.Writer, st *styler, ledger *core.Ledger, p *core.Proposal) error {
	fmt.Fprintf(out, "- %s %s (%s): %s\n", p.Kind, st.Hash(p.ID), p.Resolution.ResolvedAt, p.Intent.Summary)
	if note := settledNote(p); note != "" {
		fmt.Fprintf(out, "    %s\n", note)
	}
	for _, s := range p.Intent.Sources {
		renderIntentSource(out, st, s, "    ")
	}
	// UBI-74 Slice 6: the chain view (ubx why <address>) didn't render
	// Acceptance at all before this -- only the single-proposal view
	// (renderProposal, bare-proposal-id form) did. A resource's chain
	// needs it: without it, `ubx why <address>` on a resource whose
	// record carries a source (a pre-ADR 0008 blueprint source, say)
	// would show where the change came from but never who signed it,
	// which is the line renderIntentSource's "blueprint" case points at.
	if p.Acceptance != nil {
		fmt.Fprintf(out, "    accepted by %v via %s at %s\n", p.Acceptance.Approvers, methodLabel(p.Acceptance.Method), p.Acceptance.AcceptedAt)
	}
	renderCreates(out, st, p.Delta.Creates, "    ")
	renderModifies(out, st, p.Delta.Modifies, "    ")
	renderDestroys(out, st, p.Delta.Destroys, "    ", false)
	if p.Kind == core.KindDriftRevert || p.Kind == core.KindChange {
		attempts, err := ledger.ApplyAttempts(p.ID)
		if err != nil {
			return err
		}
		renderApplies(out, st, attempts)
	}
	return nil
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
		// "promotion" above (core/proposal.go's own doc comment). So
		// months later, "ubx why" names which head this change restored
		// directly, rather than someone having to infer it from a gap in
		// history.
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
		// carried it, which this output renders on its own line. The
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

// loadDialogueSource is `ubx why --dialogue`'s own "change proposal -> the
// draft it came from -> the actual conversation" walk (UBI-46):
// finds p's
// own dialogue-kind intent.sources entry, if any, and reads the real
// captured file it names. A proposal with no dialogue source (every
// proposal that didn't come from `ubx chat`) returns nil -- an ordinary,
// expected case, not an error; renderDialogue says so plainly rather
// than printing nothing with no explanation.
func loadDialogueSource(ledgerDir string, p *core.Proposal) *resolver.Dialogue {
	for _, s := range p.Intent.Sources {
		if s.Kind != core.SourceKindDialogue {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ledgerDir, s.Ref))
		if err != nil {
			return nil
		}
		var dlg resolver.Dialogue
		if err := json.Unmarshal(data, &dlg); err != nil {
			return nil
		}
		return &dlg
	}
	return nil
}

// renderDialogue prints the real conversation behind p, if --dialogue
// found one -- the actual turns, not just the source line's own
// kind/ref/hash (renderIntentSource's own job, unchanged, still printed
// first as part of renderProposal).
func renderDialogue(out io.Writer, p *core.Proposal, dlg *resolver.Dialogue) {
	if dlg == nil {
		fmt.Fprintln(out, "\n--dialogue: this proposal has no captured dialogue source (it wasn't drafted via `ubx chat`, or the file couldn't be read)")
		return
	}
	fmt.Fprintf(out, "\nconversation (%s / %s, started %s):\n", dlg.Adapter, dlg.Model, dlg.StartedAt)
	for i, t := range dlg.Turns {
		fmt.Fprintf(out, "  [Turn %d, %s]: %s\n", i+1, t.At, t.Text)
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

// transitionViews adapts core's own Transition records to the minimal
// shape collapseTransitions needs. OK marks a terminal state that
// actually succeeded, which is what decides whether the collapsed line
// renders green or red.
func transitionViews(ts []core.Transition) []transitionView {
	out := make([]transitionView, 0, len(ts))
	for _, t := range ts {
		out = append(out, transitionView{
			State:  string(t.State),
			At:     t.At,
			Detail: t.Detail,
			OK:     t.State == core.ResourceApplied,
		})
	}
	return out
}

// writeBlueprintDeclaration renders what ASKED for a blueprint, beneath
// the ref naming which bytes it resolved to (UBI-282).
//
// The ref alone answers the wrong half of the question. Someone running
// `ubx why` months later wants to know which tag or path produced this,
// and a content hash cannot be reversed into one. A declaration recorded
// in the ledger and never shown would be a record for a machine rather
// than for a person, which is not what this command is for.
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

// pick chooses between a singular and plural form. Named pick rather
// than plural because this file already has a plural returning a bare
// suffix, and two functions with one name differing only in arity is a
// worse read than one extra word.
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
