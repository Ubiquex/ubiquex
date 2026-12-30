package core

import (
	"encoding/json"
	"fmt"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// ObservedHash computes a stable content fingerprint of a provider's
// ReadResource result: SHA-256 of canonical (sorted-key) JSON.
//
// This is deliberately NOT the same pipeline as Hash (proposal hashing): it has
// no prefix, and it is how a state that was read is compared with one that was
// recorded. A number has its one form in both (internal/decimal), so 0.50 is no
// drift from 0.5, and two integers that a float64 can't tell apart are two.
func ObservedHash(state json.RawMessage) (string, error) {
	var generic interface{}
	if err := decimal.Unmarshal(state, &generic); err != nil {
		return "", fmt.Errorf("observed state: %w", err)
	}
	canon, err := json.Marshal(generic) // encoding/json sorts map keys at every level
	if err != nil {
		return "", fmt.Errorf("observed state: %w", err)
	}
	return sha256Hex(canon), nil
}
