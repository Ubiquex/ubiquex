package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// sdkGenConfig says what `ubx sdk gen` generates bindings for. It is in a file of
// its own, and nothing else reads that: the settings of a stack are in its ledger
// (Config). The one that this project has is sdk/providers/.ubx/config.
type sdkGenConfig struct {
	// ThirdpartyProviders has the version of each provider from a Terraform
	// registry, by its source, and ProviderConfigs what a source needs besides.
	ThirdpartyProviders map[string]string         `toml:"thirdparty_providers"`
	ProviderConfigs     map[string]map[string]any `toml:"provider_configs"`

	// DynamicProviders are ubx's own, by their names, and
	// DynamicProviderGroups several of those as one.
	DynamicProviders      map[string]map[string]any `toml:"dynamic_providers"`
	DynamicProviderGroups map[string]map[string]any `toml:"dynamic_provider_groups"`
}

// readSDKGenConfig reads .ubx/config in dir, which is TOML.
func readSDKGenConfig(dir string) (*sdkGenConfig, error) {
	file := filepath.Join(dir, ".ubx", "config")
	cfg := &sdkGenConfig{}
	meta, err := toml.DecodeFile(file, cfg)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("there is no %s. It says which providers to generate bindings for", file)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	var unknown []string
	for _, key := range meta.Undecoded() {
		if !slices.Contains(unknown, key[0]) {
			unknown = append(unknown, key[0])
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("%s has %s, which sdk gen does not know", file, strings.Join(unknown, ", "))
	}
	if len(cfg.ThirdpartyProviders)+len(cfg.DynamicProviders) == 0 {
		return nil, fmt.Errorf("%s has no [thirdparty_providers] and no [dynamic_providers.<name>], so there is nothing to generate", file)
	}
	return cfg, nil
}

// secretsHere are the names of the secrets that have a value in the environment.
// sdk gen has no stack that says which there are, and a provider inherits the
// environment, so it can say the value of any of them.
func secretsHere() (names []string) {
	const all = "UBX_SECRET_"
	for _, set := range os.Environ() {
		variable, value, _ := strings.Cut(set, "=")
		if name := strings.ToLower(strings.TrimPrefix(variable, all)); strings.HasPrefix(variable, all) && name != "" && strings.TrimSpace(value) != "" {
			names = append(names, name)
		}
	}
	return names
}

// sortedProviderSources is the keys of versions, sorted.
func sortedProviderSources(versions map[string]string) []string {
	sources := make([]string, 0, len(versions))
	for s := range versions {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	return sources
}
