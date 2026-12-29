package cli

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// What a test says about a stack: where its ledger is, what it is called, and
// which settings its ledger has.

func inDir(dir string) ledgerPlace { return ledgerPlace{dir: dir} }

// placeFor is the place that --ledger v names.
func placeFor(t *testing.T, v string) ledgerPlace {
	t.Helper()
	at, err := placeOf(v)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// noConfig is that no config file is found.
func noConfig(t *testing.T) {
	t.Helper()
	withConfigSearchDir(t, t.TempDir())
}

// named has commands work for stack, with the fake provider, until what it returns
// is called.
func named(t *testing.T, stack string) (done func()) {
	t.Helper()
	dir, before := t.TempDir(), configSearchStartDir
	writeConfig(t, dir, "stack = \""+stack+"\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n")
	configSearchStartDir = func() (string, error) { return dir, nil }
	return func() { configSearchStartDir = before }
}

// fakeSource is the fake provider as Terraform's, which mirrorFakeProvider has.
const fakeSource, fakeVersion = "acme/fake", "1.0.0"

// mirrorFakeProvider has the fake provider where ubx looks before it downloads
// one, so that settings can name it.
func mirrorFakeProvider(t *testing.T) {
	t.Helper()
	mirror := t.TempDir()
	at := filepath.Join(mirror, filepath.FromSlash(fakeSource), fakeVersion, runtime.GOOS+"_"+runtime.GOARCH, "provider")
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at, []byte("#!/bin/sh\nexec '"+fakeProviderBinary+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UBX_PROVIDER_MIRROR", mirror)
}

// recordSettings has a person approve settings of stack with the fake provider,
// and with what change makes of them.
func recordSettings(t *testing.T, l *core.Ledger, stack string, change ...func(*core.StackSettings)) {
	t.Helper()
	s := core.StackSettings{Providers: []core.SettingsProvider{{Kind: core.ProviderTerraform, Source: fakeSource, Version: fakeVersion}}}
	for _, c := range change {
		c(&s)
	}
	p, err := l.ProposeSettings(stack, s, "what "+stack+" is")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Accept(l, p); err != nil {
		t.Fatal(err)
	}
}

// openAt opens the ledger that --ledger v names.
func openAt(t *testing.T, v string) *core.Ledger {
	t.Helper()
	l, closeLedger, err := placeFor(t, v).open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeLedger() })
	return l
}

// intentOfDestroy is a file that asks for the destroy of address.
func intentOfDestroy(t *testing.T, address string) string {
	t.Helper()
	stack, _, _ := strings.Cut(address, ".")
	return jsonFile(t, obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": stack, "intent": obj{"summary": "destroy it"}, "destroys": []string{address}})
}
