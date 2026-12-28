package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// hashDomainPrefix is prepended to canonical bytes before hashing
// (ubiquex-knowledge/docs/engine/schema.md — Canonical hashing, RATIFIED v1: domain separation).
const hashDomainPrefix = "ubx:proposal:v1\n"

// excludedHashFields are the exact fields excluded from hashed content per
// ubiquex-knowledge/docs/engine/schema.md §Canonical hashing (RATIFIED v1). Nothing else is excluded.
var excludedHashFields = []string{"id", "acceptance", "status"}

// ErrFloatRejected means a JSON float literal (or an integer literal too
// large for int64) was found in hashed content. ubiquex-knowledge/docs/engine/schema.md's ratified
// rule requires every number to be either an int64-representable JSON
// integer or a decimal value encoded as a JSON string — never a float
// literal — precisely to avoid needing to canonicalize float formatting
// (trailing zeros, exponents, -0, NaN/Inf) at all.
var ErrFloatRejected = errors.New("floating-point number not allowed in hashed content")

// Hash computes a Proposal's content hash per ubiquex-knowledge/docs/engine/schema.md's ratified
// canonical hashing rules: domain-prefixed SHA-256 over canonical
// (RFC 8785/JCS-style) JSON of the proposal minus id/acceptance/status,
// with delta arrays sorted by (stack, type, name). The canonicalization
// runs through DoubleRun, so any nondeterminism in it is a hard failure
// here rather than a silently unstable hash.
//
// Hash is the write path's hash: Accept mints an id with it, and every
// caller that produces or compares ids for something about to be written
// uses it. Read's own content check uses hashForVerification instead.
func Hash(p *Proposal) (string, error) {
	canon, err := DoubleRun(func() ([]byte, error) {
		return canonicalize(p.InFiles())
	})
	if err != nil {
		return "", err
	}
	return sha256Hex(append([]byte(hashDomainPrefix), canon...)), nil
}

// hashForVerification is Hash with one canonicalization run instead of
// two, for Read's check that an entry still hashes to the id it is filed
// under, and for nothing else (ADR 0009's 2026-12-20 amendment). There a
// nondeterministic canonicalization produces a mismatch, which refuses:
// the safe direction, so the double run adds cost and no safety. It
// produced about 45% of what the check added (UBI-324's measurement).
func hashForVerification(p *Proposal) (string, error) {
	canon, err := canonicalize(p)
	if err != nil {
		return "", err
	}
	return sha256Hex(append([]byte(hashDomainPrefix), canon...)), nil
}

// canonicalize is canonicalProposalBytes, as a variable only so a test
// can make it nondeterministic and show which path double-runs it.
var canonicalize = canonicalProposalBytes

// canonicalProposalBytes produces the canonical JSON encoding of a
// Proposal's hashed content: Proposal-specific field exclusion and delta
// sorting, then the same general-purpose canonicalization CanonicalJSON
// (below) applies to any JSON document.
func canonicalProposalBytes(p *Proposal) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("marshal proposal: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic map[string]interface{}
	if err := dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("decode proposal: %w", err)
	}

	for _, f := range excludedHashFields {
		delete(generic, f)
	}

	if delta, ok := generic["delta"].(map[string]interface{}); ok {
		for _, field := range [...]string{"creates", "modifies", "destroys"} {
			if arr, ok := delta[field].([]interface{}); ok {
				sortDeltaElements(arr)
			}
		}
	}

	return CanonicalJSON(generic)
}

