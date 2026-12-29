package core

import (
	"fmt"
	"slices"
	"strings"
)

// How version 8 of the page shows a plan that settles a difference between
// the ledger and live infrastructure (UBI-352, ADR 0014): one line for each
// attribute, and which side wins.

func saysReconciles(version string) bool { return saysRestores(version) && version != rendererV7 }

func explainsGone(version string) bool { return saysReconciles(version) && version != rendererV8 }

const (
	keepWins = "What is there now wins: the ledger records it. The resource is not touched, and nothing has to be applied."
	undoWins = "What the ledger recorded wins: applying this puts it back, and overwrites what somebody changed outside ubx."

	keptWithoutSecret = "The ledger keeps only a fingerprint of a sensitive value that is there now, and knows no secret for it. " +
		"A later change to this resource may have to set it from a declared secret."
	unknownStays = "The provider returned no value for these sensitive attributes, so nobody knows whether they were changed too. This leaves them as the ledger has them:"
	leftAsIs     = "These differ too and are not put back, because only the provider can set them:"

	recordsGone = "The provider has nothing at the lookup that the ledger recorded, so applying this records that the resource is gone. Nothing is destroyed. " +
		"If the resource is there again by then, it is left alone, and this is refused. If it still exists and only that lookup no longer finds it, ubx stops managing it."
	uncheckedGone = "No other stack was checked for anything that depends on this resource."
)

// takeGoneCounts takes the destroys that doc's blast radius counts, and the
// note to an older ubx, out of doc, and returns a line for each that says what
// it is. All that doc destroys is recorded as gone.
func takeGoneCounts(doc map[string]any) (lines []string) {
	if blast, ok := doc["blast_radius"].(map[string]any); ok {
		if n, ok := blast["destroys"]; ok {
			delete(blast, "destroys")
			lines = append(lines, "blast_radius.destroys = "+renderValue(n)+". This counts what is recorded as gone above. Nothing is destroyed.")
		}
	}
	resolution, _ := doc["resolution"].(map[string]any)
	inputs, _ := resolution["inputs"].([]any)
	if len(inputs) == 0 {
		return lines
	}
	// Only as the last one, so the others keep their numbers.
	last := len(inputs) - 1
	in, _ := inputs[last].(map[string]any)
	if in["kind"] == inputKindDataSource && in["resource"] == olderUbxNote && in["observed_hash"] == "" && len(in) == 3 {
		resolution["inputs"] = inputs[:last]
		lines = append(lines, "An older ubx would destroy the resource if it is back. This makes it refuse, and say: "+renderValue(olderUbxNote))
	}
	return lines
}

// goneTargets is the resources that a proposal only records as gone, by
// canonical address.
func goneTargets(doc map[string]any) map[string]bool {
	gone := map[string]bool{}
	for _, in := range inputsOf(doc, inputKindReconcile) {
		if resource, ok := in["resource"].(string); ok && in["status"] == ReconcileGone {
			gone[resource] = true
		}
	}
	return gone
}

func inputsOf(doc map[string]any, kind string) []map[string]any {
	resolution, _ := doc["resolution"].(map[string]any)
	inputs, _ := resolution["inputs"].([]any)
	var out []map[string]any
	for _, el := range inputs {
		if in, _ := el.(map[string]any); in["kind"] == kind {
			out = append(out, in)
		}
	}
	return out
}

func inputPaths(doc map[string]any, kind, resource string) []string {
	var paths []string
	for _, in := range inputsOf(doc, kind) {
		if path, ok := in["from"].(string); ok && in["resource"] == resource {
			paths = append(paths, path)
		}
	}
	return paths
}

