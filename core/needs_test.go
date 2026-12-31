package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestParseProviderNeeds: there is one way to write what a manifest declares, and
// what somebody else wrote can't be anything but names and hosts.
func TestParseProviderNeeds(t *testing.T) {
	for raw, want := range map[string]*ProviderNeeds{
		``: nil, `null`: nil, `{}`: nil, `{"environment":[]}`: nil,
		`{"environment":["B","A","B"],"talks_to":["localhost","api.example.com","*.amazonaws.com"],"stays":[]}`: {Environment: []string{"A", "B"}, TalksTo: []string{"*.amazonaws.com", "api.example.com", "localhost"}},
		`{"stays":["account_id"]}`: {Stays: []string{"account_id"}},
	} {
		got, err := ParseProviderNeeds([]byte(raw))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", raw, got, err)
		}
	}
	list := func(what string, names ...string) string {
		raw, _ := json.Marshal(map[string][]string{what: names})
		return string(raw)
	}
	var many []string
	for i := range maxNeeds + 1 {
		many = append(many, fmt.Sprint("a", i))
	}
	for _, raw := range []string{
		`[]`, `{"environment":"A"}`, `{"environment":[1]}`, `{"environments":["A"]}`,
		list("environment", ""), list("environment", "A B"), list("environment", "1A"), list("environment", "A=1"), list("environment", "\u0410"), list("environment", "UBX_SECRET_A"), list("environment", "ubx_secret_a"),
		list("talks_to", ""), list("talks_to", "*"), list("talks_to", "*."), list("talks_to", "*.com"), list("talks_to", "a.*.com"), list("talks_to", "Example.com"), list("talks_to", "https://a.com"), list("talks_to", "a.com:443"), list("talks_to", "a.com/x"), list("talks_to", "-a.com"), list("talks_to", "a..com"), list("talks_to", "a.com\n"), list("talks_to", "<b>"), list("talks_to", "ex\u0430mple.com"), list("talks_to", strings.Repeat("a", maxNeedName+1)),
		list("stays", "account id"), list("stays", "a.b"), list("stays", many...),
	} {
		_, err := ParseProviderNeeds([]byte(raw))
		if err == nil || strings.ContainsAny(err.Error(), "\n\u0430") || len(err.Error()) > 700 {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// TestSettings_Needs are recorded only of ubx's own, and only in the one form.
func TestSettings_Needs(t *testing.T) {
	for says, p := range map[string]SettingsProvider{
		"only one of kind ubx":      {Kind: ProviderTerraform, Source: "hashicorp/aws", Version: "1.0.0", Needs: &ProviderNeeds{Stays: []string{"a"}}},
		"nothing in it":             {Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: "1.0.0", Needs: &ProviderNeeds{}},
		"twice":                     {Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: "1.0.0", Needs: &ProviderNeeds{Environment: []string{"A", "A"}}},
		"a host in lower case":      {Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: "1.0.0", Needs: &ProviderNeeds{TalksTo: []string{"<b>"}}},
		"only through its settings": {Kind: ProviderUbx, Name: "aws", Source: "ubiquex/aws", Version: "1.0.0", Needs: &ProviderNeeds{Environment: []string{"UBX_SECRET_A"}}},
	} {
		if _, err := Open(t.TempDir()).ProposeSettings(settingsStack, StackSettings{Providers: []SettingsProvider{p}}, "x"); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%v, and it should say %q", err, says)
		}
	}
}
