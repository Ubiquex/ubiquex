package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// fakeVariables are what the fake provider reads. As one of ubx's own it gets them
// because its snapshot declares them (fakeManifest) and the stack's settings have
// that (fakeNeeds), as with a real one.
var fakeVariables = strings.Fields(`
	FAKEPROVIDER_APPLY_GATE FAKEPROVIDER_APPLY_MODE FAKEPROVIDER_APPLY_TOUCHES FAKEPROVIDER_ASKED
	FAKEPROVIDER_ATTRS FAKEPROVIDER_ATTR_TYPES FAKEPROVIDER_COMPUTED_ATTRS FAKEPROVIDER_CONFIGURED
	FAKEPROVIDER_CONFIGURE_REFUSES FAKEPROVIDER_ECHO FAKEPROVIDER_ENVIRONMENT FAKEPROVIDER_EXTRA_TAG
	FAKEPROVIDER_FAIL_CREATE_COUNT FAKEPROVIDER_FAIL_CREATE_TARGET FAKEPROVIDER_FIXED FAKEPROVIDER_HIDE_PASSWORD
	FAKEPROVIDER_ID FAKEPROVIDER_MAKES_KEY FAKEPROVIDER_MODE FAKEPROVIDER_MUTATE_ATTR FAKEPROVIDER_MUTATE_VALUE
	FAKEPROVIDER_NOT_OFFERED FAKEPROVIDER_PIN FAKEPROVIDER_PLAN_MODE FAKEPROVIDER_READING FAKEPROVIDER_READING_AFTER
	FAKEPROVIDER_READ_GATE FAKEPROVIDER_REFERENCES FAKEPROVIDER_RESOURCE_TYPE FAKEPROVIDER_RESPELL FAKEPROVIDER_RUNS
	FAKEPROVIDER_SAYS FAKEPROVIDER_SAYS_VAR FAKEPROVIDER_KNOWS FAKEPROVIDER_SENSITIVE_ATTRS FAKEPROVIDER_SETTINGS FAKEPROVIDER_STATE_DIR
	FAKEPROVIDER_UNRETURNED FAKEPROVIDER_ZONE`)

func fakeNeeds() *core.ProviderNeeds {
	return &core.ProviderNeeds{Environment: slices.Sorted(slices.Values(fakeVariables))}
}

// fakeProgram is the fake provider as a program that is told now what it reads. sdk
// gen starts ubx's own with no snapshot to declare anything.
func fakeProgram(t *testing.T) string {
	t.Helper()
	quoted := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	script := "#!/bin/sh\n"
	for _, name := range fakeVariables {
		if value, ok := os.LookupEnv(name); ok {
			script += "export " + name + "=" + quoted(value) + "\n"
		}
	}
	at := filepath.Join(t.TempDir(), "ubx-provider-dynamic")
	if err := os.WriteFile(at, []byte(script+"exec "+quoted(fakeProviderBinary)+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return at
}

// fakeManifest is the manifest of a snapshot whose provider is the fake one.
func fakeManifest(name, version, program string) string {
	raw, err := json.Marshal(obj{"provider": name, "version": version, "schema_format": 3, "generated_by_binary_version": program, "needs": fakeNeeds()})
	if err != nil {
		panic(err)
	}
	return string(raw)
}
