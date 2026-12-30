package pyeval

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
// itself -- mirrors tseval's and goeval's own stampDocumentSource
// exactly (same "document" kind, same Go-side-only hashing boundary,
// same additive-not-overwriting behavior); duplicated rather than
// shared for the same small-and-language-agnostic reasoning goeval's
// own provenance.go doc comment gives -- this is the third copy, and
// the real trigger to extract a shared package, deferred as a real,
// named follow-up rather than done reflexively mid-arc.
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
		return nil, fmt.Errorf("pyeval: stamp source: read entry file: %w", err)
	}
	sum := sha256.Sum256(data)
	source := map[string]interface{}{
		"kind":         "document",
		"ref":          entryFile,
		"content_hash": "sha256:" + hex.EncodeToString(sum[:]),
	}

	var generic map[string]interface{}
	if err := decimal.Unmarshal(raw, &generic); err != nil {
		return nil, fmt.Errorf("pyeval: stamp source: decode evaluated output: %w", err)
	}
	intentObj, ok := generic["intent"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("pyeval: stamp source: evaluated output has no intent object")
	}
	existing, _ := intentObj["sources"].([]interface{})
	intentObj["sources"] = append(existing, source)
	generic["intent"] = intentObj

	stamped, err := json.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("pyeval: stamp source: re-encode: %w", err)
	}
	return stamped, nil
}
