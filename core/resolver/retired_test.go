package resolver

import (
	"errors"
	"strings"
	"testing"
)

// TestRefuseBlueprintContent covers every shape a pre-ADR 0008 producer
// wrote, and the shapes that must still pass. Each refusal must be
// ErrBlueprintContent, so callers and tests can tell it from a malformed
// document, and must name what to remove.
func TestRefuseBlueprintContent(t *testing.T) {
	const head = `"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": {"summary": "x"}`
	refused := []struct {
		name string
		doc  string
		want []string
	}{
		{
			name: "blueprint_calls",
			doc:  `{` + head + `, "resources": [], "blueprint_calls": [{"name": "ci", "source": "./bp", "args": {}}]}`,
			want: []string{"blueprint_calls", "Write the resources out directly"},
		},
		{
			name: "blueprint_outputs",
			doc:  `{` + head + `, "resources": [], "blueprint_outputs": {"vpc_id": "x"}}`,
			want: []string{"blueprint_outputs", "blueprintOutputs in TypeScript", "Remove that call"},
		},
		{
			name: "intent-level blueprint source",
			doc: `{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
				"intent": {"summary": "x", "sources": [{"kind": "blueprint", "ref": "ci:sha256:aaa"}]}, "resources": []}`,
			want: []string{`intent.sources carries a "blueprint" source`},
		},
		{
			name: "resource blueprint source, the push_blueprint_source shape",
			doc: `{` + head + `, "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {"name": "a"},
				"sources": [{"kind": "blueprint", "declared_source": "./bp"}]}]}`,
			want: []string{
				`resource fake_widget.a carries a "blueprint" source`,
				"push_blueprint_source",
				"pushBlueprintSource in TypeScript",
				"sdk.PushBlueprintSource in Go",
				"cannot complete with the blueprint's content hash",
				"Remove the push_blueprint_source call",
			},
		},
		{
			name: "data source blueprint source",
			doc: `{` + head + `, "resources": [], "data_sources": [{"type": "fake_lookup", "name": "d",
				"sources": [{"kind": "blueprint"}]}]}`,
			want: []string{`data source fake_lookup.d carries a "blueprint" source`},
		},
		{
			name: "for_each",
			doc:  `{` + head + `, "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {}, "for_each": ["x", "y"]}]}`,
			want: []string{"fake_widget.a has for_each or create_if"},
		},
		{
			name: "create_if",
			doc:  `{` + head + `, "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {}, "create_if": "true"}]}`,
			want: []string{"fake_widget.a has for_each or create_if"},
		},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			err := RefuseBlueprintContent([]byte(tc.doc))
			if !errors.Is(err, ErrBlueprintContent) {
				t.Fatalf("got %v, want ErrBlueprintContent", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "blueprints were removed in ADR 0008") {
				t.Errorf("message does not say blueprints were removed: %s", msg)
			}
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message is missing %q: %s", w, msg)
				}
			}
		})
	}

	passed := []struct {
		name string
		doc  string
	}{
		{"plain document", `{` + head + `, "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {"name": "a"}}]}`},
		{"empty blueprint fields", `{` + head + `, "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {}, "for_each": null, "create_if": ""}],
			"blueprint_calls": [], "blueprint_outputs": {}}`},
		{"other source kinds", `{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
			"intent": {"summary": "x", "sources": [{"kind": "promotion", "ref": "abc", "base": "staging"}]},
			"resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {}, "sources": [{"kind": "manual_edit"}]}]}`},
		// Not this function's question: the caller's own decode reports it.
		{"malformed JSON", `{"schema_version": `},
	}
	for _, tc := range passed {
		t.Run(tc.name, func(t *testing.T) {
			if err := RefuseBlueprintContent([]byte(tc.doc)); err != nil {
				t.Fatalf("refused a document with no blueprint content: %v", err)
			}
		})
	}
}
