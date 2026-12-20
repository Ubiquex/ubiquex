package resolver

import (
	"encoding/json"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
)

// ApplyOverrides merges every intent.Overrides entry into its target
// resource's own Config, by address, then clears Overrides. It runs before
// Resolve, so an override's value goes through the same $ref/$cross
// resolution as any other config value rather than patching a resolved
// result afterwards.
//
// An override lets the author of a stack pin a resolved attribute without
// rewriting the resource that produced it: `ubx render --sync-overrides`
// emits one per drifted top-level attribute, so an out-of-band change
// that was adopted stays adopted the next time the program runs.
//
// A no-op, allocating nothing, for a document with no overrides.
//
// An override naming another stack, naming no resource in this document,
// or not parsing as an address is a hard, named error. It is never
// ignored: a patch that silently fails to apply is a change the author
// believes is recorded and is not.
func ApplyOverrides(intent *IntentFile) error {
	if len(intent.Overrides) == 0 {
		return nil
	}

	byAddr := make(map[string]int, len(intent.Resources))
	for i, ri := range intent.Resources {
		byAddr[ri.Type+"."+ri.Name] = i
	}

	for _, ov := range intent.Overrides {
		addr, ok := core.ParseAddress(ov.Address)
		if !ok {
			return fmt.Errorf("override %q: not a valid <stack>.<type>.<name> address", ov.Address)
		}
		if addr.Stack != intent.Stack {
			return fmt.Errorf("override %q: targets stack %q, this document is stack %q -- an override can only target its own stack's resources", ov.Address, addr.Stack, intent.Stack)
		}
		idx, found := byAddr[addr.Type+"."+addr.Name]
		if !found {
			return fmt.Errorf("override %q: no such resource in this document", ov.Address)
		}

		var config map[string]json.RawMessage
		if err := json.Unmarshal(intent.Resources[idx].Config, &config); err != nil {
			return fmt.Errorf("override %q: decode existing config: %w", ov.Address, err)
		}
		if config == nil {
			config = map[string]json.RawMessage{}
		}
		for field, val := range ov.Config {
			config[field] = val
		}

		merged, err := json.Marshal(config)
		if err != nil {
			return fmt.Errorf("override %q: %w", ov.Address, err)
		}
		intent.Resources[idx].Config = merged
	}

	intent.Overrides = nil
	return nil
}
