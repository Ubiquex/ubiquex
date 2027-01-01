package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// UBI-423. One provider that can't be loaded doesn't stop the rest of the stack.

// oneBroken is a stack with vault and acme/widgets that has b of vault and a of
// widgets. Then the one called gone can't be downloaded any more, and the server is
// another one that has nothing kept.
func oneBroken(t *testing.T, gone string) (*recordedStack, *changeHarness) {
	t.Helper()
	s, h := servedWithSettings(t)
	h.applied(t, vaultAs("b", "create", obj{"note": "one"}), widgetAs("create", "a", "prod"))
	was := http.DefaultTransport
	http.DefaultTransport = &localOnly{next: was}
	t.Cleanup(func() { http.DefaultTransport = was })
	lose(t, gone, "1.4.0")
	h = s.served(t)
	s.started(t)
	s.configured(t)
	return s, h
}

// lose takes a version of a provider out of the mirror.
func lose(t *testing.T, name, version string) {
	t.Helper()
	at := filepath.Join(os.Getenv("UBX_PROVIDER_MIRROR"), name, version)
	if name == "vault" {
		at = filepath.Join(os.Getenv("UBX_SCHEMA_MIRROR"), "ubiquex", "vault", version)
	}
	if _, err := os.Stat(at); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(at); err != nil {
		t.Fatal(err)
	}
}

const (
	vaultB  = "payments.fake_vault.b"
	widgetA = "payments.fake_widget.a"
)

// sides is each way round: the one that is gone, and the one that is left.
var sides = []struct {
	gone, left         string
	goneType, leftType string
	goneAddr, leftAddr string
}{
	{"acme/widgets", "vault", "fake_widget", "fake_vault", widgetA, vaultB},
	{"vault", "acme/widgets", "fake_vault", "fake_widget", vaultB, widgetA},
}

func resourceOf(typ, op, name, value string) obj {
	if typ == "fake_vault" {
		return vaultAs(name, op, obj{"note": value})
	}
	return widgetAs(op, name, value)
}

// TestOneBroken_ThroughTheTools: schema answers for the one that is left and names the
// other, and a change with the one that is left is planned, approved and applied.
func TestOneBroken_ThroughTheTools(t *testing.T) {
	for _, side := range sides {
		t.Run(side.gone, func(t *testing.T) {
			s, h := oneBroken(t, side.gone)
			named := func(what string, not []notLoadedJSON) {
				t.Helper()
				if len(not) != 1 || not[0].Source != side.gone || not[0].Version != "1.4.0" || !strings.Contains(not[0].Reason, "acquire") {
					t.Errorf("%s names %+v", what, not)
				}
			}

			list := h.schema(t)
			named("the list", list.NotLoaded)
			if len(list.Providers) != 1 || list.Providers[0].Source != side.left || !slices.Equal(list.Providers[0].ResourceTypes, []string{side.leftType}) {
				t.Errorf("%+v", list.Providers)
			}
			named("the short list", list.shorter().(schemaListJSON).NotLoaded)
			var found schemaSearchJSON
			callToolJSON(t, h.session, "schema", obj{"stack": "payments", "search": "fake"}, &found)
			named("the search", found.NotLoaded)
			var one schemaTypeJSON
			callToolJSON(t, h.session, "schema", obj{"stack": "payments", "type": side.leftType}, &one)
			named("the type", one.NotLoaded)
			if one.Provider != side.left || one.Block == nil {
				t.Errorf("%+v", one)
			}
			for what, args := range map[string]obj{
				"its type":     {"type": side.goneType},
				"its name":     {"provider": side.gone},
				"both":         {"provider": side.gone, "type": side.goneType},
				"a search":     {"provider": side.gone, "search": "fake"},
				"another type": {"type": "fake_nothing"},
			} {
				args["stack"] = "payments"
				saysAll(t, "schema with "+what, callToolError(t, h.session, "schema", args), []string{side.gone, "could", "nobody knows what", "acquire"})
			}
			s.started(t)

			p := h.plan(t, change("another value", resourceOf(side.leftType, "modify", side.leftAddr[len(side.leftAddr)-1:], "two"), resourceOf(side.leftType, "create", "c", "new")))
			saysAll(t, "next", p.Next, []string{"Not every provider of the stack could be loaded, and this plan uses none of those: " + side.gone, "acquire"})
			h.approveAll(t, p)
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
				t.Fatalf("%s: %s", out.Outcome, jsonOf(t, out))
			}
			if got := s.started(t); strings.Contains(got, strings.TrimPrefix(side.gone, "acme/")) {
				t.Errorf("started %s", got)
			}
			p = h.plan(t, obj{"intent": obj{"summary": "take c away"}, "destroys": []any{"payments." + side.leftType + ".c"}})
			h.approveAll(t, p)
			if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
				t.Errorf("%s: %s", out.Outcome, jsonOf(t, out))
			}

			for what, intent := range map[string]obj{
				"a create":  change("one of its", resourceOf(side.goneType, "create", "c", "new")),
				"a modify":  change("one of its", resourceOf(side.goneType, "modify", side.goneAddr[len(side.goneAddr)-1:], "two")),
				"a destroy": {"intent": obj{"summary": "one of its"}, "destroys": []any{side.goneAddr}},
				"with the other one named": change("one of its", func() obj {
					r := resourceOf(side.goneType, "create", "c", "new")
					r["provider"] = obj{"source": side.left}
					return r
				}()),
			} {
				said := callToolError(t, h.session, "plan", planArgs("payments", intent))
				saysAll(t, what, said, []string{side.goneType, side.gone + ": ", "could not be loaded", "acquire"})
				if strings.Contains(said, "no such type") {
					t.Errorf("%s says that there is no such type: %s", what, said)
				}
			}
			ref := resourceOf(side.leftType, "create", "d", "x")
			ref["config"].(obj)["name"] = obj{"$ref": obj{"to": side.goneAddr + ".name"}}
			saysAll(t, "a reference", callToolError(t, h.session, "plan", planArgs("payments", change("refer to it", ref))), []string{"what is sensitive in " + side.goneAddr + " is not known", side.gone})

			out, _ := scanCall(t, h.session, nil)
			for _, r := range out.Resources {
				if r.Address == side.goneAddr {
					if r.Status != scanUnreadable || !strings.Contains(r.Reason, "acquire") {
						t.Errorf("%+v", r)
					}
				} else if r.Status != scanClean {
					t.Errorf("%+v", r)
				}
			}
			s.ok(t, "verify")
		})
	}
}

