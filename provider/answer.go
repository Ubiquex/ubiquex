package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// AnswerError is for a provider that made a change, without an error, and gave a
// state back that can't be recorded (ADR 0022). The change was made all the same.
type AnswerError struct {
	// Err says which attribute it is and why. It has nothing of a value in it,
	// because it goes into the ledger and the value can be a secret.
	Err error
	// Read is the attributes that can be read, by their names, as the provider
	// returned them.
	Read map[string]json.RawMessage
}

func (e *AnswerError) Error() string { return e.Err.Error() }

func (e *AnswerError) Unwrap() error { return e.Err }

// maxNesting is how deep a value can go. encoding/json gives up at 10,000, and the
// value is inside of others when it is recorded and shown.
const maxNesting = 1000

var errNestedTooDeep = fmt.Errorf("it goes more than %d levels deep", maxNesting)

// decodeAnswer reads what a provider answered to a change. Its error is an
// *AnswerError.
func decodeAnswer(block Block, wire, text []byte) (json.RawMessage, error) {
	state, err := recordable(func() (json.RawMessage, error) { return decodeDynamicValue(block, wire, text) })
	if err == nil {
		return state, nil
	}
	read, unread := decodeEach(block, wire, text)
	why := innermost(err)
	if names := slices.Sorted(maps.Keys(unread)); len(names) > 0 {
		var parts []string
		for _, name := range names[:min(len(names), maxNamed)] {
			parts = append(parts, fmt.Sprintf("the attribute %q: %v", name, innermost(unread[name])))
		}
		if more := len(names) - maxNamed; more > 0 {
			parts = append(parts, fmt.Sprintf("and %d more attributes", more))
		}
		why = errors.New(strings.Join(parts, "; "))
	}
	return nil, &AnswerError{Err: why, Read: read}
}

// maxNamed is how many attributes a reason names.
const maxNamed = 5

// recordable is what decode returns, if it can be in an entry of the ledger.
func recordable(decode func() (json.RawMessage, error)) (raw json.RawMessage, err error) {
	defer func() {
		if recover() != nil {
			raw, err = nil, errors.New("ubx has no form for this value")
		}
	}()
	if raw, err = decode(); err != nil || len(raw) == 0 {
		return raw, err
	}
	const around = 10000 - maxNesting
	if !json.Valid(slices.Concat(bytes.Repeat([]byte("["), around), raw, bytes.Repeat([]byte("]"), around))) {
		return nil, errNestedTooDeep
	}
	return raw, nil
}

// decodeEach reads each attribute on its own.
func decodeEach(block Block, wire, text []byte) (read map[string]json.RawMessage, unread map[string]error) {
	read, unread = map[string]json.RawMessage{}, map[string]error{}
	take := func(name string, decode func() (json.RawMessage, error)) {
		if raw, err := recordable(decode); err != nil {
			unread[name] = err
		} else {
			read[name] = raw
		}
	}
	if len(wire) > 0 {
		ty, err := blockObjectType(block)
		if err != nil {
			return read, unread
		}
		var attributes map[string]msgpack.RawMessage
		if err := msgpack.Unmarshal(wire, &attributes); err != nil {
			return read, unread
		}
		for name, raw := range attributes {
			if !ty.HasAttribute(name) {
				continue
			}
			if len(raw) == 0 { // what msgpack makes of nil
				raw = msgpack.RawMessage{msgpcode.Nil}
			}
			take(name, func() (json.RawMessage, error) { return decodeOne(raw, ty.AttributeType(name)) })
		}
		return read, unread
	}
	var attributes map[string]json.RawMessage
	if json.Unmarshal(text, &attributes) != nil {
		return read, unread
	}
	for name, raw := range attributes {
		take(name, func() (json.RawMessage, error) {
			var v any
			return raw, decimal.Unmarshal(raw, &v)
		})
	}
	return read, unread
}

func decodeOne(wire []byte, ty cty.Type) (json.RawMessage, error) {
	val, err := readWire(wire, ty)
	if err != nil {
		return nil, err
	}
	return ctyjson.Marshal(val, val.Type())
}

// innermost is what went wrong without where. The keys on the way there can be
// those of a map, which a provider makes up as it makes up a value.
func innermost(err error) error {
	for {
		in := errors.Unwrap(err)
		if in == nil {
			return err
		}
		err = in
	}
}
