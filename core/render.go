package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// RendererVersion is the first line of every RenderProposal output. A
// reader holding stored rendered bytes learns which renderer produced them
// from the bytes themselves, without trusting whatever record points at
// them. Any change to RenderProposal's output, however small, changes this
// line: two renders carrying the same version line must have come from the
// same rules.
//
// The rules a version line names stay here for as long as the ledger can
// hold bytes they made: VerifyLoopbackAcceptance re-renders a recorded
// approval by the rules its own bytes name, so an approval does not stop
// checking out because the page was improved after it.
const RendererVersion = rendererV15

const (
	rendererV1 = "ubx-render proposal/v1"
	// rendererV2 says under a destroy that no other stack was checked for
	// anything that depends on it, and says that no cost was worked out
	// where v1 showed the placeholder 0 (UBI-349).
	rendererV2 = "ubx-render proposal/v2"
	// rendererV3 says under a create that an earlier create of the address
	// may have gone through, and which proposal it was (UBI-353).
	rendererV3 = "ubx-render proposal/v3"
	// rendererV4 names the declared secrets a change sets something from,
	// and says what approving a name means. Under a modify it says which
	// one an attribute was set from before (UBI-351).
	rendererV4 = "ubx-render proposal/v4"
	// rendererV5 says under a modify which secrets may be sent again although
	// it does not change what they are for, and why (UBI-355).
	rendererV5 = "ubx-render proposal/v5"
	// rendererV6 writes the paths of a modify as those of a create: a key
	// that is not plain is quoted on its own, and not the whole path (UBI-357).
	rendererV6 = "ubx-render proposal/v6"
	// rendererV7 says of a restore which proposal it takes the stack back to,
	// when that one took effect, and what is not put back (UBI-317).
	rendererV7 = "ubx-render proposal/v7"
	// rendererV8 shows a plan that keeps or undoes somebody's change with a
	// line for each attribute and which side wins, and one that records a
	// resource as gone as that. What ubx found out about who made the change
	// is not in the author's account any more (UBI-352).
	rendererV8 = "ubx-render proposal/v8"
	// rendererV9 says of a plan that records a resource as gone what its
	// blast radius counts, and what it tells an older ubx (UBI-359).
	rendererV9 = "ubx-render proposal/v9"
	// rendererV10 says of a restore which old values of other resources it
	// sends or leaves, and why a create waits for a destroy (UBI-358).
	rendererV10 = "ubx-render proposal/v10"
	// rendererV11 says next to a value which other resource it was taken from
	// (UBI-361).
	rendererV11 = "ubx-render proposal/v11"
	// rendererV12 says of a resource that it depends on one that is there
	// already (UBI-362).
	rendererV12 = "ubx-render proposal/v12"
	// rendererV13 shows a change of the stack's settings, and says of a restore
	// that it doesn't put them back (UBI-382).
	rendererV13 = "ubx-render proposal/v13"
	// rendererV14 says that the stack's settings name its secrets, and don't
	// say where an audit log is, and not that a config does (UBI-390).
	rendererV14 = "ubx-render proposal/v14"
	// rendererV15 says of a provider that ubx does not know its publisher, and
	// which known one the name looks like (UBI-383).
	rendererV15 = "ubx-render proposal/v15"
)

func knownRenderer(version string) bool {
	switch version {
	case rendererV1, rendererV2, rendererV3, rendererV4, rendererV5, rendererV6, rendererV7, rendererV8, rendererV9, rendererV10, rendererV11, rendererV12, rendererV13, rendererV14, rendererV15:
		return true
	}
	return false
}