// TestOneBroken_ApplyIsRefused: what was approved for the provider that is gone is not
// done by another one, and nothing else of that change is lost.
func TestOneBroken_ApplyIsRefused(t *testing.T) {
	_, h := servedWithSettings(t)
	was := http.DefaultTransport
	http.DefaultTransport = &localOnly{next: was}
	t.Cleanup(func() { http.DefaultTransport = was })
	p := h.plan(t, change("one of each", vaultAs("b", "create", obj{"note": "one"}), widgetAs("create", "a", "prod")))
	h.approveAll(t, p)
	lose(t, "acme/widgets", "1.4.0")
	out := h.apply(t, p.ProposalHash)
	if state, _ := entryOf(t, out, vaultB).LastState(); state != core.ResourceApplied {
		t.Errorf("the one that could be applied is %s", state)
	}
	if state, _ := entryOf(t, out, widgetA).LastState(); state == core.ResourceApplied || state == core.ResourceUnknownPostTimeout {
		t.Errorf("the other one is %s", state)
	}
	if out.Outcome != "partially_applied" || !strings.Contains(jsonOf(t, out), "acquire acme/widgets@1.4.0") {
		t.Errorf("%s: %s", out.Outcome, jsonOf(t, out))
	}
}

// TestOneBroken_Settings: settings that take the broken provider away, or give it
// another version, are planned and approved, and the stack is whole again.
func TestOneBroken_Settings(t *testing.T) {
	for _, side := range sides {
		t.Run("another version of "+side.gone, func(t *testing.T) {
			_, h := oneBroken(t, side.gone)
			h.settled(t, obj{"providers": obj{side.gone: obj{"version": "1.5.0"}}})
			if list := h.schema(t); len(list.Providers) != 2 || list.NotLoaded != nil {
				t.Errorf("%+v", list)
			}
			h.applied(t, resourceOf(side.goneType, "modify", side.goneAddr[len(side.goneAddr)-1:], "two"))
		})
	}
	t.Run("without it", func(t *testing.T) {
		s, h := servedWithSettings(t)
		h.applied(t, widgetAs("create", "a", "prod"))
		was := http.DefaultTransport
		http.DefaultTransport = &localOnly{next: was}
		t.Cleanup(func() { http.DefaultTransport = was })
		lose(t, "vault", "1.4.0")
		h = s.served(t)
		h.settled(t, obj{"providers": obj{"vault": nil}})
		if list := h.schema(t); len(list.Providers) != 1 || list.NotLoaded != nil {
			t.Errorf("%+v", list)
		}
		h.applied(t, widgetAs("modify", "a", "test"))
	})
}

