package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// redactedMarkerKey matches core.RedactedMarkerKey (ubiquex-knowledge/docs/engine/schema.md --
// $redacted value encoding, UBI-23). provider and core don't import each
// other; this string is the wire-format convention both independently
// conform to, the same pattern IntentSource.Kind string literals already
// establish across audit/cloudtrail, audit/gcp, core.
const redactedMarkerKey = "$redacted"

// Redact replaces each value in observed (a resource's decoded live state,
// as returned by Provider.ReadResource) that SensitivityOf calls sensitive,
// as a whole, with a salted fingerprint --
// {"$redacted": {"sha256": "<hex>"}} -- before it's handed back to core
// (ubiquex-knowledge/records/retired/architecture.md -- Secrets). core never sees real sensitive
// material; it only ever sees the resulting JSON shape.
//
// UBI-24: redaction is the UNION of the provider's own schema flags
// (via block) and SensitiveOverrides, a small
// ubx-owned table keyed by (source, typeName) naming additional
// attribute paths to redact regardless of what the schema says -- the
// provider's schema is a floor, never a ceiling. An override can only
// ADD an attribute to what gets redacted; nothing can remove one the
// schema itself flags Sensitive.
//
// salt should be stable for the lifetime of a ledger directory (see
// core.Ledger.Salt) -- the same real value always redacts to the same
// hash given the same salt, which is what lets drift detection keep
// working over redacted attributes (unchanged -> same hash -> no drift;
// changed -> different hash -> drift fires).
func Redact(source, typeName string, block Block, salt []byte, observed json.RawMessage) (json.RawMessage, error) {
	var decoded map[string]interface{}
	if err := decimal.Unmarshal(observed, &decoded); err != nil {
		return nil, fmt.Errorf("redact: decode observed state: %w", err)
	}
	if err := SensitivityOf(source, typeName, block).Each(decoded, func(holder map[string]any, name, path string) error {
		if isFingerprint(holder[name]) {
			return nil // recorded by ubx, and read back from the ledger
		}
		redacted, err := redactValue(salt, holder[name])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		holder[name] = redacted
		return nil
	}); err != nil {
		return nil, fmt.Errorf("redact: %w", err)
	}
	out, err := json.Marshal(decoded)
	if err != nil {
		return nil, fmt.Errorf("redact: %w", err)
	}
	return out, nil
}

// isRedactedMarker reports whether v is already a {"$redacted": {...}}
// object -- mirrors core.IsRedactedValue's own shape check (provider and
// core don't import each other; this is the same wire-format convention
// both independently conform to).
func isRedactedMarker(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	inner, ok := m[redactedMarkerKey]
	if !ok {
		return false
	}
	_, ok = inner.(map[string]interface{})
	return ok
}

// isFingerprint reports whether v is exactly what redactValue makes.
func isFingerprint(v any) bool {
	m, _ := v.(map[string]any)
	inner, _ := m[redactedMarkerKey].(map[string]any)
	sum, err := hex.DecodeString(markerSHA(v))
	return len(m) == 1 && len(inner) == 1 && err == nil && len(sum) == sha256.Size
}

// redactValue builds the {"$redacted": {"sha256": "<hex>"}} marker for v.
// v is already decoded-generic (from Redact's own json.Unmarshal), so
// re-marshaling it is already canonical -- sorted object keys, no
// insignificant whitespace, the same convention core.ObservedHash uses.
func redactValue(salt []byte, v interface{}) (map[string]interface{}, error) {
	canon, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(salt)
	h.Write(canon)
	return map[string]interface{}{
		redactedMarkerKey: map[string]interface{}{
			"sha256": hex.EncodeToString(h.Sum(nil)),
		},
	}, nil
}