// RenderProposal renders a proposal for a human deciding whether to accept
// it (UBI-296). Once an acceptance records the hash of these bytes
// (UBI-294), the renderer is part of the trust chain, so the output is a
// pure function of the proposal's hashed content:
//
//   - It renders exactly what Hash covers (canonicalProposalBytes: the
//     proposal minus id, acceptance and status), decoded from canonical
//     JSON, so object keys arrive sorted and delta elements arrive in
//     canonical (stack, type, name) order. No map iteration order, clock or
//     environment reaches the output.
//   - It renders every value the proposal holds. Nothing is summarised,
//     truncated or redacted. Secrets are references by construction
//     (ubiquex-knowledge/docs/engine/schema.md, value encoding), so a $secret marker renders as the
//     reference it is. A render showing less than the ledger stores would
//     have a human approving a summary while the record holds the real
//     thing. A plan that keeps or undoes somebody's change is the one
//     exception (UBI-352): of a sensitive value in it the page says that it
//     changed, and leaves out the fingerprint, which tells nobody anything. Fields this renderer has no layout for still render, in the
//     last section, so a field added to the proposal later can never be
//     silently missing from what an approver saw. The one value not
//     shown as it is stored is the cost of a change nothing priced: that
//     is stored as 0, and reads "not worked out".
//   - The change itself comes first and reads on its own. The author's
//     account (intent) comes after it, labelled as the author's and
//     unchecked, because the author writes it and can write anything there.
//   - Every value is JSON-quoted and non-printable runes are escaped, so a
//     value containing a newline, or a bidirectional-override character,
//     cannot forge a line or a section of the render.
//
// The proposal's own hash is part of the output, so the render names the
// exact proposal it is a view of.
//
// The result runs through DoubleRun: two runs that disagree byte for byte
// are a hard failure, never a render.
func RenderProposal(p *Proposal) ([]byte, error) { return renderProposalAs(p, RendererVersion) }

func renderProposalAs(p *Proposal, version string) ([]byte, error) {
	if p == nil {
		return nil, errors.New("render: nil proposal")
	}
	hash, err := Hash(p)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	out, err := DoubleRun(func() ([]byte, error) {
		return renderProposalOnce(p, hash, version)
	})
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	return out, nil
}

