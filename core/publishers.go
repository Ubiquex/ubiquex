package core

import (
	"slices"
	"strings"
)

// A provider is a program from whoever has its namespace. The approval page says
// so if ubx doesn't know that publisher, and if the name looks like one that it
// does know (UBI-383).
//
// The lists are part of what a version of the page says. To change one, make a
// new version of the page and keep the old list for the older ones, or approvals
// from before stop checking out.

// ubxPublisher has the schemas of ubx's own providers.
const ubxPublisher = "ubiquex"

// terraformPublishers are large publishers of Terraform's providers, by their
// namespaces. One that is not here is not worse for it. integrations is GitHub's.
var terraformPublishers = []string{
	"aliyun", "auth0", "azure", "cloudflare", "confluentinc", "databricks", "datadog", "digitalocean", "elastic", "fastly", "gitlabhq", "grafana",
	"hashicorp", "hetznercloud", "integrations", "linode", "mongodb", "newrelic", "okta", "oracle", "pagerduty", "snowflakedb",
}

// publisher is who a source is from, and what it is called there.
func (p *SettingsProvider) publisher() (from, name string) {
	parts := strings.Split(p.Source, "/")
	if len(parts) < 2 {
		return "", p.Source
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

// known reports whether ubx knows the publisher of p. If not, like is the one it
// knows whose name p's looks like, or "".
func (p *SettingsProvider) known() (known bool, like string) {
	from, _ := p.publisher()
	if p.Kind == ProviderUbx {
		return from == ubxPublisher, looksLike(from, []string{ubxPublisher})
	}
	return slices.Contains(terraformPublishers, from), looksLike(from, append([]string{ubxPublisher}, terraformPublishers...))
}

// looksLike is the one of known that a person could take name for, or "". It is
// "" for one of them itself.
func looksLike(name string, known []string) string {
	if slices.Contains(known, name) {
		return ""
	}
	seen := asSeen(name)
	for _, k := range known {
		as := asSeen(k)
		switch {
		case seen == as,
			len(as) >= 5 && strings.Contains(seen, as),
			len(as) >= 5 && oneSlip(seen, as):
			return k
		}
	}
	return ""
}

// asSeen is name with one letter for those that look alike, and without what the
// eye skips. Only lower case letters, digits, - and _ get here (sourcePart).
func asSeen(name string) string {
	one := strings.NewReplacer("-", "", "_", "", "0", "o", "1", "l", "i", "l", "j", "l", "5", "s", "8", "b", "2", "z").Replace(name)
	return strings.NewReplacer("rn", "m", "vv", "w", "cl", "d").Replace(one)
}

// oneSlip reports whether a becomes b with one letter more, one less, another
// one, or two next to each other swapped.
func oneSlip(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 {
		return false
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	if len(a) < len(b) {
		return a[i:] == b[i+1:]
	}
	if i == len(a) || a[i+1:] == b[i+1:] {
		return true
	}
	return i+1 < len(a) && a[i] == b[i+1] && a[i+1] == b[i] && a[i+2:] == b[i+2:]
}
