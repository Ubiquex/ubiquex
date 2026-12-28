package provider

import (
	"net/url"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestSettingsPage_NamesWhereProgramsComeFrom: whoever approves a provider reads
// where its program comes from in core's words, and this is where it does.
func TestSettingsPage_NamesWhereProgramsComeFrom(t *testing.T) {
	u, err := url.Parse(registryAPIBase)
	if err != nil || u.Host != core.ProviderRegistry {
		t.Errorf("the page says %s, and providers come from %s (%v)", core.ProviderRegistry, u.Host, err)
	}
	if schemaRepoPrefix != core.ProviderSchemaRepo {
		t.Errorf("the page says %s, and schemas come from %s", core.ProviderSchemaRepo, schemaRepoPrefix)
	}
	if got := "github.com/" + dynamicProviderBinaryOwner + "/" + dynamicProviderBinaryRepo; got != core.DynamicProviderRepo {
		t.Errorf("the page says %s, and it comes from %s", core.DynamicProviderRepo, got)
	}
}