func renderProposalOnce(p *Proposal, hash, version string) ([]byte, error) {
	canon, err := canonicalProposalBytes(p)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(canon))
	dec.UseNumber()
	var doc map[string]interface{}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode canonical proposal: %w", err)
	}

	var r renderBuf
	r.line(version)
	r.blank()

	r.line("proposal        " + hash)
	r.line("stack           " + renderHeaderValue(takeKey(doc, "stack")))
	kind := takeKey(doc, "kind")
	r.line("kind            " + renderHeaderValue(kind))
	keeps := saysReconciles(version) && kind == string(KindDriftAdopt)
	undoes := saysReconciles(version) && kind == string(KindDriftRevert)
	parent, hasParent := doc["parent"]
	delete(doc, "parent")
	if s, ok := parent.(string); hasParent && ok && s == "" {
		r.line("parent          (none: the first proposal on this stack)")
	} else {
		r.line("parent          " + renderHeaderValue(parent))
	}
	schema := takeKey(doc, "schema_version")
	r.line("schema_version  " + renderHeaderValue(schema))
	attrPath := renderAttrPath
	if hasOneReading(version, schema) {
		attrPath = renderKeys
	}
	r.blank()

	var creates, modifies, destroys []interface{}
	if delta, ok := doc["delta"].(map[string]interface{}); ok {
		creates, _ = takeArray(delta, "creates")
		modifies, _ = takeArray(delta, "modifies")
		destroys, _ = takeArray(delta, "destroys")
		if len(delta) == 0 {
			delete(doc, "delta")
		}
	}
	var gone map[string]bool
	if saysReconciles(version) {
		gone = goneTargets(doc)
	}
	settings, err := takeSettings(p, doc, version)
	if err != nil {
		return nil, err
	}
	switch {
	case settings != nil && len(creates)+len(modifies)+len(destroys) == 0:
		settings.renderHead(&r, p.Stack)
	case keeps && len(creates)+len(destroys) == 0:
		r.line(fmt.Sprintf("This changes no infrastructure. It records what is there now for %d resource(s) that somebody changed outside ubx.", len(modifies)))
	case len(gone) > 0 && len(gone) == len(destroys) && len(creates)+len(modifies) == 0:
		r.line(fmt.Sprintf("This changes no infrastructure. It records that %d resource(s) are gone.", len(gone)))
	default:
		r.line(fmt.Sprintf("This change creates %d, modifies %d and destroys %d resource(s).",
			len(creates), len(modifies), len(destroys)))
	}
	restores := saysRestores(version) && renderRestore(&r, doc, version, creates, destroys)
	if namesSecrets(version) {
		if names := secretsSet(creates, modifies); len(names) > 0 {
			r.blank()
			which := "which the stack's settings name as secrets"
			if !saysSettingsAlone(version) {
				which = "which the stack's config declares as secrets"
			}
			r.line("It sets something from " + strings.Join(names, ", ") + ", " + which + ".")
			r.line(namesNotValues)
			if restores || undoes {
				r.line(valueOfNow)
			}
		}
	}

	var from map[string]map[string]string
	if saysOldValues(version) && version != rendererV10 {
		from = sourcesOfValues(doc)
	}
	var on map[string][]string
	if from != nil && version != rendererV11 {
		on = inputsFrom(doc, inputKindDependsOn)
	}
	if len(creates) > 0 {
		var earlier map[string][]string
		if version != rendererV1 && version != rendererV2 {
			earlier = earlierCreates(doc)
		}
		r.blank()
		r.line(fmt.Sprintf("== CREATE (%d) ==", len(creates)))
		for _, el := range creates {
			r.blank()
			renderCreate(&r, el, earlier, on, from)
		}
	}
	if len(modifies) > 0 {
		r.blank()
		title := "MODIFY"
		if keeps {
			title = "KEEP WHAT IS THERE"
		} else if undoes {
			title = "UNDO"
		}
		r.line(fmt.Sprintf("== %s (%d) ==", title, len(modifies)))
		for _, el := range modifies {
			r.blank()
			if keeps || undoes {
				renderSettled(&r, doc, el, undoes, attrPath)
			} else {
				renderModify(&r, el, version, attrPath, on, from)
			}
		}
	}
	if len(destroys) > 0 {
		checked := checkedForDependents(doc)
		r.blank()
		title := "DESTROY"
		if len(gone) > 0 && len(gone) == len(destroys) {
			title = "RECORD AS GONE"
		}
		r.line(fmt.Sprintf("== %s (%d) ==", title, len(destroys)))
		for _, el := range destroys {
			r.blank()
			at := destroyAddress(el)
			if gone[at] {
				renderGone(&r, el, !checked[at], version)
			} else {
				renderDestroy(&r, el, version != rendererV1 && !checked[at])
			}
		}
	}
	if settings != nil {
		settings.render(&r)
	}
	if keeps {
		renderWhoChangedIt(&r, doc, version)
	}

	if intent, ok := doc["intent"]; ok {
		delete(doc, "intent")
		r.blank()
		r.line("== THE AUTHOR'S ACCOUNT, NOT CHECKED ==")
		r.blank()
		r.line("The author of this proposal wrote everything in this section.")
		r.line("Nothing here was checked against the change above.")
		r.blank()
		for _, l := range flatten("intent", intent) {
			r.line(l)
		}
	}

	var explained []string
	if explainsGone(version) && len(gone) > 0 && len(gone) == len(destroys) {
		explained = takeGoneCounts(doc)
	}
	noCost := version != rendererV1 && takeUnpricedCost(doc)
	if len(doc) > 0 || noCost || len(explained) > 0 {
		r.blank()
		r.line("== EVERYTHING ELSE IN THE PROPOSAL ==")
		r.blank()
		if noCost {
			r.line("cost_delta: not worked out. Nothing priced this change.")
		}
		for _, l := range explained {
			r.line(l)
		}
		for _, k := range sortedKeys(doc) {
			for _, l := range flatten(pathSegment("", k), doc[k]) {
				r.line(l)
			}
		}
	}
	return r.buf.Bytes(), nil
}

func saysRestores(version string) bool {
	switch version {
	case rendererV1, rendererV2, rendererV3, rendererV4, rendererV5, rendererV6:
		return false
	}
	return true
}

func saysOldValues(version string) bool { return explainsGone(version) && version != rendererV9 }

func createWaitsForDestroy(creates, destroys []interface{}) bool {
	gone := map[interface{}]bool{}
	for _, el := range destroys {
		gone[destroyAddress(el)] = true
	}
	for _, el := range creates {
		obj, _ := el.(map[string]interface{})
		deps, _ := obj["depends_on"].([]interface{})
		for _, d := range deps {
			if s, ok := d.(string); ok && gone[s] {
				return true
			}
		}
	}
	return false
}

// valueOfNow is what an approver reads if a restore sets something from a
// declared secret (ADR 0013).
const valueOfNow = "The value sent is the one that the name has now, which may not be the one that the resource had then."

