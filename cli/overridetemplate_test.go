package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestRenderOverride_Numbers: a program that takes a drift over has the number
// that was found, also where a float64 or an int of its language has no room for
// it (UBI-414).
func TestRenderOverride_Numbers(t *testing.T) {
	fields := []DriftedField{{Path: "n", After: json.RawMessage(`[0.10, 1099e-2, -5.0, 18446744073709551618, 0.12345678901234567890123, {"a": 1e30}]`)}}
	for medium, want := range map[string]string{
		"go": `"n": []any{0.1, 10.99, -5, json.Number("18446744073709551618"), json.Number("0.12345678901234567890123"), map[string]any{"a": 1e+30}},`,
		"py": `"n": [0.1, 10.99, -5, 18446744073709551618, 0.12345678901234567890123, {"a": 1e+30}],`,
		"ts": `"n": [0.10,1099e-2,-5.0,18446744073709551618,0.12345678901234567890123,{"a":1e30}],`,
	} {
		got, err := renderOverrideStatement(medium, core.Address{Stack: "payments", Type: "fake_gauge", Name: "b"}, fields)
		if err != nil || !strings.Contains(got, want) {
			t.Errorf("%s: %v\n%s\nwants %s", medium, err, got, want)
		}
	}
}
