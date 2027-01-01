package core

import (
	"encoding/json"
	"strings"
)

// What stands for a value is JSON in a proposal, {"$secret": {"name": "..."}}, and words
// for a person: <the secret db_password>. A text is always in quotes, so nothing
// that an author or a provider wrote can look like them (UBI-431).

const (
	knownLater   = ", known after that is applied"
	notShown     = "<sensitive, not shown>"
	notKeptValue = "<a value that ubx did not keep>"
)

// MarkerText is v in words, if v is one of ubx's markers.
func MarkerText(v any) (words string, ok bool) {
	if from := computedSource(v); from != "" {
		return "<" + renderSource(from) + knownLater + ">", true
	}
	if name, is := SecretName(v); is {
		return "<the secret " + renderHeaderValue(name) + ">", true
	}
	if line, is := renderJoin(v, knownLater); is {
		return line, true
	}
	if m, _ := v.(map[string]any); len(m) == 1 {
		if isRedactedMarker(m) {
			return notShown, true
		}
		if m["$ephemeral"] == true {
			return notKeptValue, true
		}
	}
	return "", false
}

// ValueText is v for a person: JSON, and in words each marker in it. A text that has
// JSON with a marker in it is that JSON, because that is what is written again when
// the value is known.
func ValueText(v any) string {
	text, _ := valueText(v)
	return text
}

// RawText is ValueText of raw.
func RawText(raw json.RawMessage) string {
	v, err := DecodeEmbedded(string(raw))
	if err != nil {
		return escapeNonPrintable(string(raw))
	}
	return ValueText(v)
}

// valueText is ValueText, and whether there are words in it.
func valueText(v any) (text string, words bool) {
	if line, ok := MarkerText(v); ok {
		return line, true
	}
	var b strings.Builder
	switch t := v.(type) {
	case inWords:
		return string(t), true
	case map[string]any:
		b.WriteByte('{')
		for i, k := range sortedKeys(t) {
			if i > 0 {
				b.WriteByte(',')
			}
			el, in := valueText(t[k])
			b.WriteString(jsonText(k) + ":" + el)
			words = words || in
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, el := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			line, in := valueText(el)
			b.WriteString(line)
			words = words || in
		}
		b.WriteByte(']')
	case string:
		if doc, ok := markedDocument(t); ok {
			text, _ := valueText(doc)
			return "<the JSON text " + text + ">", true
		}
	}
	if !words {
		return jsonText(v), false
	}
	return b.String(), true
}

// inWords is a text of ubx's own in the place of a value.
type inWords string

// markedDocument is the JSON in text, if FillComputed puts something into it.
func markedDocument(text string) (doc any, ok bool) {
	if !strings.Contains(text, ComputedMarkerKey) {
		return nil, false
	}
	doc, err := DecodeEmbedded(text)
	return doc, err == nil && len(ComputedFrom(doc)) > 0
}

func jsonText(v any) string {
	b, err := CanonicalJSON(v)
	if err != nil {
		// Unreachable for content that already hashed, since Hash runs the
		// same canonicalisation first. Rendered rather than dropped all the
		// same, so a failure here can never make a value disappear.
		return "(unrenderable: " + escapeNonPrintable(err.Error()) + ")"
	}
	return escapeNonPrintable(string(b))
}
