package goeval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// stampDocumentSource injects one intent.sources entry into raw
// (already-evaluated, unstamped) intent/v1 JSON, naming entryFile
// itself: {"kind": "document", "ref": "<entryFile, exactly as given>",
// "content_hash": "sha256:<hex of the RAW entry file's own bytes>"} --
// mirrors tseval's own stampDocumentSource exactly (same "document"
// kind, same Go-side-only hashing boundary, same additive-not-
// overwriting behavior); duplicated rather than shared because it is
// small, language-agnostic, and UBI-36 (Python) would make a third copy
// the real trigger for extracting a shared package, not this one.
//
// Ref is entryFile verbatim (UBI-60) -- was filepath.Base(entryFile)
// (basename only) through UBI-55, which made an SDK-authored source
// impossible for `ubx promote` to ever relocate, even from the exact
// same working directory: any entry file outside the CWD itself lost
// its own directory entirely, unlike a .md/.d2 "document" source, whose
// Ref is always the path exactly as the caller typed it. Storing the
// identical convention here is what makes `ubx promote` reusable
// unchanged across all three "document" shapes (UBI-60, ubiquex-knowledge/docs/engine/schema.md's
// own "Amendment: promotion evidence").
func stampDocumentSource(raw []byte, entryFile string) ([]byte, error) {
	data, err := os.ReadFile(entryFile)
	if err != nil {
		return nil, fmt.Errorf("goeval: stamp source: read entry file: %w", err)
	}
	sum := sha256.Sum256(data)
	source := map[string]interface{}{
		"kind":         "document",
		"ref":          entryFile,
		"content_hash": "sha256:" + hex.EncodeToString(sum[:]),
	}

	var generic map[string]interface{}
	if err := decimal.Unmarshal(raw, &generic); err != nil {
		return nil, fmt.Errorf("goeval: stamp source: decode evaluated output: %w", err)
	}
	intentObj, ok := generic["intent"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("goeval: stamp source: evaluated output has no intent object")
	}
	existing, _ := intentObj["sources"].([]interface{})
	intentObj["sources"] = append(existing, source)
	generic["intent"] = intentObj

	stamped, err := json.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("goeval: stamp source: re-encode: %w", err)
	}
	return stamped, nil
}