// renderRestore says what a restore takes the stack back to, and what it does
// not put back. The proposal records that as resolution.inputs, which is also
// what makes it ubx's own statement and not the author's. It reports whether
// the proposal is a restore.
func renderRestore(r *renderBuf, doc map[string]interface{}, version string, creates, destroys []interface{}) bool {
	resolution, _ := doc["resolution"].(map[string]interface{})
	inputs, _ := resolution["inputs"].([]interface{})
	restores, kept := false, ""
	var left, old []string
	for _, el := range inputs {
		in, _ := el.(map[string]interface{})
		status, _ := in["status"].(string)
		switch in["kind"] {
		case inputKindRestoreTarget:
			restores = true
			r.blank()
			r.line("It is a restore: it takes the stack back to what the ledger had at proposal " + renderHeaderValue(in["from"]) + ".")
			r.line(restoredEffect(status))
			r.line("It goes from what the ledger has now to what it had then. Nothing was read from the provider to make it.")
		case inputKindNotRestored:
			path, _ := in["from"].(string)
			left = append(left, "    "+renderHeaderValue(in["resource"])+": "+renderKeys(path)+": "+renderText(WhyNotRestored(status)))
		case inputKindSettingsKept:
			kept = fmt.Sprintf(settingsKeptText, renderHeaderValue(in["from"]))
		case inputKindOldValue:
			path, _ := in["from"].(string)
			old = append(old, "    "+renderHeaderValue(in["resource"])+": "+renderKeys(path)+": "+renderText(oldValueSays(status)))
		}
	}
	if kept != "" && saysSettings(version) {
		r.blank()
		r.line(kept)
	}
	if len(old) > 0 && saysOldValues(version) {
		r.blank()
		r.line(WhyOldValue + ":")
		for _, l := range old {
			r.line(l)
		}
	}
	if restores && saysOldValues(version) && createWaitsForDestroy(creates, destroys) {
		r.blank()
		r.line("A create that depends on something this destroys waits until that is gone, because the two can have the same name.")
	}
	if len(left) > 0 {
		r.blank()
		r.line("It does not put these attributes back to what they were:")
		for _, l := range left {
			r.line(l)
		}
	}
	return restores
}

// restoredEffect is what became of the proposal that a restore goes back to,
// from RestoreTarget's Status.
func restoredEffect(status string) string {
	what, at, timed := strings.Cut(status, " ")
	when := ""
	if timed {
		when = " at " + renderHeaderValue(at)
	}
	switch what {
	case effectAll:
		return "That proposal took effect" + when + "."
	case effectPart:
		return "Only a part of that proposal took effect, the last of it" + when + ". What did not is no part of what is restored."
	case effectNone:
		return "That proposal never took effect. What is restored is what the changes before it had made."
	case effectUnknown:
		return "Nobody knows whether that proposal took effect. What is restored is what the changes before it had made."
	}
	return "What became of that proposal: " + renderValue(status) + "."
}

// renderText is s if it is plain text, and quoted if not.
func renderText(s string) string {
	for _, c := range s {
		if c < ' ' || c > '~' {
			return quoteForDisplay(s)
		}
	}
	return s
}

// maybeThere is what an approver reads under a create of something that an
// earlier change may have created already.
const maybeThere = "The resource may be there already: proposal %s asked for it to be created, and nobody knows whether that went through. " +
	"Look for it at the provider before you approve. If it is there, approving this makes a second one."

// earlierCreates is the proposals that may have created each address, by
// canonical address. The proposal records them only as resolution.inputs,
// far below.
func earlierCreates(doc map[string]interface{}) map[string][]string {
	return inputsFrom(doc, inputKindEarlierCreate)
}

// inputsFrom is the from of each resolution input of this kind, by resource.
func inputsFrom(doc map[string]interface{}, kind string) map[string][]string {
	out := map[string][]string{}
	resolution, _ := doc["resolution"].(map[string]interface{})
	inputs, _ := resolution["inputs"].([]interface{})
	for _, el := range inputs {
		in, _ := el.(map[string]interface{})
		resource, _ := in["resource"].(string)
		if from, ok := in["from"].(string); ok && in["kind"] == kind {
			out[resource] = append(out[resource], from)
		}
	}
	return out
}

// sourcesOfValues is where each resource's values were taken from, by address and
// by the path of the attribute.
func sourcesOfValues(doc map[string]interface{}) map[string]map[string]string {
	out := map[string]map[string]string{}
	resolution, _ := doc["resolution"].(map[string]interface{})
	inputs, _ := resolution["inputs"].([]interface{})
	for _, el := range inputs {
		in, _ := el.(map[string]interface{})
		resource, _ := in["resource"].(string)
		path, isPath := in["from"].(string)
		from, isSource := in["status"].(string)
		if in["kind"] != inputKindReference || !isPath || !isSource {
			continue
		}
		if out[resource] == nil {
			out[resource] = map[string]string{}
		}
		out[resource][path] = from
	}
	return out
}

