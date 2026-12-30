package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

const (
	integersBefore = `{"stack":"payments","type":"t","name":"n","config":{"a":0,"b":-1,"c":9223372036854775807,"d":-9223372036854775808,"e":[1000000000000000000,42],"f":{"g":9007199254740993},"h":"10.99"}}`
	observedBefore = `{"a":0,"b":-17,"c":[9007199254740992,100000000000000000],"d":0.5,"e":10.99,"f":1e-7,"g":1e21,"h":1.5e300,"i":0.000001,"j":123456.789}`
)

// The hashes are those of ubx at bf14276, where a ledger had only integers of 64
// bits. Never change one here: ledgers have them.
func TestHashesFromBeforeFractionsStay(t *testing.T) {
	p := sampleProposal()
	p.Delta.Creates = []json.RawMessage{json.RawMessage(integersBefore)}
	rec := &ApplyRecord{Resources: []*ResourceApply{{Address: Address{Stack: "payments", Type: "t", Name: "n"}, ProviderResult: json.RawMessage(integersBefore)}}}
	for what, c := range map[string]struct {
		of   func() (string, error)
		want string
	}{
		"a proposal":        {func() (string, error) { return Hash(p) }, "9c532082903301a9eba5e0385daeb3b0e5e91e00ebe1f882752d2fcd1c55d1e4"},
		"an apply record":   {func() (string, error) { return ApplyHash(rec) }, "8153cca75fd3a2b2531b92b9b776a7a71ea87b5e40eb1f27c6f1cb213a01bbf1"},
		"an observed state": {func() (string, error) { return ObservedHash(json.RawMessage(observedBefore)) }, "a53191ef37c8a940c224b59055050d6346b585dae0d4339de27a1905f9a5ddc2"},
		"a secret": {func() (string, error) {
			v, err := fingerprintOf([]byte("salt"), json.Number("12345"))
			return v.(map[string]any)[RedactedMarkerKey].(map[string]any)["sha256"].(string), err
		}, "8138490863c5fcc1d152f168c062e53be13214c3be67d28d24f91de3b31827da"},
	} {
		if got, err := c.of(); err != nil || got != c.want {
			t.Errorf("the hash of %s is %s, %v. It was %s", what, got, err, c.want)
		}
	}
}

func TestOneHashForOneValue(t *testing.T) {
	of := func(number string) [3]string {
		node := json.RawMessage(`{"stack":"payments","type":"t","name":"n","config":{"ratio":` + number + `,"in":[{"it":` + number + `}]}}`)
		p := sampleProposal()
		p.Delta.Creates, p.CostDelta.MonthlyUSD = []json.RawMessage{node}, json.RawMessage(number)
		rec := &ApplyRecord{Resources: []*ResourceApply{{Address: testAddr(), ProviderResult: node}}}
		var out [3]string
		var err error
		if out[0], err = Hash(p); err == nil {
			if out[1], err = ApplyHash(rec); err == nil {
				out[2], err = ObservedHash(node)
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", number, err)
		}
		return out
	}
	seen := map[[3]string]string{}
	for _, same := range [][]string{
		{"10.99", "10.990", "1099e-2"},
		{"-0.5", "-5e-1", "-0.500"},
		{"100", "1e2", "100.0"},
		{"0", "-0", "0.0", "-0e9"},
		{"18446744073709551617", "18446744073709551617.0"},
		{"18446744073709551616"},                          // the same float64 as the one before
		{"0.1"}, {"0.1000000000000000055511151231257827"}, // these too
	} {
		want := of(same[0])
		if other, is := seen[want]; is {
			t.Errorf("%s and %s have one hash", same[0], other)
		}
		seen[want] = same[0]
		for _, s := range same[1:] {
			if got := of(s); got != want {
				t.Errorf("%s has other hashes than %s", s, same[0])
			}
		}
	}
}

func TestANumberThatIsTooLongHasNoHash(t *testing.T) {
	for _, number := range []string{"1e999999999", strings.Repeat("9", 1000)} {
		node := json.RawMessage(`{"stack":"payments","type":"t","name":"n","config":{"ratio":` + number + `}}`)
		p := sampleProposal()
		p.Delta.Creates = []json.RawMessage{node}
		_, err := Hash(p)
		if !errors.Is(err, decimal.ErrTooLong) || !strings.Contains(err.Error(), "config: ratio: ") {
			t.Errorf("a proposal: %v", err)
		}
		if _, err := ObservedHash(node); !errors.Is(err, decimal.ErrTooLong) {
			t.Errorf("a state: %v", err)
		}
	}
}
