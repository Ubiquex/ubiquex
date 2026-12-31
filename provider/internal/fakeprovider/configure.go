package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"

	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// FAKEPROVIDER_CONFIGURED (UBI-389, ok-v6 only), a file, gives the provider
// more settings: token and entry are sensitive, and account is one that it
// forgot to call so. Each time it is configured it adds a line of JSON to the
// file, with what it was sent. With FAKEPROVIDER_CONFIGURE_REFUSES it then
// refuses, and repeats all of that in the error.
func configuredFile() string { return os.Getenv("FAKEPROVIDER_CONFIGURED") }

var settingsAttrs = []*tfplugin6.Schema_Attribute{
	attr("region", `"string"`, false),
	attr("retries", `"number"`, false),
	attr("account", `"string"`, false),
	attr("token", `"string"`, true),
	attr("entry", `"string"`, true),
	nestedAttr("login", tfplugin6.Schema_Object_SINGLE, attr("user", `"string"`, false), attr("entry", `"string"`, true)),
}

func recordConfigured(_ context.Context, req *tfplugin6.ConfigureProvider_Request, settings []*tfplugin6.Schema_Attribute) (*tfplugin6.ConfigureProvider_Response, error) {
	t := cty.Object(attrTypes(settings))
	v, err := ctymsgpack.Unmarshal(req.Config.GetMsgpack(), t)
	if err != nil {
		return nil, err
	}
	raw, err := ctyjson.Marshal(v, t)
	if err != nil {
		return nil, err
	}
	var sent map[string]any
	if err := decimal.Unmarshal(raw, &sent); err != nil {
		return nil, err
	}
	for k, v := range sent {
		if v == nil {
			delete(sent, k)
		}
	}
	if raw, err = json.Marshal(sent); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(configuredFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := fmt.Fprintln(f, string(raw)); err != nil {
		return nil, err
	}
	if os.Getenv("FAKEPROVIDER_CONFIGURE_REFUSES") == "" {
		return &tfplugin6.ConfigureProvider_Response{}, nil
	}
	return &tfplugin6.ConfigureProvider_Response{Diagnostics: []*tfplugin6.Diagnostic{{
		Severity: tfplugin6.Diagnostic_ERROR,
		Summary:  "nobody can log in with this",
		Detail:   fmt.Sprintf("sent: %s, token %v", raw, sent["token"]),
	}}}, nil
}
