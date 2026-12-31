package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-420. ubx init --set.

// eight is what each of ubx's own providers declares (ADR 0025).
var eight = map[string]struct {
	settings []obj
	set      []string
	needs    []string // what init has to be told
	config   string
}{
	"aws":          {[]obj{needed("region"), takes("account_id")}, []string{"region=eu-central-1", "account_id=123456789012"}, []string{"region"}, `{"account_id":"123456789012","region":"eu-central-1"}`},
	"azure":        {[]obj{needed("subscription_id"), takes("tenant_id")}, []string{"subscription_id=0a", "tenant_id=0b"}, []string{"subscription_id"}, `{"subscription_id":"0a","tenant_id":"0b"}`},
	"google":       {[]obj{needed("project")}, []string{"project=one"}, []string{"project"}, `{"project":"one"}`},
	"cloudflare":   {[]obj{needed("account_id")}, []string{"account_id=0123"}, []string{"account_id"}, `{"account_id":"0123"}`},
	"github":       {[]obj{needed("owner"), takes("server")}, []string{"owner=acme"}, []string{"owner"}, `{"owner":"acme"}`},
	"kubernetes":   {[]obj{needed("server"), takes("namespace")}, []string{"server=https://a.example:6443?x=y", "namespace=web"}, []string{"server"}, `{"namespace":"web","server":"https://a.example:6443?x=y"}`},
	"datadog":      {[]obj{takes("site")}, []string{"site=datadoghq.eu"}, nil, `{"site":"datadoghq.eu"}`},
	"digitalocean": {[]obj{takes("team_uuid")}, []string{"team_uuid=0c"}, nil, `{"team_uuid":"0c"}`},
}

func takes(name string) obj {
	return obj{"name": name, "type": "string", "description": "What " + name + " is."}
}

func needed(name string) obj {
	s := takes(name)
	s["required"] = true
	return s
}

// initWith is ubx init for a new stack, somebody saying yes, and what the ledger
// has as the provider then.
func initWith(t *testing.T, args ...string) (provider map[string]core.ProviderSettings, said string, err error) {
	t.Helper()
	root := t.TempDir()
	out, err := runUbxTTY(t, "yes\n", nil, append([]string{"init", "--name", "payments", "--ledger", root}, args...)...)
	if err != nil {
		if got := snapshot(t, root); len(got) > 0 {
			t.Errorf("it refused, and wrote %v", got)
		}
		return nil, out + errText(err), err
	}
	from, err := core.Open(root).Settings()
	if err != nil {
		t.Fatal(err)
	}
	provider = map[string]core.ProviderSettings{}
	for _, p := range from.Settings.After.Providers {
		provider[p.RecordedName()] = p.Config
	}
	return provider, out, nil
}

func setFlags(set []string) (args []string) {
	for _, s := range set {
		args = append(args, "--set", s)
	}
	return args
}

// TestInitSet_EachOfTheEight begins a stack. Without the settings that it needs, the
// refusal says each flag, with what the provider says that it is.
func TestInitSet_EachOfTheEight(t *testing.T) {
	v := newOwnVault(t)
	for name, c := range eight {
		v.publishesAs(t, name, "ubiquex", "2.0.0", nil, c.settings)
	}
	for name, c := range eight {
		t.Run(name, func(t *testing.T) {
			from := []string{"--provider", "ubiquex/" + name + "@2.0.0"}
			got, _, err := initWith(t, append(from, setFlags(c.set)...)...)
			if err != nil || jsonOf(t, got[name]) != c.config {
				t.Errorf("%v, %v", got, err)
			}
			_, said, err := initWith(t, from...)
			if (err != nil) != (len(c.needs) > 0) {
				t.Fatalf("without a setting: %v", err)
			}
			for _, s := range c.needs {
				saysAll(t, "the refusal", said, []string{s + " has to be said", "What " + s + " is.", "--set " + s + "=<value>"})
			}
		})
	}
}

