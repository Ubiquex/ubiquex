package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc"

	"github.com/ubiquex/ubiquex/provider/tfplugin5"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// A provider that repeats something of its environment (UBI-378).
//
//	FAKEPROVIDER_SAYS      when it does: "start", and then it exits; "dump", when
//	                       it is run with --dump-signals or --dump-namespaces; or
//	                       "schema", "configure", "read", "plan" or "apply", as
//	                       the error of that call. "read-diagnostic" and
//	                       "read-warning" are a diagnostic of a read. A
//	                       provider that is running logs it to stderr as well.
//	                       "note" is only a log, of the kind that
//	                       ubx-provider-dynamic writes about its schema, and
//	                       "returned" is a tag in what an apply returns.
//	FAKEPROVIDER_SAYS_VAR  the variable whose value it repeats
//	FAKEPROVIDER_RUNS      a file that gets a line for each process
//	FAKEPROVIDER_ASKED     a file that gets a line for each time that the schema
//	                       is asked for
//
//	FAKEPROVIDER_NOT_OFFERED  "type=reason": a type that isn't offered, and why.
//	                       It isn't in the schema, whoever has it otherwise.
//	                       Asked to validate a type, the provider answers as
//	                       ubx-provider-dynamic does, with the reason if it is
//	                       that one. With FAKEPROVIDER_SAYS=validate the
//	                       reason has the text of that in it too. Without
//	                       this variable it can't be asked.
func says(when string) (string, bool) {
	if os.Getenv("FAKEPROVIDER_SAYS") != when {
		return "", false
	}
	return fmt.Sprintf("login failed for user app with password %s at db.internal", os.Getenv(os.Getenv("FAKEPROVIDER_SAYS_VAR"))), true
}

// sayAndExit is for before there is a server.
func sayAndExit() {
	line("FAKEPROVIDER_RUNS", strings.Join(os.Args[1:], " "))
	dump := len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "--dump-")
	text, ok := says("start")
	if !ok && dump {
		text, ok = says("dump")
	}
	if note, ok := says("note"); ok {
		fmt.Fprintln(os.Stderr, "ubx-provider-dynamic:", note)
	}
	switch {
	case ok:
		fmt.Fprintln(os.Stderr, "panic:", text)
		os.Exit(1)
	case dump:
		fmt.Println("{}")
		os.Exit(0)
	}
}

// line adds text to the file that the variable env names, if it does.
func line(env, text string) {
	path := os.Getenv(env)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintln(f, text)
		f.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeprovider:", err)
		os.Exit(1)
	}
}

func sayInCall(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	call := map[string]string{
		"GetProviderSchema": "schema", "GetSchema": "schema",
		"ConfigureProvider": "configure", "Configure": "configure",
		"ReadResource": "read", "PlanResourceChange": "plan", "ApplyResourceChange": "apply",
	}[method]
	if call == "schema" {
		line("FAKEPROVIDER_ASKED", call)
	}
	if req, v6 := req.(*tfplugin6.ValidateResourceConfig_Request); v6 && os.Getenv("FAKEPROVIDER_NOT_OFFERED") != "" {
		return notOffered(req.TypeName), nil
	}
	if text, ok := says(call); ok {
		fmt.Fprintln(os.Stderr, "log:", text)
		return nil, errors.New(text)
	}
	if call != "read" {
		resp, err := handler(ctx, req)
		if schema, v6 := resp.(*tfplugin6.GetProviderSchema_Response); v6 && err == nil {
			name, _, _ := strings.Cut(os.Getenv("FAKEPROVIDER_NOT_OFFERED"), "=")
			delete(schema.ResourceSchemas, name)
		}
		return resp, err
	}
	if text, ok := says("read-diagnostic"); ok {
		if _, v5 := req.(*tfplugin5.ReadResource_Request); v5 {
			return &tfplugin5.ReadResource_Response{Diagnostics: []*tfplugin5.Diagnostic{{Severity: tfplugin5.Diagnostic_ERROR, Summary: "cannot read", Detail: text}}}, nil
		}
		return &tfplugin6.ReadResource_Response{Diagnostics: []*tfplugin6.Diagnostic{{Severity: tfplugin6.Diagnostic_ERROR, Summary: "cannot read", Detail: text}}}, nil
	}
	resp, err := handler(ctx, req)
	if text, ok := says("read-warning"); ok && err == nil {
		if r, v6 := resp.(*tfplugin6.ReadResource_Response); v6 {
			r.Diagnostics = append(r.Diagnostics, &tfplugin6.Diagnostic{Severity: tfplugin6.Diagnostic_WARNING, Summary: "slow", Detail: text})
		}
	}
	return resp, err
}

func notOffered(typeName string) *tfplugin6.ValidateResourceConfig_Response {
	line("FAKEPROVIDER_ASKED", "validate "+typeName)
	detail := fmt.Sprintf("unknown resource type %q", typeName)
	if name, reason, _ := strings.Cut(os.Getenv("FAKEPROVIDER_NOT_OFFERED"), "="); name == typeName {
		if text, ok := says("validate"); ok {
			reason += text
		}
		detail += ": " + reason
	}
	return &tfplugin6.ValidateResourceConfig_Response{Diagnostics: []*tfplugin6.Diagnostic{{Severity: tfplugin6.Diagnostic_ERROR, Summary: "unknown resource type", Detail: detail}}}
}