// CanonicalJSON produces RFC 8785/JCS-style canonical JSON bytes for any
// already-decoded JSON value v (typically produced by a json.Decoder
// configured with UseNumber, so integers survive as json.Number rather
// than losing precision through float64 first — see CanonicalJSONBytes,
// below, for the common case of starting from raw JSON text instead):
// sorted object keys, numbers restricted to int64/decimal-strings
// (ErrFloatRejected otherwise, ubiquex-knowledge/docs/engine/schema.md's ratified rule), no HTML
// escaping, no trailing newline.
//
// This is the exact canonicalization canonicalProposalBytes (above) uses
// for a Proposal's hashed content, factored out here — ubiquex-knowledge/records/retired/sdk.md's own
// "Codegen design"/conformance-suite section names this explicitly as
// needed for the SDK evaluator's own byte-identical-after-canonicalization
// comparison, and as something that must be factored out of
// canonicalProposalBytes's own JCS logic rather than reimplemented a
// second time in a second place; tseval (ubiquex-knowledge/records/retired/sdk.md slice 4) is that
// caller.
func CanonicalJSON(v interface{}) ([]byte, error) {
	canon, err := canonicalizeNumbers(v)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(canon); err != nil {
		return nil, fmt.Errorf("encode canonical json: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// CanonicalJSONBytes is CanonicalJSON's own convenience entry point for a
// caller that starts from raw JSON text (e.g. tseval's own evaluator
// subprocess stdout) rather than an already-decoded value -- decodes with
// UseNumber (so a large integer survives intact rather than rounding
// through float64) and then canonicalizes exactly as CanonicalJSON does.
func CanonicalJSONBytes(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic interface{}
	if err := dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("decode json: %w", err)
	}
	return CanonicalJSON(generic)
}

// DecodeEmbedded decodes the JSON that a string attribute has in it, such as a
// policy. A number stays as it was written, because what is decoded is written
// back into the attribute after a reference in it is resolved.
func DecodeEmbedded(s string) (interface{}, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

// canonicalizeNumbers walks a generic JSON value (as decoded with
// json.Decoder.UseNumber) and enforces the number rule everywhere in the
// tree, returning an equivalent tree where every JSON object is a
// map[string]interface{} (encoding/json.Marshal sorts map keys, at every
// nesting level, which is what makes this produce RFC 8785/JCS-style
// sorted-key output with a single top-level Marshal/Encode call) and every
// number is a plain int64.
func canonicalizeNumbers(v interface{}) (interface{}, error) {
	switch val := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(val))
		for k, vv := range val {
			cv, err := canonicalizeNumbers(vv)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = cv
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(val))
		for i, vv := range val {
			cv, err := canonicalizeNumbers(vv)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = cv
		}
		return out, nil
	case json.Number:
		return canonicalizeNumber(val)
	case float64:
		// Only reachable if a caller builds a tree by hand rather than via
		// UseNumber decoding — guard against it rather than silently
		// accepting a float that slipped through.
		return nil, fmt.Errorf("%w: %v", ErrFloatRejected, val)
	default:
		return v, nil // string, bool, nil pass through unchanged
	}
}

func canonicalizeNumber(n json.Number) (interface{}, error) {
	s := n.String()
	if strings.ContainsAny(s, ".eE") {
		return nil, fmt.Errorf("%w: %s (use an int64 value, or an explicit JSON string like %q for a decimal)",
			ErrFloatRejected, s, s)
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %s does not fit in int64", ErrFloatRejected, s)
	}
	return i, nil
}

// sortDeltaElements sorts a decoded delta.creates/modifies/destroys array
// in place, lexicographically by (stack, type, name) — ubiquex-knowledge/docs/engine/schema.md's
// ratified rule, which supersedes the earlier draft's dependency-order
// requirement (dependency order is an executor planning concern, not a
// hashing concern).
func sortDeltaElements(arr []interface{}) {
	sort.SliceStable(arr, func(i, j int) bool {
		si, ti, ni := deltaSortKey(arr[i])
		sj, tj, nj := deltaSortKey(arr[j])
		if si != sj {
			return si < sj
		}
		if ti != tj {
			return ti < tj
		}
		return ni < nj
	})
}

// deltaSortKey extracts a (stack, type, name) sort key from one delta
// array element, per ubiquex-knowledge/docs/engine/schema.md's pinned shapes: Creates elements are
// IR resource nodes with stack/type/name as direct fields; Modifies
// elements are {target: Address, before, after}, so the key comes from the
// nested target object. Destroys elements were bare Address objects
// (stack/type/name direct) in the original 2026-07-10 pin; re-pinned
// 2026-07-17 (ubiquex-knowledge/docs/engine/schema.md — "Amendment: destroys", UBI-30,
// SchemaVersion 2) to DestroyEntry{address, state, depends_on}, so the key
// now comes from the nested address object instead — the same "look for a
// nested object under a known key" shape Modifies' own target already
// established, not a new pattern. All three shapes are now pinned, so this
// no longer needs to guess — a map lacking these fields, or a non-object
// element, is a proposal that doesn't conform to the pinned shape and sorts
// as if empty (a hash produced from an unpinned/malformed shape is
// something wrong upstream, not something to interpret around here; schema
// validation is Validate's job, not the canonicalizer's).
func deltaSortKey(el interface{}) (stack, typ, name string) {
	obj, ok := el.(map[string]interface{})
	if !ok {
		return "", "", ""
	}
	if target, ok := obj["target"].(map[string]interface{}); ok {
		obj = target
	} else if address, ok := obj["address"].(map[string]interface{}); ok {
		obj = address
	}
	stack, _ = obj["stack"].(string)
	typ, _ = obj["type"].(string)
	name, _ = obj["name"].(string)
	return stack, typ, name
}