// TestInitSet_SeveralProviders: a setting that only one of them has needs no name in
// front, and one that more have does.
func TestInitSet_SeveralProviders(t *testing.T) {
	v := newOwnVault(t)
	for _, name := range []string{"aws", "cloudflare", "github"} {
		v.publishesAs(t, name, "ubiquex", "2.0.0", nil, eight[name].settings)
	}
	both := []string{"--provider", "ubiquex/aws@2.0.0", "--provider", "ubiquex/cloudflare@2.0.0", "--provider", "ubiquex/github@2.0.0"}
	with := func(set ...string) []string { return append(slices.Clone(both), setFlags(set)...) }

	got, _, err := initWith(t, with("region=eu-central-1", "cloudflare.account_id=0123", "ubiquex/github.owner=acme")...)
	if want := `{"aws":{"region":"eu-central-1"},"cloudflare":{"account_id":"0123"},"github":{"owner":"acme"}}`; err != nil || jsonOf(t, got) != want {
		t.Errorf("%s, %v", jsonOf(t, got), err)
	}
	for name, c := range map[string]struct{ set, says []string }{
		"two can have it":      {[]string{"region=a", "owner=b", "account_id=0123"}, []string{"--set account_id: more than one", "--set aws.account_id=<value>, --set cloudflare.account_id=<value>"}},
		"what is missing":      {[]string{"region=a"}, []string{"--set cloudflare.account_id=<value>", "--set github.owner=<value>"}},
		"said in both ways":    {[]string{"region=a", "aws.region=b", "cloudflare.account_id=0", "owner=c"}, []string{"there is another --set for this setting of aws"}},
		"not one of that one":  {[]string{"region=a", "cloudflare.account_id=0", "owner=c", "github.region=b"}, []string{"region"}},
		"not one of any":       {[]string{"region=a", "cloudflare.account_id=0", "owner=c", "regoin=b"}, []string{"--set regoin: none of the providers has a setting regoin"}},
		"a provider not there": {[]string{"azure.region=a"}, []string{`--provider names no "azure"`, "aws, cloudflare, github"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, said, err := initWith(t, with(c.set...)...)
			if exitCode(err) != 2 {
				t.Fatal(err)
			}
			saysAll(t, "the refusal", said, c.says)
		})
	}
}

// TestInitSet_OfTerraforms is text: nothing says yet what it takes. ubx's own with a
// setting of the same name makes it one that needs the name in front.
func TestInitSet_OfTerraforms(t *testing.T) {
	v := newOwnVault(t)
	v.publishesAs(t, "aws", "ubiquex", "2.0.0", nil, eight["aws"].settings)
	pub := newPublished(t)
	pub.has(map[string][]string{"acme/widgets": {"1.4.0"}, "acme/gadgets": {"1.4.0"}, "ubiquex/ubx-schema-aws": {"2.0.0"}})
	got, _, err := initWith(t, "--provider", "acme/widgets@1.4.0", "--set", "region=eu-west-1", "--set", "acme/widgets.retries=3", "--set", "quick=true")
	if want := `{"acme/widgets":{"quick":"true","region":"eu-west-1","retries":"3"}}`; err != nil || jsonOf(t, got) != want {
		t.Errorf("%s, %v", jsonOf(t, got), err)
	}
	for other, name := range map[string]string{"ubiquex/aws@2.0.0": "aws", "acme/gadgets@1.4.0": "acme/gadgets"} {
		_, said, err := initWith(t, "--provider", "acme/widgets@1.4.0", "--provider", other, "--set", "region=eu-west-1")
		if exitCode(err) != 2 {
			t.Fatal(err)
		}
		saysAll(t, "the refusal", said, []string{"--set region: more than one", "--set acme/widgets.region=<value>", "--set " + name + ".region=<value>"})
	}
}

// TestInitSet_ByTheSchema: a number and true and false are that in the ledger, and
// what the flag can't say is refused without the value.
func TestInitSet_ByTheSchema(t *testing.T) {
	v := newOwnVault(t)
	v.publishesAs(t, "store", "ubiquex", "2.0.0", nil, append(slices.Clone(vaultSettings), obj{"name": "quick", "type": "bool"}))
	with := func(set ...string) []string {
		return append([]string{"--provider", "ubiquex/store@2.0.0", "--set", "region=007"}, setFlags(set)...)
	}
	got, _, err := initWith(t, with("retries=12345678901234567890", "quick=false")...)
	if want := `{"store":{"quick":false,"region":"007","retries":12345678901234567890}}`; err != nil || jsonOf(t, got) != want {
		t.Errorf("%s, %v", jsonOf(t, got), err)
	}
	for set, says := range map[string]string{
		"retries=" + ownToken:           "--set retries has to be a number",
		"retries=1,\"m\":2":             "--set retries has to be a number",
		"retries=\"1\"":                 "--set retries has to be a number",
		"quick=" + ownToken:             "--set quick has to be true or false",
		"labels=" + ownToken:            "--set labels: this setting is more than one value",
		"token=" + ownToken:             "token is written out",
		"nothing=" + ownToken:           "none of the providers has a setting nothing",
		"store.nothing=" + ownToken:     "nothing",
		"other.region=" + ownToken:      `--provider names no "other"`,
		ownToken:                        "without a setting and a value",
		"token={\"$secret\":\"login\"}": "token is written out",
	} {
		_, said, err := initWith(t, with(set)...)
		if exitCode(err) != 2 || !strings.Contains(said, says) {
			t.Errorf("%s: %v", set, err)
		}
		if strings.Contains(said, ownToken) {
			t.Errorf("%s: the refusal has the value:\n%s", set, said)
		}
	}
	_, said, _ := initWith(t, with("token="+ownToken)...)
	saysAll(t, "the refusal of a secret", said, []string{"--set can't name one", "ubx mcp"})
}
