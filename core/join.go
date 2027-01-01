package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// JoinMarkerKey is the key of a text that is put together from parts, without
// anything in between (UBI-429): {"$join": ["serviceAccount:", {"$computed": ...}]}.
// In an intent the parts are texts, $ref and $cross. In a proposal they are texts
// and at least one $computed, because what is known at the plan is a text there.
const JoinMarkerKey = "$join"

// JoinParts is what is in v, if it is a $join as a proposal can have it.
func JoinParts(v any) (parts []any, ok bool) {
	m, _ := v.(map[string]any)
	list, _ := m[JoinMarkerKey].([]any)
	if len(m) != 1 || len(list) == 0 {
		return nil, false
	}
	for _, part := range list {
		if _, is := part.(string); !is && computedSource(part) == "" {
			return nil, false
		}
	}
	return list, true
}

// joinedParts is JoinParts, or what a $join of an intent has.
func joinedParts(v map[string]any) (parts []any, ok bool) {
	parts, ok = v[JoinMarkerKey].([]any)
	return parts, ok && len(v) == 1 && len(parts) > 0
}

// computedSource is what v is from, if it is a $computed marker, or "".
func computedSource(v any) string {
	m, _ := v.(map[string]any)
	inner, _ := m[ComputedMarkerKey].(map[string]any)
	from, _ := inner["from"].(string)
	if len(m) != 1 || len(inner) != 1 {
		return ""
	}
	return from
}

// TextOf is v as a part of a text: a text itself, or a number or a boolean as JSON
// has it. Nothing else can be one.
func TextOf(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, true
	case json.Number:
		return t.String(), true
	case bool:
		return strconv.FormatBool(t), true
	}
	return "", false
}

// Join puts parts together. It is a text, or a $join if one of them is a marker,
// and then texts that stand side by side are one. ok is false if one of them can't
// be a part of a text.
func Join(parts []any) (joined any, ok bool) {
	var out []any
	marked := false
	for _, part := range parts {
		if m, is := part.(map[string]any); is && (computedSource(m) != "" || len(m) == 1 && m["$ref"] != nil) {
			out, marked = append(out, part), true
			continue
		}
		text, is := TextOf(part)
		if !is {
			return nil, false
		}
		if n := len(out); n > 0 {
			if before, is := out[n-1].(string); is {
				out[n-1] = before + text
				continue
			}
		}
		if text != "" {
			out = append(out, text)
		}
	}
	switch {
	case marked:
		return map[string]any{JoinMarkerKey: out}, true
	case len(out) == 0:
		return "", true
	}
	return out[0], true
}

// RenderJoin is v, a $join of a proposal, in one line: the texts in quotes, as every
// text on the page is, and what is not known yet outside of them. So a text
// can't look like a part that ubx puts there.
func RenderJoin(v any) (line string, ok bool) {
	return renderJoin(v, ", known after that is applied")
}

func renderJoin(v any, says string) (string, bool) {
	parts, ok := JoinParts(v)
	if !ok {
		return "", false
	}
	out := make([]string, len(parts))
	for i, part := range parts {
		if text, is := part.(string); is {
			out[i] = quoteForDisplay(text)
		} else {
			out[i] = "<" + renderSource(computedSource(part)) + says + ">"
		}
	}
	return strings.Join(out, " + "), true
}

// joinsIn is a line for each $join in v, but not for v itself.
func joinsIn(v any) []string {
	var out []string
	EachSource(v, "", func(at string, join any) {
		if line, ok := RenderJoin(join); ok && at != "" {
			out = append(out, renderKeys(at)+" in it is "+line)
		}
	})
	slices.Sort(out)
	return out
}

// SourceText is how a Reference names where a value is from: the attribute, or for
// a $join all of it, as JSON.
func SourceText(marker any) (string, error) {
	if from := computedSource(marker); from != "" {
		return from, nil
	}
	if _, ok := JoinParts(marker); !ok {
		return "", fmt.Errorf("%v is not where a value is from", marker)
	}
	raw, err := CanonicalJSON(marker)
	return string(raw), err
}

// sourceMarker is the marker that SourceText made source from.
func sourceMarker(source string) any {
	if strings.HasPrefix(source, "{") {
		if v, err := DecodeEmbedded(source); err == nil {
			if _, ok := JoinParts(v); ok {
				return v
			}
		}
	}
	return computedMarker(source)
}
