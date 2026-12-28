package core

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// RedactedMarkerKey is the JSON object key UBI-23's redaction convention
// uses to mark a sensitive attribute value that's been replaced with a
// salted fingerprint rather than its real material (ubiquex-knowledge/docs/engine/schema.md --
// $redacted value encoding; ubiquex-knowledge/records/retired/architecture.md -- Secrets). core and
// provider don't import each other -- this string is the wire-format
// convention both independently conform to, the same pattern
// IntentSource.Kind string literals already establish across
// audit/cloudtrail, audit/gcp, core.
const RedactedMarkerKey = "$redacted"

// isRedactedMarker reports whether a decoded-generic JSON object is
// exactly {"$redacted": {...}} -- provider.Redact's marker shape. Any
// other shape (additional keys, a non-object value under the key) is not
// treated as redacted.
func isRedactedMarker(v map[string]interface{}) bool {
	if len(v) != 1 {
		return false
	}
	inner, ok := v[RedactedMarkerKey]
	if !ok {
		return false
	}
	_, ok = inner.(map[string]interface{})
	return ok
}

// IsRedactedValue reports whether raw decodes to exactly
// {"$redacted": {...}} -- used by rendering code (cli)
// that needs to recognize a redacted attribute value without recursing
// into it or ever printing/writing its contents.
func IsRedactedValue(raw json.RawMessage) bool {
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	return isRedactedMarker(m)
}

// SameButFingerprints reports whether a and b are the same but for what their
// $redacted markers say. Where the two were made with different salts, that is
// all a comparison can tell.
func SameButFingerprints(a, b json.RawMessage) bool {
	x, errX := decodeAny(a)
	y, errY := decodeAny(b)
	return errX == nil && errY == nil && reflect.DeepEqual(blankMarkers(x), blankMarkers(y))
}

func blankMarkers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		if isRedactedMarker(t) {
			return map[string]any{RedactedMarkerKey: nil}
		}
		for k := range t {
			t[k] = blankMarkers(t[k])
		}
	case []any:
		for i := range t {
			t[i] = blankMarkers(t[i])
		}
	}
	return v
}

// CountRedacted counts how many $redacted markers appear anywhere within
// raw's decoded JSON tree -- used by bulk onboarding (ubx scan --all) to
// report how many attributes were redacted across a batch. A marker is
// atomic: once found, its own contents aren't descended into further.
func CountRedacted(raw json.RawMessage) int {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0
	}
	return countRedactedValue(v)
}

func countRedactedValue(v interface{}) int {
	switch t := v.(type) {
	case map[string]interface{}:
		if isRedactedMarker(t) {
			return 1
		}
		n := 0
		for _, vv := range t {
			n += countRedactedValue(vv)
		}
		return n
	case []interface{}:
		n := 0
		for _, vv := range t {
			n += countRedactedValue(vv)
		}
		return n
	default:
		return 0
	}
}

// RedactedPaths returns, sorted, the dot-path within raw of every value
// that is a $redacted marker or holds one, for a caller that has to
// refuse to send such a value to a provider (UBI-330). The marker is a
// salted fingerprint of a sensitive attribute, never the secret, so a
// create or modify carrying one would apply the fingerprint as though it
// were the value.
//
// It looks everywhere such a marker can end up: in nested objects, in
// arrays (an element's index is its path segment), and inside a string
// that holds a JSON document, which is where the resolver re-encodes a
// $cross or $ref it resolved inside a policy document or similar. A
// string is reported at its own path, since the attribute is what a
// person has to fix. A marker found at the root of raw is reported as "".
// Anything that does not decode is reported as nothing: deciding whether
// a value is well formed is not this function's job.
func RedactedPaths(raw json.RawMessage) []string {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	var paths []string
	collectRedacted(v, "", &paths)
	sort.Strings(paths)
	return paths
}

// RedactedPathsIn is RedactedPaths over a map of values keyed by
// dot-path, the shape a modify's after takes (core.DiffAttributes): every
// key whose value is, or holds, a marker, with the path within the value
// appended. The resolver's plan-time check and ship's decline both use
// it, so the two cannot disagree about what a modify carries.
func RedactedPathsIn(values map[string]json.RawMessage) []string {
	var paths []string
	for key, raw := range values {
		for _, inner := range RedactedPaths(raw) {
			paths = append(paths, attrpath.Concat(key, inner))
		}
	}
	sort.Strings(paths)
	return paths
}

func collectRedacted(v interface{}, path string, out *[]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		if isRedactedMarker(t) {
			*out = append(*out, path)
			return
		}
		for k, vv := range t {
			collectRedacted(vv, attrpath.Join(path, k), out)
		}
	case []interface{}:
		for i, vv := range t {
			collectRedacted(vv, attrpath.Join(path, strconv.Itoa(i)), out)
		}
	case string:
		var inner interface{}
		if err := json.Unmarshal([]byte(t), &inner); err != nil {
			return
		}
		// Only an object or array is a document; a string such as "3"
		// or "\"x\"" also decodes, and holds nothing.
		switch inner.(type) {
		case map[string]interface{}, []interface{}:
			var found []string
			collectRedacted(inner, "", &found)
			if len(found) > 0 {
				*out = append(*out, path)
			}
		}
	}
}
