package core

import (
	"slices"
	"strings"
	"testing"
)

// TestPublishers_AreThoseOfThisVersionOfThePage: a changed list needs a new
// version of the page, because an approval's page is worked out again by the
// rules of its version.
func TestPublishers_AreThoseOfThisVersionOfThePage(t *testing.T) {
	const v15 = "aliyun auth0 azure cloudflare confluentinc databricks datadog digitalocean elastic fastly gitlabhq grafana " +
		"hashicorp hetznercloud integrations linode mongodb newrelic okta oracle pagerduty snowflakedb"
	if got := strings.Join(terraformPublishers, " "); got != v15 || RendererVersion != rendererV15 {
		t.Errorf("version %s of the page has the publishers %s", RendererVersion, got)
	}
}

func TestPublishers_WhatLooksLikeAKnownOne(t *testing.T) {
	for name, want := range map[string]string{
		"hashlcorp": "hashicorp", "hash1corp": "hashicorp", "hashic0rp": "hashicorp", "hash-icorp": "hashicorp", "hashi_corp": "hashicorp",
		"hashcorp": "hashicorp", "hashiccorp": "hashicorp", "hahsicorp": "hashicorp", "hashicorq": "hashicorp",
		"hashicorp-official": "hashicorp", "thehashicorp": "hashicorp", "hashicorpx": "hashicorp", "xhashicorp": "hashicorp",
		"c1oudflare": "cloudflare", "doudflare": "cloudflare", "rnongodb": "mongodb", "dataclog": "datadog", "0kta": "okta", "ubiqeux": "ubiquex", "ubiquex-schemas": "ubiquex",
		"hashicorp": "", "okta": "", "acme": "", "octo": "", "hash": "", "corp": "", "a": "", "cloud": "", "mydata": "",
	} {
		p := SettingsProvider{Kind: ProviderTerraform, Source: name + "/aws", Version: "1.0.0"}
		if err := p.check(nil); err != nil {
			t.Fatal(err)
		}
		known, like := p.known()
		if like != want || known != slices.Contains(terraformPublishers, name) {
			t.Errorf("%s: known %v, looks like %q, want %q", name, known, like, want)
		}
	}
}

// TestSettingsPage_SaysWhoIsNotKnown: a person reads it at the provider that
// they would let in, and an older page doesn't say it.
func TestSettingsPage_SaysWhoIsNotKnown(t *testing.T) {
	ubx := func(source string) SettingsProvider {
		return SettingsProvider{Kind: ProviderUbx, Name: "aws", Source: source, Version: "1.0.0"}
	}
	terraform := func(source string) SettingsProvider {
		return SettingsProvider{Kind: ProviderTerraform, Source: source, Version: "1.0.0"}
	}
	const (
		careful  = "CAREFUL: this is not from "
		unknown  = "does not know the publisher"
		noSchema = "this schema is not one of ubx's"
	)
	for name, c := range map[string]struct {
		p     SettingsProvider
		wants []string
	}{
		"one that is known":            {terraform("hashicorp/aws"), nil},
		"with its host":                {terraform("registry.terraform.io/hashicorp/aws"), nil},
		"ubx's own":                    {ubx("ubiquex/aws"), nil},
		"ubx's own, with its host":     {ubx("github.com/ubiquex/aws"), nil},
		"not known":                    {terraform("acme/aws"), []string{unknown + " acme."}},
		"looks like one":               {terraform("hashlcorp/aws"), []string{careful + "hashicorp. The name hashlcorp only looks like it", "If you want hashicorp/aws, decline this"}},
		"looks like one, with a host":  {terraform("registry.terraform.io/hashlcorp/aws"), []string{careful + "hashicorp."}},
		"a schema of somebody":         {ubx("acme/aws"), []string{unknown + " acme.", noSchema}},
		"a schema of a known one":      {ubx("hashicorp/aws"), []string{unknown + " hashicorp.", noSchema}},
		"a schema that looks like ubx": {ubx("ubiqeux/aws"), []string{careful + "ubiquex.", "If you want ubiquex/aws", noSchema}},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Open(t.TempDir()).ProposeSettings(settingsStack, StackSettings{Providers: []SettingsProvider{c.p}}, "add it")
			if err != nil {
				t.Fatal(err)
			}
			page := string(mustRender(t, p))
			for _, w := range c.wants {
				if !strings.Contains(page, w) {
					t.Errorf("it does not say %q:\n%s", w, page)
				}
			}
			for _, says := range []string{careful, unknown, noSchema} {
				wanted := slices.ContainsFunc(c.wants, func(w string) bool { return strings.HasPrefix(w, says) })
				if strings.Contains(page, says) != wanted {
					t.Errorf("%q: %v\n%s", says, !wanted, page)
				}
			}
			before, err := renderProposalAs(p, rendererV14)
			if err != nil || strings.Contains(string(before), careful) || strings.Contains(string(before), unknown) {
				t.Errorf("version 14 says what it did not: %v\n%s", err, before)
			}
		})
	}
}
