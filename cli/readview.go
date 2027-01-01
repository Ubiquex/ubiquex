package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/decimal"
)

// How the terminal prints the attributes of a change, and its counts.

// deltaCounts renders the three counts in the receipt's own compact
// form, "+1 ~0 -0".
func deltaCounts(st *styler, creates, modifies, destroys int64) string {
	return fmt.Sprintf("%s %s %s",
		st.Green(fmt.Sprintf("+%d", creates)),
		st.Yellow(fmt.Sprintf("~%d", modifies)),
		st.Red(fmt.Sprintf("-%d", destroys)))
}

// flattenAttrs turns a nested config map into a dotted, one line per
// leaf form: tags.env: "prod", never a nested JSON block.
//
// The receipt used to open a brace for any object-valued attribute, so a
// resource with three tags cost six lines and a reader had to track
// indentation to know which key they were under.
//
// Values are rendered as compact JSON so a string keeps its quotes and a
// number does not gain any: the quoting is what tells a reader which is
// which.
func flattenAttrs(prefix string, v any, out map[string]string) {
	if name, ok := core.SecretName(v); ok {
		out[prefix] = "$secret:" + name
		return
	}
	if line, ok := core.RenderJoin(v); ok {
		out[prefix] = line
		return
	}
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			out[prefix] = "{}"
			return
		}
		for k, sub := range t {
			flattenAttrs(attrpath.Join(prefix, k), sub, out)
		}
	case []any:
		if len(t) == 0 {
			out[prefix] = "[]"
			return
		}
		for i, sub := range t {
			flattenAttrs(fmt.Sprintf("%s[%d]", prefix, i), sub, out)
		}
	default:
		out[prefix] = compactJSON(v)
	}
}

// sortedFlatKeys returns a flattened map's keys in a stable order, so
// two runs of the same command never differ.
func sortedFlatKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// writeAttrs prints one flattened attribute per line, in the ratified
// palette, at the given indent.
func writeAttrs(w io.Writer, st *styler, indent string, attrs map[string]string) {
	for _, k := range sortedFlatKeys(attrs) {
		fmt.Fprintf(w, "%s%s\n", indent, st.Attr(k, attrs[k]))
	}
}

// compactJSON renders one leaf value the way a reader expects to see it:
// a string keeps its quotes, everything else does not. Marshaling rather
// than fmt.Sprint, so a string containing a quote or a newline comes out
// escaped instead of breaking the line it is on.
func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// flattenRaw is flattenAttrs over raw JSON, the shape most callers
// actually hold. Unparseable JSON is surfaced verbatim under its own
// key rather than dropped. A number keeps all its digits.
func flattenRaw(prefix string, raw []byte, out map[string]string) {
	v, err := core.DecodeEmbedded(string(raw))
	if err != nil {
		out[prefix] = strings.TrimSpace(string(raw))
		return
	}
	flattenAttrs(prefix, v, out)
}

// sortedRawKeys is the stable iteration order the attribute renderers
// use over a raw-JSON config map.
func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// renderConfigAttr prints one config attribute, choosing between the two
// forms that matter.
//
// Nested objects and arrays flatten to a dotted form, one leaf per
// line, which is what makes three tags three lines instead of six.
//
// A STRING value does not, and that distinction is the whole reason this
// function exists rather than a bare call to flattenRaw. A real IAM or
// trust policy arrives as a string that itself contains JSON, and
// ubiquex-knowledge/records/retired/cli-output-spec.md requires those render as a formatted, readable
// block, never as an escaped single-line string. Flattening treated such
// a value as an ordinary scalar and printed
// name: "{\"Version\":\"2012-10-17\",...}", which is precisely the shape
// the spec forbids and the thing a reviewer most needs to be able to
// read. formatConfigValueV2 already knew how to decode and pretty-print
// it, so strings defer to it.
//
// A resolved $computed marker is a third case formatConfigValueV2 owns,
// rendering the friendly $ref:<address> notation.
func renderConfigAttr(w io.Writer, st *styler, indent, key string, raw []byte) {
	val := formatConfigValueV2(indent, raw)
	if strings.HasPrefix(strings.TrimSpace(val), "$ref:") {
		fmt.Fprintf(w, "%s%s\n", indent, st.Attr(key, strings.TrimSpace(val)))
		return
	}
	var probe any
	if err := decimal.Unmarshal(raw, &probe); err == nil {
		switch probe.(type) {
		case map[string]any, []any:
			flat := map[string]string{}
			flattenRaw(key, raw, flat)
			writeAttrs(w, st, indent, flat)
			return
		}
	}
	if strings.Contains(val, "\n") {
		fmt.Fprintf(w, "%s%s\n%s%s\n", indent, st.Yellow(key)+":", indent, st.Red(val))
		return
	}
	fmt.Fprintf(w, "%s%s\n", indent, st.Attr(key, val))
}
