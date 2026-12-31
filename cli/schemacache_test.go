package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// kept asks c for the schema of what, and says whether it was read. The digest is
// what digests has, one after the other, and the last one from then on.
func kept(t *testing.T, c *schemaCache, what schemaKey, program string, digests ...string) (schemas *provider.Schemas, read bool) {
	t.Helper()
	digest := func() (string, error) {
		d := digests[0]
		if len(digests) > 1 {
			digests = digests[1:]
		}
		return d, nil
	}
	schemas, err := c.get(t.Context(), what, digest, program, func(context.Context) (*provider.Schemas, string, error) {
		read = true
		from := program
		if from == "" {
			from = "old"
		}
		return &provider.Schemas{}, from, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return schemas, read
}

// TestSchemaCache_NeverAnother: a schema is taken for the source, version, digest
// and name that it was read with, and for nothing else.
func TestSchemaCache_NeverAnother(t *testing.T) {
	c := newSchemaCache()
	what := schemaKey{name: "n", source: "s", version: "1.0.0"}
	first, read := kept(t, c, what, "", "d")
	if !read {
		t.Fatal("it was there before it was read")
	}
	if again, read := kept(t, c, what, "", "d"); read || again != first {
		t.Error("the same one was read again")
	}
	for name, other := range map[string]schemaKey{
		"name": {name: "m", source: "s", version: "1.0.0"}, "source": {name: "n", source: "t", version: "1.0.0"}, "version": {name: "n", source: "s", version: "1.0.1"},
	} {
		if got, read := kept(t, c, other, "", "d"); !read || got == first {
			t.Errorf("another %s got the schema that was kept", name)
		}
	}
	if got, read := kept(t, c, what, "", "e"); !read || got == first {
		t.Error("another digest got the schema that was kept")
	}

	// A snapshot that is replaced while the provider reads it.
	replaced := schemaKey{source: "replaced"}
	kept(t, c, replaced, "", "before", "after")
	for _, digest := range []string{"before", "after"} {
		if _, read := kept(t, c, replaced, "", digest); !read {
			t.Errorf("a schema that was read while the snapshot changed was kept for the digest %s", digest)
		}
	}
}

// TestSchemaCache_AnotherProgram: whoever has a provider running gets what that
// one says, and so does everybody after it.
func TestSchemaCache_AnotherProgram(t *testing.T) {
	c, what := newSchemaCache(), schemaKey{source: "s"}
	old, _ := kept(t, c, what, "", "d")
	if got, read := kept(t, c, what, "old", "d"); read || got != old {
		t.Error("the program that the schema is from was asked again")
	}
	newer, read := kept(t, c, what, "new", "d")
	if !read || newer == old {
		t.Error("another program was not asked")
	}
	if got, read := kept(t, c, what, "", "d"); read || got != newer {
		t.Error("what the newer program said wasn't kept")
	}
}

// TestSchemaCache_KeepsNoError: a failure is not remembered, and a command keeps
// nothing at all.
func TestSchemaCache_KeepsNoError(t *testing.T) {
	c, what, no := newSchemaCache(), schemaKey{source: "s"}, errors.New("no")
	digest := func() (string, error) { return "d", nil }
	fails := func(context.Context) (*provider.Schemas, string, error) { return nil, "", no }
	if _, err := c.get(t.Context(), what, digest, "", fails); !errors.Is(err, no) {
		t.Fatal(err)
	}
	if _, read := kept(t, c, what, "", "d"); !read {
		t.Error("it wasn't asked again after an error")
	}
	if _, err := c.get(t.Context(), what, func() (string, error) { return "", no }, "", fails); !errors.Is(err, no) {
		t.Error(err)
	}
	for range 2 {
		if _, read := kept(t, nil, what, "", "d"); !read {
			t.Error("kept without a server")
		}
	}
}

// TestSchemaCache_OneReads: of two calls that want the same schema at once, one
// reads it. The other waits, but not longer than its own time.
func TestSchemaCache_OneReads(t *testing.T) {
	c, what := newSchemaCache(), schemaKey{source: "s"}
	digest := func() (string, error) { return "d", nil }
	reading, goOn, first := make(chan struct{}), make(chan struct{}), make(chan *provider.Schemas)
	go func() {
		schemas, _ := c.get(context.Background(), what, digest, "", func(context.Context) (*provider.Schemas, string, error) {
			close(reading)
			<-goOn
			return &provider.Schemas{}, "", nil
		})
		first <- schemas
	}()
	<-reading
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.get(over, what, digest, "", nil); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "another call") {
		t.Errorf("%v", err)
	}
	if _, read := kept(t, c, schemaKey{source: "other"}, "", "d"); !read {
		t.Error("another schema had to wait")
	}
	second := make(chan *provider.Schemas)
	go func() {
		schemas, _ := c.get(context.Background(), what, digest, "", func(context.Context) (*provider.Schemas, string, error) {
			t.Error("the second read it as well")
			return nil, "", nil
		})
		second <- schemas
	}()
	close(goOn)
	if one, two := <-first, <-second; one == nil || one != two {
		t.Errorf("%p and %p", one, two)
	}
}

// TestSchemaCache_Limit: the one that wasn't used for the longest time goes.
func TestSchemaCache_Limit(t *testing.T) {
	c := newSchemaCache()
	of := func(i int) schemaKey { return schemaKey{version: fmt.Sprint(i)} }
	for i := range maxKeptSchemas {
		kept(t, c, of(i), "", "d")
	}
	kept(t, c, of(0), "", "d")
	kept(t, c, of(maxKeptSchemas), "", "d")
	if len(c.kept) != maxKeptSchemas {
		t.Errorf("%d are kept", len(c.kept))
	}
	for i, want := range map[int]bool{0: false, 2: false, maxKeptSchemas: false} {
		if _, read := kept(t, c, of(i), "", "d"); read != want {
			t.Errorf("%d was read: %v", i, read)
		}
	}
	if _, read := kept(t, c, of(1), "", "d"); !read {
		t.Error("the one that wasn't used for the longest time is still there")
	}
}

// startsAndAsks is how often a provider was started, and asked for its schema,
// since it was last called.
func (s *pinnedStack) startsAndAsks(t *testing.T, asked string) string {
	t.Helper()
	count := func(path string) int {
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_ = os.Remove(path)
		return strings.Count(string(raw), "\n")
	}
	return fmt.Sprintf("%d started, %d asked", count(s.log), count(asked))
}

// TestMCP_ASchemaIsReadOnce: a running server asks for the schema of a version
// once, whatever tool needs it, and again as soon as what the provider is started
// with is something else.
func TestMCP_ASchemaIsReadOnce(t *testing.T) {
	for kind := range pinnedKinds {
		t.Run(kind, func(t *testing.T) {
			s := newPinnedStack(t, kind)
			asked := filepath.Join(t.TempDir(), "asked")
			t.Setenv("FAKEPROVIDER_ASKED", asked)
			expect := func(what, want string) {
				t.Helper()
				if got := s.startsAndAsks(t, asked); got != want {
					t.Errorf("%s: %s, want %s", what, got, want)
				}
			}
			schema := func() {
				t.Helper()
				callToolJSON(t, s.session, "schema", map[string]any{"stack": "payments", "type": "fake_vault"}, &schemaTypeJSON{})
			}
			scan := func() (n int) {
				t.Helper()
				var out scanServedJSON
				callToolJSON(t, s.session, "scan", map[string]any{"stack": "payments"}, &out)
				return len(out.Resources)
			}
			schema()
			expect("the first call", "1 started, 1 asked")
			schema()
			created := s.planApproved(t, change("add b", vault("create", obj{"note": "one"})))
			expect("a schema and a plan", "0 started, 0 asked")
			if out := s.apply(t, created); out.Outcome != outcomeApplied {
				t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
			}
			expect("an apply", "1 started, 0 asked")
			scan()
			expect("a scan, which reads the resource", "1 started, 0 asked")

			// The version stays, and what is there under it doesn't.
			path := filepath.Join(os.Getenv("UBX_SCHEMA_MIRROR"), "ubiquex", "vault", "1.4.0", "members", "more.json")
			if kind == core.ProviderTerraform {
				path = filepath.Join(os.Getenv("UBX_PROVIDER_MIRROR"), "ubiquex", "vault", "1.4.0")
				if err := filepath.WalkDir(path, func(at string, d os.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						path = at
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			appendTo(t, path, "\n# more\n")
			schema()
			expect("something else under the same version", "1 started, 1 asked")
			schema()
			expect("and again", "0 started, 0 asked")

			other := core.SettingsProvider{Kind: kind, Source: "ubiquex/vault", Version: "1.5.0"}
			if kind == core.ProviderUbx {
				other.Name, other.Needs = "vault", fakeNeeds()
			}
			recordSettings(t, core.Open(s.root), "payments", with(other))
			schema()
			expect("another version", "1 started, 1 asked")
		})
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}
