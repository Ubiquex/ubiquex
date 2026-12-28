package cli

import (
	"context"
	"encoding/json"

	"github.com/ubiquex/ubiquex/core"
)

// DriftedField is one attribute that differs between a resource's own
// last-recorded ledger state and its live, freshly-scanned state -- the
// exact (path, before, after) triple core.DiffAttributes/
// core.FilterNormalizationNoise already compute, unmodified: never
// re-serialized into a display string here, since render's own
// prose and render --sync-overrides' own per-medium override-statement
// templating each need a different rendering of the identical fact.
type DriftedField struct {
	Path   string
	Before json.RawMessage
	After  json.RawMessage
}

// DriftedResource is one live resource whose current state differs from
// its last-recorded ledger state, plus every field that differs.
// Observed is the resource's own FULL live-observed state (core.ScanResult.
// Observed) -- render --sync-overrides needs it, not just Fields' own
// per-path diff: resolver.Override.Config keys are TOP-LEVEL wire
// attribute names only, never a dot-path (its own doc comment), so a
// drifted NESTED path (e.g. "tags.mutated") must override its whole
// CONTAINING top-level attribute's own complete current value ("tags" in
// full), which only Observed -- not the partial before/after diff --
// actually carries.
type DriftedResource struct {
	Address  core.Address
	Fields   []DriftedField
	Observed json.RawMessage
}

// scanDrift walks fleet via core.RunScan, core.DiffAttributes and
// core.FilterNormalizationNoise, as `ubx scan` does -- never a second,
// competing drift algorithm -- and returns every resource that came back
// core.ScanDrifted, plus its own per-field diff. A resource that's
// clean, unreadable, or has no recorded lookup key is silently skipped,
// never an error: a fleet with SOME resources ubx currently can't read
// shouldn't block rendering or override-generation for the ones it CAN.
// Mirrors runScanFleet's own single-provider/multi-provider branching
// exactly (cli/scanfleet.go), so a real user's own [thirdparty_providers]
// config works here identically to how it already does for `ubx scan`.
func scanDrift(ctx context.Context, ledger *core.Ledger, cfg *Config, providerPath, source, providerVersion, providerConfig string, fleet []core.FleetEntry) ([]DriftedResource, error) {
	salt, err := ledger.Salt()
	if err != nil {
		return nil, err
	}

	readers, err := commandReaders(ctx, withProviderFlags(cfg, providerPath, source, providerVersion), salt, newStackSecrets(cfg, envSecrets{}), providerConfig)
	if err != nil {
		return nil, err
	}
	defer readers.Close()

	var drifted []DriftedResource
	for _, e := range fleet {
		if len(e.Lookup) == 0 {
			continue
		}
		prov, err := readers.forRecorded(ctx, e.Address, e.Provider)
		if err != nil {
			continue
		}
		res, err := core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
			Address:        e.Address,
			ProviderConfig: prov.Config,
			CurrentState:   e.Lookup,
			ProviderSource: prov.Source,
		})
		if err != nil || res.Outcome != core.ScanDrifted {
			continue
		}
		before, after, err := core.DiffAttributes(res.PreviousState, res.Observed)
		if err != nil {
			continue
		}
		before, after = core.FilterNormalizationNoise(before, after, res.ResourceSchema)
		var fields []DriftedField
		for _, path := range sortedAttributePaths(before, after) {
			fields = append(fields, DriftedField{Path: path, Before: before[path], After: after[path]})
		}
		if len(fields) > 0 {
			drifted = append(drifted, DriftedResource{Address: e.Address, Fields: fields, Observed: res.Observed})
		}
	}
	return drifted, nil
}