// TestOneBroken_Commands: the same for what a person types.
func TestOneBroken_Commands(t *testing.T) {
	s, _ := oneBroken(t, "acme/widgets")
	intent := intentOf(t, "payments", vaultAs("b", "modify", obj{"note": "two"}))
	for _, name := range []string{"resolve", "plan"} {
		saysAll(t, name, s.ok(t, name, intent), []string{"note: the provider acme/widgets could not be loaded, and this plan doesn't use it: ", "acquire"})
		out, err := s.run(t, name, intentOf(t, "payments", widgetAs("modify", "a", "test")))
		if err == nil {
			t.Fatalf("%s went on:\n%s", name, out)
		}
		saysAll(t, name+" of one of its", err.Error(), []string{"acme/widgets: ", "could not be loaded"})
	}
	s.applied(t, vaultAs("b", "modify", obj{"note": "two"}))
	out, _ := s.run(t, "scan")
	saysAll(t, "scan", out, []string{widgetA, "acquire acme/widgets@1.4.0"})

	// Resources that the ledger has no provider for.
	tfstate := filepath.Join(t.TempDir(), "payments.tfstate")
	writeFile(t, tfstate, `{"version":4,"terraform_version":"1.9.0","resources":[
		{"mode":"managed","type":"fake_vault","name":"c","provider":"x","instances":[{"attributes":{"id":"vault-vault-b","name":"vault-b"}}]},
		{"mode":"managed","type":"fake_widget","name":"d","provider":"x","instances":[{"attributes":{"id":"widget-d","name":"widget-d"}}]}]}`)
	out, err := s.run(t, "scan", "--all", "--tfstate", tfstate)
	if err == nil || !strings.Contains(err.Error(), "1 resource(s) skipped") {
		t.Errorf("scan --all: %v", err)
	}
	saysAll(t, "scan --all", out, []string{"adopted: payments.fake_vault.c", "skipped: payments.fake_widget.d", "acme/widgets: ", "could not be loaded"})
}

// TestLoadStackSchemas_NotLoaded: what stops all of it, and that one of ubx's own that
// is broken is not replaced by Terraform's of the same name.
func TestLoadStackSchemas_NotLoaded(t *testing.T) {
	terraform, own := fetchThirdpartySchema, fetchDynamicSchema
	t.Cleanup(func() { fetchThirdpartySchema, fetchDynamicSchema = terraform, own })
	gone := errors.New("404 Not Found")
	var asked []string
	schemas := map[string]*provider.Schemas{"hashicorp/aws": fakeSchemas("aws_sqs_queue"), "hashicorp/random": fakeSchemas("random_id")}
	fetchThirdpartySchema = func(_ context.Context, source, _ string, _ *stackSecrets, _ *schemaCache, _ *startedProviders) (*provider.Schemas, error) {
		asked = append(asked, source)
		if s := schemas[source]; s != nil {
			return s, nil
		}
		return nil, gone
	}
	fetchDynamicSchema = func(context.Context, string, map[string]any, *stackSecrets, *schemaCache, *startedProviders) (*provider.Schemas, error) {
		return nil, gone
	}
	cfg := &Config{settingsFrom: "a proposal", Providers: map[string]map[string]any{"aws": {"source": "ubiquex/aws", "version": "1.4.0"}},
		ThirdpartyProviders: map[string]string{"hashicorp/aws": "6.60.0", "hashicorp/random": "3.6.0"}}
	load := func(ctx context.Context) ([]stackSchema, error) {
		return loadStackSchemas(ctx, cfg, noSecrets(), nil, nil)
	}
	got, err := load(context.Background())
	if err != nil || len(got) != 2 || got[0].Source != "aws" || got[0].notLoaded != gone || got[1].Source != "hashicorp/random" {
		t.Errorf("%+v, %v", got, err)
	}
	if !slices.Equal(asked, []string{"hashicorp/random"}) {
		t.Errorf("asked for %s", asked)
	}

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := load(ended); err == nil || !strings.Contains(err.Error(), "provider aws: ") {
		t.Errorf("a call that ended: %v", err)
	}

	schemas["hashicorp/random"] = &provider.Schemas{Provider: &provider.Schema{Block: provider.Block{Attributes: []provider.Attribute{{Name: "seed", Sensitive: true}}}}}
	cfg.ProviderConfigs = map[string]map[string]any{"hashicorp/random": {"seed": "typed"}}
	if _, err := load(context.Background()); err == nil || !strings.Contains(err.Error(), "have a value written out for seed") {
		t.Errorf("a secret that is written out: %v", err)
	}

	delete(schemas, "hashicorp/random")
	if _, err := load(context.Background()); !errors.Is(err, gone) {
		t.Errorf("none could be loaded: %v", err)
	}
}
