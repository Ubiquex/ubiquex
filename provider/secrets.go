package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Secrets holds the sensitive attribute values that have passed through
// one provider, so that they can be taken out of what the provider says
// when it fails (UBI-349). A provider's error can quote what it was sent,
// and an apply's errors are recorded in the ledger, where `ubx why` and
// the why tool show them. Values are kept in memory only.
//
// It finds a value it has seen, as it was sent or in one of the encodings
// forms lists. It cannot find one the provider made itself, changed or cut
// short, nor the value of an attribute that neither the schema nor
// SensitiveOverrides calls sensitive.
type Secrets struct {
	mu    sync.Mutex
	forms map[string]bool

	declared map[string]string // by name, see Declare
	byPrint  map[string]any    // by fingerprint, see Restore
	read     map[place]any     // see Read
}

// SecretMark stands in an error where a sensitive value was.
const SecretMark = "(sensitive value)"

// Learn remembers the sensitive values in state, a JSON object shaped by
// block, and the fingerprints that salt gives them. What counts as sensitive
// is what Redact redacts. A state that is not such an object holds none that
// could be sent.
func (s *Secrets) Learn(source, typeName string, block Block, salt []byte, state json.RawMessage) {
	redacted, err := Redact(source, typeName, block, salt, state)
	if err != nil {
		return
	}
	var plain, after any
	if decodeNumbers(state, &plain) != nil || decodeNumbers(redacted, &after) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hidden(plain, after, func(value any, sha string) {
		if s.byPrint == nil {
			s.byPrint = map[string]any{}
		}
		s.byPrint[sha] = value
		s.learn(value)
	})
}

// learn remembers what is in value. s.mu is held.
func (s *Secrets) learn(value any) {
	if s.forms == nil {
		s.forms = map[string]bool{}
	}
	var values []string
	leaves(value, &values)
	for _, v := range values {
		for _, f := range encodedForms(v) {
			s.forms[f] = true
		}
	}
}

// Clean is err without the values Learn has seen. It still is what err is
// to errors.Is and errors.As.
func (s *Secrets) Clean(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean := s.clean(msg); clean != msg {
		return &cleanedError{msg: clean, err: err}
	}
	return err
}

type cleanedError struct {
	msg string
	err error
}

func (e *cleanedError) Error() string { return e.msg }
func (e *cleanedError) Unwrap() error { return e.err }

// shortSecret is the length below which a value is replaced only where it
// stands alone. A password of "a" would otherwise take every a out of the
// message, and say nothing about which one it was.
const shortSecret = 4

func (s *Secrets) clean(msg string) string {
	s.mu.Lock()
	forms := make([]string, 0, len(s.forms))
	for f := range s.forms {
		if strings.Contains(msg, f) {
			forms = append(forms, f)
		}
	}
	s.mu.Unlock()
	if len(forms) == 0 {
		return msg
	}
	// Longest first, so a value that holds another goes whole.
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	var out strings.Builder
next:
	for i := 0; i < len(msg); {
		for _, f := range forms {
			if strings.HasPrefix(msg[i:], f) && (len(f) >= shortSecret || standsAlone(msg, i, i+len(f))) {
				out.WriteString(SecretMark)
				i += len(f)
				continue next
			}
		}
		out.WriteByte(msg[i])
		i++
	}
	return out.String()
}

func standsAlone(msg string, from, to int) bool {
	before, _ := utf8.DecodeLastRuneInString(msg[:from])
	after, _ := utf8.DecodeRuneInString(msg[to:])
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	return !word(before) && !word(after)
}

func decodeNumbers(raw json.RawMessage, out *any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

// hidden calls found for each part of plain that lies where after holds a
// fingerprint and plain does not hold one already.
func hidden(plain, after any, found func(value any, sha string)) {
	if isRedactedMarker(after) {
		if !isRedactedMarker(plain) {
			found(plain, markerSHA(after))
		}
		return
	}
	switch p := plain.(type) {
	case map[string]any:
		if a, ok := after.(map[string]any); ok {
			for k, v := range p {
				hidden(v, a[k], found)
			}
		}
	case []any:
		if a, ok := after.([]any); ok && len(a) == len(p) {
			for i, v := range p {
				hidden(v, a[i], found)
			}
		}
	}
}

// leaves collects every string and number in v. A boolean is no secret
// that a message could be searched for. A string of several lines, such as
// a private key, also counts line by line, and one that is JSON also counts
// leaf by leaf, since an error may quote only a part.
func leaves(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return
		}
		*out = append(*out, t)
		if lines := strings.Split(t, "\n"); len(lines) > 1 {
			for _, l := range lines {
				if l = strings.TrimSpace(l); len(l) >= shortSecret {
					*out = append(*out, l)
				}
			}
		}
		if s := strings.TrimSpace(t); s[0] == '{' || s[0] == '[' {
			var inner any
			if decodeNumbers(json.RawMessage(s), &inner) == nil {
				var parts []string
				leaves(inner, &parts)
				for _, p := range parts {
					if len(p) >= shortSecret {
						*out = append(*out, p)
					}
				}
			}
		}
	case json.Number:
		*out = append(*out, t.String())
	case map[string]any:
		for _, el := range t {
			leaves(el, out)
		}
	case []any:
		for _, el := range t {
			leaves(el, out)
		}
	}
}

// encodedForms is v and the ways an error message writes a string: quoted
// as Go or JSON quotes it, escaped for a URL, and in base64.
func encodedForms(v string) []string {
	inner := func(quoted string) string { return strings.TrimSuffix(strings.TrimPrefix(quoted, `"`), `"`) }
	forms := []string{v, inner(strconv.Quote(v)), inner(strconv.QuoteToASCII(v)), url.QueryEscape(v), url.PathEscape(v)}
	if b, err := json.Marshal(v); err == nil {
		forms = append(forms, inner(string(b)))
	}
	var plain bytes.Buffer
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		forms = append(forms, inner(strings.TrimSpace(plain.String())))
	}
	if len(v) >= shortSecret {
		for _, e := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			forms = append(forms, e.EncodeToString([]byte(v)))
		}
	}
	return forms
}
