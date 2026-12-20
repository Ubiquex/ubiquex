package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrBlueprintContent means a document still carries something only a
// blueprint ever produced. Blueprints were removed (ADR 0008), so nothing
// in ubx can expand a blueprint call or complete a blueprint source any
// more, and a document that carries one is refused rather than resolved
// without it.
var ErrBlueprintContent = errors.New("blueprints were removed in ADR 0008")

// RefuseBlueprintContent refuses an intent/v1 document that still carries
// blueprint content. It reads the raw bytes, before they are decoded into
// an IntentFile, because IntentFile no longer has fields for any of it:
// decoded leniently, a blueprint call would vanish and its resources with
// it, and the proposal would say less than the author wrote.
//
// Every path that turns a document into a proposal calls it first: the
// three evaluators on a program's output, and `ubx resolve`, `ubx plan`
// and the MCP plan tool on a hand-written file. It runs before anything
// is hashed or written.
//
// A "blueprint" source is refused wherever it appears. An SDK program
// writes one when it calls push_blueprint_source, and before ADR 0008 ubx
// completed it with the blueprint's content hash. Nothing completes it
// now, so recording it would assert an origin the ledger cannot verify,
// and dropping it would record that the code came from nowhere. Ledger
// entries that already carry a blueprint source are history and still
// read and verify; this refuses only new ones.
func RefuseBlueprintContent(raw []byte) error {
	var doc struct {
		BlueprintCalls   json.RawMessage `json:"blueprint_calls"`
		BlueprintOutputs json.RawMessage `json:"blueprint_outputs"`
		Intent           struct {
			Sources []sourceKind `json:"sources"`
		} `json:"intent"`
		Resources []struct {
			Type     string          `json:"type"`
			Name     string          `json:"name"`
			ForEach  json.RawMessage `json:"for_each"`
			CreateIf json.RawMessage `json:"create_if"`
			Sources  []sourceKind    `json:"sources"`
		} `json:"resources"`
		DataSources []struct {
			Type    string       `json:"type"`
			Name    string       `json:"name"`
			Sources []sourceKind `json:"sources"`
		} `json:"data_sources"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Not this function's question. The caller's own decode reports a
		// malformed document with its own context.
		return nil
	}

	if present(doc.BlueprintCalls) {
		return fmt.Errorf("%w: this document names blueprint_calls, and ubx no longer expands a blueprint call. Write the resources out directly", ErrBlueprintContent)
	}
	if present(doc.BlueprintOutputs) {
		return fmt.Errorf("%w: this document carries blueprint_outputs, which an SDK program writes when it calls the blueprint outputs function "+
			"(blueprint_outputs in Python, blueprintOutputs in TypeScript). Remove that call from the program", ErrBlueprintContent)
	}
	if hasBlueprintSource(doc.Intent.Sources) {
		return fmt.Errorf("%w: this document's intent.sources carries a \"blueprint\" source, and ubx will not record a blueprint source. Remove it", ErrBlueprintContent)
	}
	for _, r := range doc.Resources {
		if present(r.ForEach) || present(r.CreateIf) {
			return fmt.Errorf("%w: resource %s.%s has for_each or create_if, which only `ubx blueprint build` ever wrote. Write each resource out directly", ErrBlueprintContent, r.Type, r.Name)
		}
		if hasBlueprintSource(r.Sources) {
			return blueprintSourceError("resource", r.Type, r.Name)
		}
	}
	for _, d := range doc.DataSources {
		if hasBlueprintSource(d.Sources) {
			return blueprintSourceError("data source", d.Type, d.Name)
		}
	}
	return nil
}

// sourceKind is the one field of a core.IntentSource this check reads.
type sourceKind struct {
	Kind string `json:"kind"`
}

func hasBlueprintSource(sources []sourceKind) bool {
	for _, s := range sources {
		if s.Kind == "blueprint" {
			return true
		}
	}
	return false
}

// present reports whether a raw field was set to something other than
// null or an empty value.
func present(v json.RawMessage) bool {
	switch string(v) {
	case "", "null", "[]", "{}", `""`:
		return false
	}
	return true
}

func blueprintSourceError(what, typ, name string) error {
	return fmt.Errorf("%w: %s %s.%s carries a \"blueprint\" source, which an SDK program writes when it calls push_blueprint_source "+
		"(pushBlueprintSource in TypeScript, sdk.PushBlueprintSource in Go). "+
		"ubx will not record a blueprint source it cannot complete with the blueprint's content hash. "+
		"Remove the push_blueprint_source call from the program", ErrBlueprintContent, what, typ, name)
}
