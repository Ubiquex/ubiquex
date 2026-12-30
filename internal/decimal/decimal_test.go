package decimal

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOneValueHasOneForm(t *testing.T) {
	for want, written := range map[string][]string{
		"10.99":                          {"10.99", "10.990", "1099e-2", "0.1099E+2", "1.099e1", "1099000e-5"},
		"5":                              {"5", "5.0", "5e0", "50e-1", "0.5e1", "5E+0"},
		"-0.5":                           {"-0.5", "-0.50", "-5e-1"},
		"0":                              {"0", "-0", "0.0", "-0.000", "0e5", "0e999999999999999999999", "-0E-999999999999999999999"},
		"100":                            {"100", "1e2", "100.00"},
		"18446744073709551616":           {"18446744073709551616", "18446744073709551616.0", "1.8446744073709551616e19"},
		"0.1234567890123456789012345678": {"0.1234567890123456789012345678", "1234567890123456789012345678e-28"},
		"100000000000000000000":          {"1e20"},
		"1e+21":                          {"1e21", "1000000000000000000000", "1000000000000000000000.0", "10e20"},
		"1000000000000000000001":         {"1000000000000000000001"},
		"0.000001":                       {"1e-6", "0.0000010"},
		"1e-7":                           {"0.0000001", "1e-7", "10e-8"},
		"-1.25e-9":                       {"-0.00000000125", "-125E-11"},
		"1.7976931348623157e+308":        {"1.7976931348623157e308", "17976931348623157" + strings.Repeat("0", 292)},
		"1e+400":                         {"1e400"},
		"1e-400":                         {"1e-400"},
	} {
		for _, s := range written {
			if got, err := Canonical(s); err != nil || got != want {
				t.Errorf("%s is %s, %v. It should be %s", s, got, err, want)
			}
		}
	}
}

// Every ledger from before there were fractions has only integers of 64 bits, and
// their form is what encoding/json writes for an int64.
func TestAnIntegerHasTheFormThatItAlwaysHad(t *testing.T) {
	all := []int64{0, 1, -1, 10, -10, 1 << 53, 1<<53 + 1, math.MaxInt64, math.MinInt64, 1e18, 9e18, -9e18, 123456789012}
	for range 20000 {
		all = append(all, rand.Int64()>>rand.IntN(64), -rand.Int64()>>rand.IntN(64))
	}
	for _, i := range all {
		want := strconv.FormatInt(i, 10)
		if got, err := Canonical(want); err != nil || got != want {
			t.Fatalf("%d is %s, %v", i, got, err)
		}
	}
}

// The value is the same before and after, by the arithmetic of math/big, and the
// form of a form is itself.
func TestTheFormHasTheSameValue(t *testing.T) {
	digits := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('0' + rand.IntN(10))
		}
		return string(b)
	}
	for range 20000 {
		whole := strings.TrimLeft(digits(1+rand.IntN(30)), "0")
		if whole == "" {
			whole = "0"
		}
		s := []string{"", "-"}[rand.IntN(2)] + whole
		if rand.IntN(2) == 0 {
			s += "." + digits(1+rand.IntN(30))
		}
		if rand.IntN(2) == 0 {
			s += []string{"e", "E", "e+", "e-"}[rand.IntN(4)] + strconv.Itoa(rand.IntN(60))
		}
		got, err := Canonical(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		a, _ := new(big.Rat).SetString(s)
		b, ok := new(big.Rat).SetString(got)
		if !ok || a.Cmp(b) != 0 {
			t.Fatalf("%s became %s", s, got)
		}
		if again, err := Canonical(got); err != nil || again != got {
			t.Fatalf("%s is %s, and that is %s, %v", s, got, again, err)
		}
	}
}

// A float64 that a provider answers with is always taken.
func TestEveryFloat64Fits(t *testing.T) {
	for _, f := range []float64{math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, 0.1, 1.0 / 3, math.MaxFloat32} {
		for _, form := range []byte{'g', 'f', 'e'} {
			got, err := Canonical(strconv.FormatFloat(f, form, -1, 64))
			back, _ := strconv.ParseFloat(got, 64)
			if err != nil || back != f {
				t.Errorf("%g as %q is %s, %v", f, form, got, err)
			}
		}
	}
}

func TestWhatIsNoNumber(t *testing.T) {
	for _, s := range []string{"", "-", "+1", "01", "-01", ".5", "5.", "1e", "1e+", "1e+-2", "1e--2", "1e 2", "0x10", "1_000", "NaN", "Inf", "+Inf", "-Infinity", " 1", "1 ", "1,5", "١"} {
		if got, err := Canonical(s); !errors.Is(err, ErrNoNumber) {
			t.Errorf("%q is %q, %v", s, got, err)
		}
	}
}

// A short text can't fill the memory, and neither takes long.
func TestANumberThatIsMadeToFillTheMemory(t *testing.T) {
	begun := time.Now()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, s := range []string{
		"1e401", "1e-401", "1e999999999", "-1e999999999", "1e-999999999", "1e99999999999999999999999", "1e-99999999999999999999999",
		"0.1e9223372036854775807", "10e9223372036854775807", "1e-9223372036854775808",
		strings.Repeat("7", 161), "0." + strings.Repeat("7", 161), "1" + strings.Repeat("0", 401), "0." + strings.Repeat("0", 400) + "1",
	} {
		if got, err := Canonical(s); !errors.Is(err, ErrTooLong) {
			t.Errorf("%s is %.50q, %v", s[:min(len(s), 40)], got, err)
		}
		var v any
		if err := Unmarshal([]byte(`{"a": [`+s+`]}`), &v); !errors.Is(err, ErrTooLong) || !strings.HasPrefix(err.Error(), "a: [0]: ") {
			t.Errorf("%s in an object: %v", s[:min(len(s), 40)], err)
		}
	}
	runtime.ReadMemStats(&after)
	if took := after.TotalAlloc - before.TotalAlloc; took > 1<<20 {
		t.Errorf("it took %d bytes", took)
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
}

func TestUnmarshal(t *testing.T) {
	var a, b, one any
	for raw, into := range map[string]*any{
		`{"a": [0.50, {"b": 1e2}], "c": 12345678901234567890123, "d": null}`:   &a,
		`{"d": null, "c": 12345678901234567890123.0, "a": [5e-1, {"b": 100}]}`: &b,
		`1.50`: &one,
	} {
		if err := Unmarshal([]byte(raw), into); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%v and %v", a, b)
	}
	if one != json.Number("1.5") {
		t.Errorf("%#v", one)
	}
	if raw, _ := json.Marshal(a); string(raw) != `{"a":[0.5,{"b":100}],"c":12345678901234567890123,"d":null}` {
		t.Errorf("%s", raw)
	}
	var m map[string]any
	for _, raw := range []string{``, `{`, `{} {}`, `[1]`, `3`} {
		if err := Unmarshal([]byte(raw), &m); err == nil {
			t.Errorf("%q was read into a map", raw)
		}
	}
	if err := Unmarshal([]byte(`null`), &m); err != nil || m != nil {
		t.Errorf("null is %v, %v", m, err)
	}
}