// renderSettled renders one modify of a drift_adopt or a drift_revert.
func renderSettled(r *renderBuf, doc map[string]any, el any, undo bool, attrPath func(string) string) {
	word, wins, recordedSide, liveSide := "= keep ", keepWins, "before", "after"
	if undo {
		word, wins, recordedSide, liveSide = "~ undo ", undoWins, "after", "before"
	}
	obj, ok := el.(map[string]any)
	if !ok {
		r.line(word + "(an element that is not an object)")
		r.indented(flatten("element", el))
		return
	}
	target, _ := obj["target"].(map[string]any)
	at := addressOf(target)
	r.line(word + takeAddress(obj, "target"))
	r.line("    " + wins)

	recorded, recordedOK := objectOrNone(obj, recordedSide)
	live, liveOK := objectOrNone(obj, liveSide)
	noSecret := false
	if recordedOK && liveOK {
		delete(obj, recordedSide)
		delete(obj, liveSide)
		for _, k := range sortedKeys(union(recorded, live)) {
			r.line("    " + attrPath(k) + ": " + differs(recorded, live, k))
			renderBeforeSecrets(r, obj, k, "was set from ", attrPath)
			noSecret = noSecret || holdsMarkerOf(live[k], RedactedMarkerKey)
		}
	}
	if !undo && noSecret {
		r.line("    " + keptWithoutSecret)
	}
	list := func(says, kind string) {
		paths := inputPaths(doc, kind, at)
		if len(paths) == 0 {
			return
		}
		r.line("    " + says)
		for _, path := range paths {
			r.line("      " + renderKeys(path))
		}
	}
	list(leftAsIs, inputKindReconcileLeft)
	list(unknownStays, inputKindReconcileNotKnown)
	renderUnchangedSecrets(r, obj, attrPath)
	if obj["quoted_keys"] == true {
		delete(obj, "quoted_keys") // the paths above show it
	}
	r.indented(flattenObject(obj))
}

// objectOrNone is obj[side] if that is an object or absent.
func objectOrNone(obj map[string]any, side string) (map[string]any, bool) {
	v, there := obj[side]
	if !there {
		return nil, true
	}
	m, ok := v.(map[string]any)
	return m, ok
}

func union(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for _, m := range []map[string]any{a, b} {
		for k := range m {
			out[k] = nil
		}
	}
	return out
}

// differs is the line for the attribute at k. A sensitive value is never on
// it, nor its fingerprint: the line says that it changed, and if it goes back
// to a declared secret, which.
func differs(recorded, live map[string]any, k string) string {
	was, wasThere := recorded[k]
	is, isThere := live[k]
	if isMarkerOf(was, "$secret") {
		return "changed. It is sensitive, and is set again from " + renderValue(was)
	}
	if isMarkerOf(was, RedactedMarkerKey) || isMarkerOf(is, RedactedMarkerKey) {
		switch {
		case !wasThere:
			return "changed. It is sensitive, and was not set before"
		case !isThere:
			return "changed. It is sensitive, and is not set any more"
		}
		return "changed. It is sensitive, so no value is shown"
	}
	line := "recorded " + sideWithoutSensitive(was, wasThere) + ", live " + sideWithoutSensitive(is, isThere)
	switch {
	case holdsMarkerOf(was, "$secret"):
		line += ". Something in it is sensitive, and may be what changed"
	case !slices.Equal(fingerprintsIn(was), fingerprintsIn(is)):
		line += ". Something sensitive in it changed too"
	}
	return line
}

func sideWithoutSensitive(v any, there bool) string {
	switch {
	case !there:
		return "(not set)"
	case isMarkerOf(v, UnsettledMarkerKey):
		return "(the ledger does not say)"
	}
	return renderValue(withoutSensitive(v))
}

// withoutSensitive is v with a word in the place of every fingerprint. A
// string that is itself a document with one in it is replaced whole.
func withoutSensitive(v any) any {
	const word = "(sensitive)"
	switch t := v.(type) {
	case map[string]any:
		if isRedactedMarker(t) {
			return word
		}
		out := make(map[string]any, len(t))
		for k, el := range t {
			out[k] = withoutSensitive(el)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = withoutSensitive(el)
		}
		return out
	case string:
		if strings.Contains(t, `"`+RedactedMarkerKey+`"`) {
			return word
		}
	}
	return v
}

