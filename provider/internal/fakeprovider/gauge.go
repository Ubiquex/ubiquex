package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"

	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// gaugeServerV6 (UBI-414) has one resource, a fake_gauge, with numbers in it. It
// keeps each attribute as the bytes that it was sent, and never reads a number.
//
//	FAKEPROVIDER_RESPELL        its answers have each number written otherwise:
//	                            0.50 for 0.5, and 5.0 for 5
//	FAKEPROVIDER_READING        what it answers for "reading", which only it can
//	                            set, instead of 1.5: a number as text, NaN, Inf,
//	                            or unknown. "null" is null for the whole state
//	FAKEPROVIDER_READING_AFTER  the same, for the answer to an apply alone
//	FAKEPROVIDER_ID             the "id" that every answer has
//	FAKEPROVIDER_PIN            the "pin", which is sensitive, if nobody set one
type gaugeServerV6 struct {
	tfplugin6.UnimplementedProviderServer
}

type gauge map[string]msgpack.RawMessage

func (gaugeServerV6) GetProviderSchema(context.Context, *tfplugin6.GetProviderSchema_Request) (*tfplugin6.GetProviderSchema_Response, error) {
	pin := attr("pin", `"number"`, false)
	pin.Sensitive, pin.Computed = true, true
	token := attr("token", `"string"`, false)
	token.Sensitive = true
	return &tfplugin6.GetProviderSchema_Response{
		Provider: &tfplugin6.Schema{Block: &tfplugin6.Schema_Block{}},
		ResourceSchemas: map[string]*tfplugin6.Schema{"fake_gauge": {Version: 1, Block: &tfplugin6.Schema_Block{Attributes: []*tfplugin6.Schema_Attribute{
			{Name: "id", Type: []byte(`"string"`), Computed: true},
			{Name: "name", Type: []byte(`"string"`), Required: true},
			{Name: "reading", Type: []byte(`"number"`), Computed: true},
			attr("level", `"number"`, false),
			attr("low", `"number"`, false),
			attr("tiny", `"number"`, false),
			attr("huge", `"number"`, false),
			attr("steps", `["list","number"]`, false),
			attr("open", `"dynamic"`, false),
			pin,
			token,
		}}}},
	}, nil
}

func (gaugeServerV6) ConfigureProvider(context.Context, *tfplugin6.ConfigureProvider_Request) (*tfplugin6.ConfigureProvider_Response, error) {
	return &tfplugin6.ConfigureProvider_Response{}, nil
}

func (gaugeServerV6) PlanResourceChange(_ context.Context, req *tfplugin6.PlanResourceChange_Request) (*tfplugin6.PlanResourceChange_Response, error) {
	return &tfplugin6.PlanResourceChange_Response{PlannedState: req.ProposedNewState}, nil
}

func (gaugeServerV6) ReadResource(_ context.Context, req *tfplugin6.ReadResource_Request) (*tfplugin6.ReadResource_Response, error) {
	asked, err := gaugeFrom(req.CurrentState)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(asked.path())
	if errors.Is(err, fs.ErrNotExist) {
		return &tfplugin6.ReadResource_Response{}, nil
	}
	if err != nil {
		return nil, err
	}
	var g gauge
	if err := msgpack.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	state, err := g.answer(os.Getenv("FAKEPROVIDER_READING"))
	return &tfplugin6.ReadResource_Response{NewState: state}, err
}

func (gaugeServerV6) ApplyResourceChange(_ context.Context, req *tfplugin6.ApplyResourceChange_Request) (*tfplugin6.ApplyResourceChange_Response, error) {
	g, err := gaugeFrom(req.PlannedState)
	if err != nil {
		return nil, err
	}
	reading := os.Getenv("FAKEPROVIDER_READING")
	if after, ok := os.LookupEnv("FAKEPROVIDER_READING_AFTER"); ok {
		reading = after
	}
	if g == nil {
		was, err := gaugeFrom(req.PriorState)
		if err != nil {
			return nil, err
		}
		return &tfplugin6.ApplyResourceChange_Response{NewState: req.PlannedState}, os.Remove(was.path())
	}
	for k, raw := range g {
		if len(raw) > 0 && msgpcode.IsExt(raw[0]) { // not known until now
			g[k] = msgpack.RawMessage{msgpcode.Nil}
		}
	}
	g["id"], _ = msgpack.Marshal("gauge-" + g.name())
	raw, err := msgpack.Marshal(g)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(g.path(), raw, 0o600); err != nil {
		return nil, err
	}
	state, err := g.answer(reading)
	return &tfplugin6.ApplyResourceChange_Response{NewState: state}, err
}

func gaugeFrom(v *tfplugin6.DynamicValue) (g gauge, err error) {
	return g, msgpack.Unmarshal(v.GetMsgpack(), &g)
}

// name is what this one is called. It is found by its name or by its id.
func (g gauge) name() string {
	for _, attribute := range []string{"name", "id"} {
		var s string
		if msgpack.Unmarshal(g[attribute], &s) == nil && s != "" {
			return strings.TrimPrefix(s, "gauge-")
		}
	}
	return ""
}

func (g gauge) path() string {
	return filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), g.name()+".msgpack")
}

func (g gauge) answer(reading string) (*tfplugin6.DynamicValue, error) {
	var v any = reading
	switch reading {
	case "null":
		return &tfplugin6.DynamicValue{Msgpack: []byte{msgpcode.Nil}}, nil
	case "":
		v = "1.5"
	case "NaN":
		v = math.NaN()
	case "Inf":
		v = math.Inf(1)
	case "unknown":
		v = msgpack.RawMessage{msgpcode.FixExt1, 0, 0}
	}
	out := gauge{}
	for k, raw := range g {
		if out[k] = raw; os.Getenv("FAKEPROVIDER_RESPELL") != "" && k != "id" && k != "name" && k != "open" {
			out[k] = respelled(raw)
		}
	}
	var err error
	if id := os.Getenv("FAKEPROVIDER_ID"); id != "" {
		if out["id"], err = msgpack.Marshal(id); err != nil {
			return nil, err
		}
	}
	if pin := os.Getenv("FAKEPROVIDER_PIN"); pin != "" {
		if out["pin"], err = msgpack.Marshal(pin); err != nil {
			return nil, err
		}
	}
	if out["reading"], err = msgpack.Marshal(v); err != nil {
		return nil, err
	}
	raw, err := msgpack.Marshal(out)
	return &tfplugin6.DynamicValue{Msgpack: raw}, err
}

// respelled is raw, a number or a list of them, with a zero that says nothing at
// the end of each, as text. A number with an exponent stays.
func respelled(raw msgpack.RawMessage) msgpack.RawMessage {
	dec := msgpack.NewDecoder(bytes.NewReader(raw))
	dec.UseLooseInterfaceDecoding(true)
	v, err := dec.DecodeInterface()
	if err != nil {
		return raw
	}
	var other func(v any) any
	other = func(v any) any {
		if list, ok := v.([]any); ok {
			for i := range list {
				list[i] = other(list[i])
			}
			return list
		}
		text, ok := v.(string)
		if !ok {
			if v == nil {
				return nil
			}
			b, err := marshalNumber(v)
			if err != nil {
				return v
			}
			text = b
		}
		switch {
		case strings.Contains(text, "e"):
			return text
		case strings.Contains(text, "."):
			return text + "0"
		}
		return text + ".0"
	}
	out, err := msgpack.Marshal(other(v))
	if err != nil {
		return raw
	}
	return out
}

func marshalNumber(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
