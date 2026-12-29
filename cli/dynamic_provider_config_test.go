package cli

import (
	"bytes"
	"strings"
	"testing"
)

// Provider-level configuration and the dynamic path.
//
// ubx-provider-dynamic declares an empty provider schema block in every one of
// its servers and its ConfigureProvider is a no-op, so the encoder refuses any
// attribute at the first Configure. Configure has only two callers, RunScan and
// executor.Ship, and plan is neither, so without the check the failure would wait
// until the last command.
//
// The refusal below is loud on purpose. A stack silently inheriting
// the snapshot's baked region is worse than being told it cannot choose
// one: the first is a wrong region nobody notices until something has
// been built somewhere unintended.

// A hand-written config gets the same refusal, at load, rather than at
// whichever command happens to configure a provider first. The config is
// wrong the moment it is written, so that is where it is reported.
func TestLoadConfig_ProviderConfigsForDynamicKey_Refused(t *testing.T) {
	dir := t.TempDir()
	withConfigSearchDir(t, dir)
	writeConfig(t, dir, `
stack = "playground"

[providers.aws]
source = "ubiquex/aws"
version = "3.0.0"

[provider_configs.aws]
region = "us-east-1"
`)
	_, err := LoadConfig(&bytes.Buffer{})
	if err == nil {
		t.Fatalf("expected the config to be refused at load, got success")
	}
	all := errText(err)
	if !strings.Contains(all, "dynamic_providers.aws.auth") {
		t.Fatalf("expected the refusal to name the snapshot's own auth block, got: %s", all)
	}
	// Refused at load means every command that reads it, not only the two that
	// configure a provider.
	if !strings.Contains(all, "provider_configs") {
		t.Fatalf("expected the offending table named, got: %s", all)
	}
}

// The mirror image, and the one that matters for not over-firing: a
// [provider_configs] entry keyed to a [thirdparty_providers] source is
// entirely legitimate and must load cleanly.
func TestLoadConfig_ProviderConfigsForThirdpartyKey_Allowed(t *testing.T) {
	dir := t.TempDir()
	withConfigSearchDir(t, dir)
	writeConfig(t, dir, `
stack = "playground"

[thirdparty_providers]
"fake/widget" = "0.1.0"

[provider_configs."fake/widget"]
region = "us-east-1"
`)
	_, err := LoadConfig(&bytes.Buffer{})
	if err != nil {
		t.Fatalf("a registry provider's own [provider_configs] entry must still load: %v", err)
	}
}

// A dynamic and a registry provider can coexist, and only the dynamic
// one's entry is refused. Proves the check keys on the actual collision
// rather than on either table merely being present.
func TestLoadConfig_MixedTables_OnlyDynamicEntryRefused(t *testing.T) {
	dir := t.TempDir()
	withConfigSearchDir(t, dir)
	writeConfig(t, dir, `
stack = "playground"

[providers.aws]
source = "ubiquex/aws"
version = "3.0.0"

[thirdparty_providers]
"fake/widget" = "0.1.0"

[provider_configs."fake/widget"]
region = "us-east-1"
`)
	_, err := LoadConfig(&bytes.Buffer{})
	if err != nil {
		t.Fatalf("only the dynamic key's entry should be refused, but the whole config was: %v", err)
	}
}