// fingerprintsIn is every fingerprint in v, in order, and any text that has
// one in it whole.
func fingerprintsIn(v any) []string {
	switch t := v.(type) {
	case map[string]any:
		if isMarkerOf(t, RedactedMarkerKey) {
			return []string{renderValue(t)}
		}
		var all []string
		for _, k := range sortedKeys(t) {
			for _, f := range fingerprintsIn(t[k]) {
				all = append(all, k+"="+f)
			}
		}
		return all
	case []any:
		var all []string
		for i, el := range t {
			for _, f := range fingerprintsIn(el) {
				all = append(all, fmt.Sprintf("%d=%s", i, f))
			}
		}
		return all
	case string:
		if strings.Contains(t, `"`+RedactedMarkerKey+`"`) {
			return []string{t}
		}
	}
	return nil
}

func isMarkerOf(v any, key string) bool {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	_, ok = m[key]
	return ok
}

func holdsMarkerOf(v any, key string) bool {
	switch t := v.(type) {
	case map[string]any:
		if isMarkerOf(t, key) {
			return true
		}
		for _, el := range t {
			if holdsMarkerOf(el, key) {
				return true
			}
		}
	case []any:
		for _, el := range t {
			if holdsMarkerOf(el, key) {
				return true
			}
		}
	case string:
		return strings.Contains(t, `"`+key+`"`)
	}
	return false
}

func renderGone(r *renderBuf, el any, unchecked bool, version string) {
	obj, ok := el.(map[string]any)
	if !ok {
		r.line("- gone (an element that is not an object)")
		r.indented(flatten("element", el))
		return
	}
	r.line("- gone " + takeAddress(obj, "address"))
	r.line("    " + recordsGone)
	if unchecked {
		r.line("    " + uncheckedGone)
	}
	if explainsGone(version) && obj["only_if_gone"] == true {
		delete(obj, "only_if_gone") // the line above says it
	}
	r.indented(flattenObject(obj))
}

// renderWhoChangedIt takes what ubx itself found out about who made the
// change out of the author's account, where it is recorded.
func renderWhoChangedIt(r *renderBuf, doc map[string]any, version string) {
	intent, _ := doc["intent"].(map[string]any)
	sources, _ := intent["sources"].([]any)
	var events, unknown []string
	var rest []any
	for _, el := range sources {
		s, _ := el.(map[string]any)
		kind, _ := s["kind"].(string)
		switch {
		case IsAuditEvent(kind):
			line := fmt.Sprintf("%s: %s by %s at %s", renderHeaderValue(s["kind"]), renderHeaderValue(s["event_name"]), renderHeaderValue(s["actor_arn"]), renderHeaderValue(s["event_time"]))
			if ip, ok := s["source_ip"]; ok {
				line += " from " + renderHeaderValue(ip)
			}
			events = append(events, line+", event "+renderHeaderValue(s["event_id"]))
		case IsAttribution(kind):
			reason, _ := s["reason"].(string)
			line := whyNotKnown(reason, version)
			if backend, ok := s["backend"].(string); ok && backend != "" {
				line += " (" + renderHeaderValue(backend) + ")"
			}
			unknown = append(unknown, line)
		default:
			rest = append(rest, el)
		}
	}
	if len(events)+len(unknown) == 0 {
		return
	}
	if intent["sources"] = rest; len(rest) == 0 {
		delete(intent, "sources")
	}
	r.blank()
	r.line("== WHO CHANGED IT ==")
	r.blank()
	if len(events) > 0 {
		r.line("ubx found these events about the resource in the audit log. It does not know which of them made the difference.")
	}
	for _, line := range append(events, unknown...) {
		r.line("    " + line)
	}
}

func whyNotKnown(reason, version string) string {
	switch reason {
	case ReasonNoMatchingEvent:
		return "Not known: the audit log was read, and has no event about this resource"
	case ReasonDeliveryWindow:
		return "Not known: the audit log was read, and has no event about this resource yet. One can take some time to appear there"
	case ReasonNotRead:
		return "Not known: the audit log could not be read"
	case ReasonNoAuditLog:
		return "Not known: ubx has no audit log to read for this provider"
	case ReasonNotConfigured:
		if !saysSettingsAlone(version) {
			return "Not known: no audit log was read, because the config does not say where it is"
		}
		return "Not known: no audit log was read, because the stack's settings do not say where it is"
	case ReasonNotLogged:
		return "Not known: no audit log was read, or reading it failed"
	}
	return "Not known: " + renderText(reason)
}
