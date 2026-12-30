// Package decimal has the one form of a number, and reads JSON without making a
// float64 of the numbers in it (ADR 0022). A JSON number is a decimal, so 10.99,
// 10.990 and 1099e-2 are the same one.
package decimal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// maxDigits is room for what a provider can work out with cty's 512 bits.
	maxDigits = 160
	// maxExponent is more than a float64 can have, which goes from 1e-324 to 1e308.
	maxExponent = 400
	// maxZeros is how many zeros are written out behind an integer.
	maxZeros = 20
)

// ErrTooLong is for a number that would take more room than it says.
var ErrTooLong = fmt.Errorf("a number can have %d digits and an exponent from -%d to %d, and this one has more", maxDigits, maxExponent, maxExponent)

// ErrNoNumber is for a text that isn't a JSON number.
var ErrNoNumber = errors.New("this is not a JSON number")

// Canonical is the one form of the number s. An integer is written out, as every
// ledger has it, and so is a fraction. A number with many zeros at its end or
// after the point has an exponent, where encoding/json writes one for a float64.
//
// It works on the text and takes no more memory than s has, whatever the exponent.
// An error doesn't say what s is, which can be the value of a secret.
func Canonical(s string) (string, error) {
	digits, exp, negative, err := parse(s)
	if err != nil {
		return "", err
	}
	if digits == "" {
		return "0", nil
	}
	sign := ""
	if negative {
		sign = "-"
	}
	n := len(digits)
	point := n + exp // where the point is, counted from the first digit
	switch {
	case exp >= 0 && exp <= maxZeros:
		return sign + digits + strings.Repeat("0", exp), nil
	case exp < 0 && point > 0:
		return sign + digits[:point] + "." + digits[point:], nil
	case exp < 0 && point > -6:
		return sign + "0." + strings.Repeat("0", -point) + digits, nil
	}
	if n > 1 {
		digits = digits[:1] + "." + digits[1:]
	}
	return fmt.Sprintf("%s%se%+d", sign, digits, point-1), nil
}

// parse is s as digits * 10^exp, with no zero at either end of digits. For zero
// there are none.
func parse(s string) (digits string, exp int, negative bool, err error) {
	rest, negative := strings.CutPrefix(s, "-")
	whole, rest := cutDigits(rest)
	if whole == "" || len(whole) > 1 && whole[0] == '0' {
		return "", 0, false, ErrNoNumber
	}
	var fraction string
	if after, ok := strings.CutPrefix(rest, "."); ok {
		if fraction, rest = cutDigits(after); fraction == "" {
			return "", 0, false, ErrNoNumber
		}
	}
	tooLong := false
	if rest != "" {
		if rest[0] != 'e' && rest[0] != 'E' {
			return "", 0, false, ErrNoNumber
		}
		written := strings.TrimPrefix(rest[1:], "+")
		if len(written) == len(rest)-1 {
			written = strings.TrimPrefix(written, "-")
		}
		if d, more := cutDigits(written); d == "" || more != "" {
			return "", 0, false, ErrNoNumber
		}
		// An exponent that no int has is too large, unless the number is zero.
		if exp, err = strconv.Atoi(rest[1:]); err != nil {
			tooLong = true
		}
	}
	all := strings.TrimLeft(whole+fraction, "0")
	digits = strings.TrimRight(all, "0")
	if digits == "" {
		return "", 0, false, nil
	}
	const farOff = 1 << 30 // no text has as many digits, and nothing overflows
	if tooLong || exp > farOff || exp < -farOff {
		return "", 0, false, ErrTooLong
	}
	exp += len(all) - len(digits) - len(fraction)
	if first := exp + len(digits) - 1; len(digits) > maxDigits || first > maxExponent || first < -maxExponent {
		return "", 0, false, ErrTooLong
	}
	return digits, exp, negative, nil
}

func cutDigits(s string) (digits, rest string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i], s[i:]
}

// Unmarshal reads one JSON value, as json.Unmarshal does. A number in it is a
// json.Number in its one form, so reflect.DeepEqual says whether two values are
// the same.
func Unmarshal[T any | map[string]any | []any](raw []byte, into *T) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v T
	if err := dec.Decode(&v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("there is more than one JSON value")
	}
	if err := Normalize(v); err != nil {
		return err
	}
	if n, ok := any(v).(json.Number); ok {
		s, err := Canonical(n.String())
		if err != nil {
			return err
		}
		v, _ = any(json.Number(s)).(T)
	}
	*into = v
	return nil
}

// Normalize gives each json.Number inside of v its one form, in place.
func Normalize(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for k, el := range v {
			if err := normalized(el, func(n json.Number) { v[k] = n }); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	case []any:
		for i, el := range v {
			if err := normalized(el, func(n json.Number) { v[i] = n }); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
	}
	return nil
}

func normalized(v any, set func(json.Number)) error {
	n, ok := v.(json.Number)
	if !ok {
		return Normalize(v)
	}
	s, err := Canonical(n.String())
	if err == nil && s != n.String() {
		set(json.Number(s))
	}
	return err
}