// cameFrom is what the page says about the value at path, by from: that it was
// taken from another resource itself, or that something in it was.
func cameFrom(from map[string]string, path string) (it string, in []string) {
	for _, at := range slices.Sorted(maps.Keys(from)) {
		if at == path {
			it = "  (from " + renderSource(from[at]) + ")"
		} else if attrpath.Within(at, path) {
			in = append(in, renderKeys(attrpath.Rel(at, path))+" in it is from "+renderSource(from[at]))
		}
	}
	return it, in
}

func renderSource(from string) string {
	addr, path, ok := splitSource(from)
	if !ok {
		return renderHeaderValue(from)
	}
	return renderHeaderValue(addr) + "." + renderKeys(path)
}

// flattenFrom is flatten for v, the value at path of a resource, with what from
// says about each value next to it.
func flattenFrom(prefix, path string, v interface{}, from map[string]string) []string {
	goesOn := func(el interface{}, prefix, key string) []string {
		return flattenFrom(prefix, attrpath.Join(path, key), el, from)
	}
	it, in := cameFrom(from, path)
	if path == "" {
		it = ""
	}
	var out []string
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) > 0 && !isValueMarker(t) {
			for _, k := range sortedKeys(t) {
				out = append(out, goesOn(t[k], pathSegment(prefix, k), k)...)
			}
			break
		}
		return []string{prefix + " = " + renderValue(t) + it}
	case []interface{}:
		if len(t) == 0 {
			return []string{prefix + " = []" + it}
		}
		for i, el := range t {
			out = append(out, goesOn(el, prefix+"["+strconv.Itoa(i)+"]", strconv.Itoa(i))...)
		}
	default:
		out = append(out, prefix+" = "+renderValue(t)+it)
		for _, s := range in {
			out = append(out, "    "+s)
		}
		return out
	}
	if it != "" {
		out = append(out, prefix+", all of it"+it)
	}
	return out
}

func renderCreate(r *renderBuf, el interface{}, earlier, on map[string][]string, from map[string]map[string]string) {
	obj, ok := el.(map[string]interface{})
	if !ok {
		r.line("+ create (an element that is not an object)")
		r.indented(flatten("element", el))
		return
	}
	at := addressOf(obj)
	r.line("+ create " + takeAddress(obj, ""))
	for _, by := range earlier[at] {
		r.line("    " + fmt.Sprintf(maybeThere, renderHeaderValue(by)))
	}
	renderDependsOn(r, on[at])
	if config, ok := obj["config"].(map[string]interface{}); ok && len(config) > 0 && len(from[at]) > 0 {
		delete(obj, "config")
		r.indented(flattenFrom("config", "", config, from[at]))
	}
	r.indented(flattenObject(obj))
}

// namesNotValues is what an approver reads if a change refers to a declared
// secret (ADR 0013).
const namesNotValues = "You approve the names, not the values. Each value is read when the change is applied, from the environment ubx runs in, " +
	"so whoever controls that environment decides what is sent."

// secretsSet is the names of the declared secrets in what creates and
// modifies set, quoted and sorted.
func secretsSet(creates, modifies []interface{}) []string {
	seen := map[string]bool{}
	for side, els := range map[string][]interface{}{"config": creates, "after": modifies} {
		for _, el := range els {
			obj, _ := el.(map[string]interface{})
			collectSecretNames(obj[side], seen)
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, renderValue(name))
	}
	sort.Strings(names)
	return names
}

// renderDependsOn names what a resource depends on that is not in the change.
func renderDependsOn(r *renderBuf, on []string) {
	for _, other := range on {
		r.line("    It depends on " + renderHeaderValue(other) + ", which is there already.")
	}
}

