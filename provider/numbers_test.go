package provider

import (
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

func numberBlock() Block {
	return Block{Attributes: []Attribute{
		{Name: "n", Type: json.RawMessage(`"number"`), Optional: true},
		{Name: "open", Type: json.RawMessage(`"dynamic"`), Optional: true},
	}}
}

// answered is a provider's answer with n in both attributes.
func answered(t *testing.T, n any) []byte {
	t.Helper()
	raw, err := msgpack.Marshal(map[string]any{"n": n, "open": []any{[]byte(`["object",{"in":"number"}]`), map[string]any{"in": n}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestNumbers_FromAProvider: a number is the same one however it was written, and
// never goes through a float64 (ADR 0022).
func TestNumbers_FromAProvider(t *testing.T) {
	for _, c := range []struct {
		n    any
		want string
	}{
		{0.5, "0.5"}, {float32(0.5), "0.5"}, {"0.50", "0.5"}, {"5e-1", "0.5"},
		{5, "5"}, {5.0, "5"}, {"5.0", "5"}, {-3, "-3"}, {-2.25, "-2.25"},
		{0.1, "0.1"}, {10.99, "10.99"}, {1.5e-9, "1.5e-9"}, {math.Copysign(0, -1), "0"}, {"-0.0", "0"},
		{int64(math.MaxInt64), "9223372036854775807"}, {uint64(math.MaxUint64), "18446744073709551615"},
		{"18446744073709551618", "18446744073709551618"}, {"123456789012345678901.1250", "123456789012345678901.125"},
	} {
		want := `{"n":` + c.want + `,"open":{"in":` + c.want + `}}`
		got, err := decodeDynamicValue(numberBlock(), answered(t, c.n), nil)
		if err != nil || !same(t, got, want) {
			t.Errorf("%T %v: %s, %v", c.n, c.n, got, err)
		}
	}
	got, err := decodeDynamicValue(numberBlock(), nil, []byte(`{"n":0.50,"open":{"value":{"in":10.990},"type":["object",{"in":"number"}]}}`))
	if err != nil || !strings.Contains(string(got), "0.5") || !strings.Contains(string(got), "10.99") {
		t.Errorf("as JSON: %s, %v", got, err)
	}
}

// same compares the values, and not how they are written.
func same(t *testing.T, a []byte, b string) bool {
	t.Helper()
	var one, two any
	if err := errors.Join(decimal.Unmarshal(a, &one), decimal.Unmarshal([]byte(b), &two)); err != nil {
		t.Fatal(err)
	}
	x, _ := json.Marshal(one)
	y, _ := json.Marshal(two)
	return string(x) == string(y)
}

// TestNumbers_ToAProvider: what a program has reaches the provider and comes back.
func TestNumbers_ToAProvider(t *testing.T) {
	long := strings.Repeat("7", 154)
	for _, n := range []string{long, "0." + long, "-" + long[:100] + "." + long[100:], "0.5", "-2.25", "1.5e-9", "10.99", "18446744073709551618", "123456789012345678901.125", "0", "7", "1e300"} {
		in := `{"n":` + n + `,"open":{"in":` + n + `}}`
		wire, err := encodeDynamicValue(numberBlock(), json.RawMessage(in))
		if err != nil {
			t.Errorf("%s: %v", n, err)
			continue
		}
		if got, err := decodeDynamicValue(numberBlock(), wire, nil); err != nil || !same(t, got, in) {
			t.Errorf("%s: %s, %v", n, got, err)
		}
	}
}

// TestNumbers_MadeToFillTheMemory: nobody writes such a number out, whichever way
// it goes, and the reason doesn't have it: it can be a secret.
func TestNumbers_MadeToFillTheMemory(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, n := range []string{"1e999999999", "-1e-999999999", "1e401", strings.Repeat("7", 5000), "0x1p999999", "Inf", "NaN"} {
		_, err := decodeDynamicValue(numberBlock(), answered(t, n), nil)
		if err == nil || !errors.Is(err, decimal.ErrTooLong) && !errors.Is(err, decimal.ErrNoNumber) || strings.Contains(err.Error(), "777") {
			t.Errorf("%.20s from a provider: %v", n, err)
		}
		if n == "Inf" || n == "NaN" || strings.HasPrefix(n, "0x") {
			continue
		}
		in := `{"n":` + n + `}`
		if _, err := decodeDynamicValue(numberBlock(), nil, []byte(in)); !errors.Is(err, decimal.ErrTooLong) {
			t.Errorf("%.20s as JSON: %v", in, err)
		}
		for _, in := range []string{in, `{"open":{"a":[` + n + `]}}`} {
			if _, err := encodeDynamicValue(numberBlock(), json.RawMessage(in)); !errors.Is(err, decimal.ErrTooLong) {
				t.Errorf("%.30s to a provider: %v", in, err)
			}
		}
	}
	// The library rounds this one.
	if _, err := encodeDynamicValue(numberBlock(), json.RawMessage(`{"n":0.`+strings.Repeat("7", 159)+`}`)); !errors.Is(err, decimal.ErrTooLong) {
		t.Errorf("159 digits: %v", err)
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 10<<20 {
		t.Errorf("that took %d bytes", used)
	}
}

func TestNumbers_NoNumber(t *testing.T) {
	for _, n := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := decodeDynamicValue(numberBlock(), answered(t, n), nil); err == nil || !strings.Contains(err.Error(), "not a number that can be recorded") {
			t.Errorf("%v: %v", n, err)
		}
	}
}
