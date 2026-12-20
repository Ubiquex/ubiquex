package tseval

import (
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core/resolver"
)

// TestValidateIntentShape_RefusesABlueprintSource: a program that still
// calls push_blueprint_source produces a resource-level "blueprint"
// source. The evaluator refuses it by name, before the strict decode and
// before the document reaches anything that hashes or writes it.
func TestValidateIntentShape_RefusesABlueprintSource(t *testing.T) {
	doc := []byte(`{
		"schema_version": 1,
		"kind": "ubx:intent/v1",
		"stack": "payments",
		"intent": {"summary": "a program that still calls push_blueprint_source"},
		"resources": [{"type": "fake_widget", "name": "primary", "op": "create", "config": {"name": "x"},
			"sources": [{"kind": "blueprint", "declared_source": "./blueprints/ci"}]}]
	}`)
	err := validateIntentShape(doc)
	if !errors.Is(err, resolver.ErrBlueprintContent) {
		t.Fatalf("got %v, want resolver.ErrBlueprintContent", err)
	}
	if !strings.HasPrefix(err.Error(), "tseval: ") || !strings.Contains(err.Error(), "push_blueprint_source") {
		t.Fatalf("the refusal does not name the evaluator and the call: %v", err)
	}
	if strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("refused as a malformed document rather than by name: %v", err)
	}
}

// TestValidateIntentShape_RefusesBlueprintOutputs: the outputs function
// was the other SDK call that only a blueprint could use.
func TestValidateIntentShape_RefusesBlueprintOutputs(t *testing.T) {
	doc := []byte(`{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
		"intent": {"summary": "x"}, "resources": [], "blueprint_outputs": {"vpc_id": "vpc-1"}}`)
	if err := validateIntentShape(doc); !errors.Is(err, resolver.ErrBlueprintContent) {
		t.Fatalf("got %v, want resolver.ErrBlueprintContent", err)
	}
}