func renderModify(r *renderBuf, el interface{}, version string, attrPath func(string) string, on map[string][]string, from map[string]map[string]string) {
	obj, ok := el.(map[string]interface{})
	if !ok {
		r.line("~ modify (an element that is not an object)")
		r.indented(flatten("element", el))
		return
	}
	target, _ := obj["target"].(map[string]interface{})
	at := addressOf(target)
	references := from[at]
	r.line("~ modify " + takeAddress(obj, "target"))
	renderDependsOn(r, on[at])

	before, beforeOK := obj["before"].(map[string]interface{})
	after, afterOK := obj["after"].(map[string]interface{})
	_, beforePresent := obj["before"]
	_, afterPresent := obj["after"]
	var quotes []string
	for _, k := range []string{"before_secrets", "unchanged_secrets"} {
		refs, _ := obj[k].(map[string]interface{})
		quotes = append(quotes, sortedKeys(refs)...)
	}
	// before/after are rendered as a diff only when each is either an
	// object or absent. Anything else is malformed, and falls through to
	// the plain flattening below so it still renders.
	if (beforeOK || !beforePresent) && (afterOK || !afterPresent) {
		delete(obj, "before")
		delete(obj, "after")
		keys := map[string]bool{}
		for k := range before {
			keys[k] = true
		}
		for k := range after {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		quotes = append(quotes, names...)
		for _, k := range names {
			r.line("    " + attrPath(k))
			r.line("      before  " + renderSide(before, k))
			if namesSecrets(version) {
				renderBeforeSecrets(r, obj, k, "set from ", attrPath)
			}
			var it string
			var in []string
			if _, set := after[k]; set {
				it, in = cameFrom(references, k)
			}
			r.line("      after   " + renderSide(after, k) + it)
			for _, s := range in {
				r.line("              " + s)
			}
		}
		for _, path := range slices.Sorted(maps.Keys(references)) {
			if _, changed := oneIn(after, path); !changed {
				r.line("    " + renderKeys(path))
				r.line("      stays as it is" + "  (from " + renderSource(references[path]) + ")")
			}
		}
	}
	if namesSecrets(version) && version != rendererV4 {
		renderUnchangedSecrets(r, obj, attrPath)
	}
	if obj["quoted_keys"] == true && slices.ContainsFunc(quotes, attrpath.Quoted) && version != rendererV5 {
		delete(obj, "quoted_keys") // it is for an older ubx, and says what the paths above show
	}
	r.indented(flattenObject(obj))
}

func namesSecrets(version string) bool {
	return version != rendererV1 && version != rendererV2 && version != rendererV3
}

// MaySendAgain is what an approver reads above the secrets that a modify may
// send although it leaves their attributes as they are.
const MaySendAgain = "These stay as they are. If the provider does not return one when this is applied, ubx sends its secret again, unchanged, " +
	"because a provider that writes the whole resource would clear it otherwise. ubx does that only while the secret has the value that was sent before."

func renderUnchangedSecrets(r *renderBuf, obj map[string]interface{}, attrPath func(string) string) {
	secrets, ok := obj["unchanged_secrets"].(map[string]interface{})
	if !ok || len(secrets) == 0 {
		return
	}
	r.line("    " + MaySendAgain)
	for _, path := range sortedKeys(secrets) {
		r.line("      " + attrPath(path) + "  " + renderValue(secrets[path]))
	}
	delete(obj, "unchanged_secrets")
}

// renderBeforeSecrets says which declared secrets the attribute at k, or
// what is in it, was set from before, and takes them out of obj.
func renderBeforeSecrets(r *renderBuf, obj map[string]interface{}, k, from string, attrPath func(string) string) {
	secrets, ok := obj["before_secrets"].(map[string]interface{})
	if !ok {
		return
	}
	for _, path := range sortedKeys(secrets) {
		switch {
		case path == k:
			r.line("              " + from + renderValue(secrets[path]))
		case attrpath.Within(path, k), attrpath.Within(k, path):
			r.line("              " + attrPath(path) + " " + from + renderValue(secrets[path]))
		default:
			continue
		}
		delete(secrets, path)
	}
	if len(secrets) == 0 {
		delete(obj, "before_secrets")
	}
}

// uncheckedDestroy is what an approver reads under a destroy whose
// dependents in other stacks nobody looked for. The proposal records that
// only as a resolution.inputs status, far below.
const uncheckedDestroy = "No other stack was checked for anything that depends on this resource. If one does, this destroy breaks it."

// checkedForDependents is the destroy targets, by canonical address, that
// were looked for in at least one other stack's ledger.
func checkedForDependents(doc map[string]interface{}) map[string]bool {
	checked := map[string]bool{}
	resolution, _ := doc["resolution"].(map[string]interface{})
	inputs, _ := resolution["inputs"].([]interface{})
	for _, el := range inputs {
		in, _ := el.(map[string]interface{})
		dirs, _ := in["checked_ledger_dirs"].([]interface{})
		resource, _ := in["resource"].(string)
		if in["kind"] == "cross_stack_orphan_check" && in["status"] == "checked_clear" && len(dirs) > 0 {
			checked[resource] = true
		}
	}
	return checked
}

func destroyAddress(el interface{}) string {
	obj, _ := el.(map[string]interface{})
	addr, _ := obj["address"].(map[string]interface{})
	return addressOf(addr)
}

// addressOf is the canonical address of an object with a stack, a type and a
// name.
func addressOf(addr map[string]interface{}) string {
	stack, _ := addr["stack"].(string)
	typ, _ := addr["type"].(string)
	name, _ := addr["name"].(string)
	return Address{Stack: stack, Type: typ, Name: name}.String()
}

// takeUnpricedCost removes doc's cost_delta, and reports true, if it says
// nothing but the placeholder. Every writer records 0 when nothing priced
// the change, and nothing prices one today.
func takeUnpricedCost(doc map[string]interface{}) bool {
	cost, ok := doc["cost_delta"].(map[string]interface{})
	if !ok || len(cost) > 1 {
		return false
	}
	if v, ok := cost["monthly_usd"]; ok {
		switch renderValue(v) {
		case "0", `"0"`, `""`, "null":
		default:
			return false
		}
	} else if len(cost) == 1 {
		return false
	}
	delete(doc, "cost_delta")
	return true
}

func renderDestroy(r *renderBuf, el interface{}, unchecked bool) {
	obj, ok := el.(map[string]interface{})
	if !ok {
		r.line("- destroy (an element that is not an object)")
		r.indented(flatten("element", el))
		return
	}
	r.line("- destroy " + takeAddress(obj, "address"))
	if unchecked {
		r.line("    " + uncheckedDestroy)
	}
	r.indented(flattenObject(obj))
}

// takeAddress removes and renders a delta element's address: the element's
// own stack/type/name when nested is "", or the object under nested
// otherwise (modifies use "target", destroys "address"). An address that is
// missing or not three strings is left in place, so it still renders as
// data below the header.
func takeAddress(obj map[string]interface{}, nested string) string {
	src := obj
	if nested != "" {
		inner, ok := obj[nested].(map[string]interface{})
		if !ok || len(inner) != 3 {
			return "(no well-formed address)"
		}
		src = inner
	}
	stack, ok1 := src["stack"].(string)
	typ, ok2 := src["type"].(string)
	name, ok3 := src["name"].(string)
	if !ok1 || !ok2 || !ok3 {
		return "(no well-formed address)"
	}
	if nested != "" {
		delete(obj, nested)
	} else {
		delete(obj, "stack")
		delete(obj, "type")
		delete(obj, "name")
	}
	return renderAddressPart(stack) + "." + renderAddressPart(typ) + "." + renderAddressPart(name)
}

func renderSide(m map[string]interface{}, k string) string {
	v, ok := m[k]
	if !ok {
		return "(not set)"
	}
	return renderValue(v)
}

// flattenObject renders every remaining key of obj, sorted, as path = value
// lines.
func flattenObject(obj map[string]interface{}) []string {
	var out []string
	for _, k := range sortedKeys(obj) {
		out = append(out, flatten(pathSegment("", k), obj[k])...)
	}
	return out
}

// flatten renders v as one "path = value" line per leaf. Objects descend by
// key, arrays by index. A marker object ($secret, $computed and the other
// single-key "$" envelopes from ubiquex-knowledge/docs/engine/schema.md's value encoding) is a leaf:
// it renders whole, as the reference it is, rather than as its parts.
// Empty objects and arrays render as {} and [], so their presence is not
// lost.
func flatten(prefix string, v interface{}) []string {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 0 || isValueMarker(t) {
			return []string{prefix + " = " + renderValue(t)}
		}
		var out []string
		for _, k := range sortedKeys(t) {
			out = append(out, flatten(pathSegment(prefix, k), t[k])...)
		}
		return out
	case []interface{}:
		if len(t) == 0 {
			return []string{prefix + " = []"}
		}
		var out []string
		for i, el := range t {
			out = append(out, flatten(prefix+"["+strconv.Itoa(i)+"]", el)...)
		}
		return out
	default:
		return []string{prefix + " = " + renderValue(t)}
	}
}

func isValueMarker(m map[string]interface{}) bool {
	if len(m) != 1 {
		return false
	}
	for k := range m {
		return strings.HasPrefix(k, "$")
	}
	return false
}

var (
	plainKey       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	plainAttrPath  = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]+$`)
	plainAddrPart  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	plainHeaderTok = regexp.MustCompile(`^[A-Za-z0-9_.:/@+-]+$`)
)

// pathSegment appends key k to path prefix. A key made only of letters,
// digits, '_' and '-' is written bare; anything else is written as a
// quoted index, so a key containing a dot or a newline cannot read as a
// different path.
func pathSegment(prefix, k string) string {
	if plainKey.MatchString(k) {
		if prefix == "" {
			return k
		}
		return prefix + "." + k
	}
	return prefix + "[" + quoteForDisplay(k) + "]"
}

func renderAttrPath(k string) string {
	if plainAttrPath.MatchString(k) {
		return k
	}
	return quoteForDisplay(k)
}

// hasOneReading reports whether the page can take the paths of a proposal with
// this schema_version apart. One of an older ubx is shown as it is recorded:
// it can have two readings, and VerifyPlan refuses to have that approved.
func hasOneReading(version string, schema interface{}) bool {
	switch version {
	case rendererV1, rendererV2, rendererV3, rendererV4, rendererV5:
		return false
	}
	n, ok := schema.(json.Number)
	if !ok {
		return false
	}
	v, err := n.Int64()
	return err == nil && v >= onePathReading
}

// renderKeys renders an attribute's path key by key, as pathSegment does.
func renderKeys(path string) string {
	keys, err := attrpath.Split(path)
	if err != nil {
		return quoteForDisplay(path)
	}
	out := ""
	for _, k := range keys {
		out = pathSegment(out, k)
	}
	return out
}

func renderAddressPart(s string) string {
	if plainAddrPart.MatchString(s) {
		return s
	}
	return quoteForDisplay(s)
}

// renderHeaderValue renders a header field: a plain token bare, anything
// else as canonical JSON. A missing field renders as such rather than as an
// empty string.
func renderHeaderValue(v interface{}) string {
	if v == nil {
		return "(missing)"
	}
	if s, ok := v.(string); ok && plainHeaderTok.MatchString(s) {
		return s
	}
	return renderValue(v)
}

// renderValue renders a value as canonical JSON with non-printable runes
// escaped. Strings are always quoted, so "59" and 59 never look alike.
func renderValue(v interface{}) string {
	b, err := CanonicalJSON(v)
	if err != nil {
		// Unreachable for content that already hashed, since Hash runs the
		// same canonicalisation first. Rendered rather than dropped all the
		// same, so a failure here can never make a value disappear.
		return "(unrenderable: " + escapeNonPrintable(err.Error()) + ")"
	}
	return escapeNonPrintable(string(b))
}

func quoteForDisplay(s string) string {
	b, _ := json.Marshal(s) // a string always marshals
	return escapeNonPrintable(string(b))
}

// escapeNonPrintable rewrites every rune that is not printable as a JSON
// \u escape (a surrogate pair above the BMP), leaving the text valid JSON
// where it already was. encoding/json escapes control characters, but not
// format characters such as U+202E (right-to-left override) or the U+E00xx
// tag block, which can make a rendered value display as something other
// than what it is.
func escapeNonPrintable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == ' ' || unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		if r > 0xFFFF {
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
			continue
		}
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

func takeKey(m map[string]interface{}, k string) interface{} {
	v := m[k]
	delete(m, k)
	return v
}

// takeArray removes m[k] if it is an array and returns it. Anything else is
// left in place, to render as data.
func takeArray(m map[string]interface{}, k string) ([]interface{}, bool) {
	arr, ok := m[k].([]interface{})
	if ok {
		delete(m, k)
	}
	return arr, ok
}

func sortedKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type renderBuf struct{ buf bytes.Buffer }

func (r *renderBuf) line(s string) {
	r.buf.WriteString(s)
	r.buf.WriteByte('\n')
}

func (r *renderBuf) blank() { r.buf.WriteByte('\n') }

func (r *renderBuf) indented(lines []string) {
	for _, l := range lines {
		r.line("    " + l)
	}
}
