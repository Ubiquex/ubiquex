package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/provider"
)

// searchedType is what a search looks at of one type: its description, and which
// words and phrases of the searches its attributes have. The texts of the attributes
// themselves are 2.8 MB, zipped, and change no place of any of the searches.
type searchedType struct {
	Description string      `json:"d,omitempty"`
	Attributes  *wordsFound `json:"a,omitempty"`
	Nested      *wordsFound `json:"n,omitempty"`
}

// wordsFound has a word once, and a phrase up to three times, in names and in texts.
type wordsFound struct {
	Names []string `json:"n,omitempty"`
	Texts []string `json:"t,omitempty"`
}

func (f *wordsFound) attributes() []provider.Attribute {
	if f == nil {
		return nil
	}
	var out []provider.Attribute
	for _, w := range f.Names {
		out = append(out, provider.Attribute{Name: strings.ReplaceAll(w, " ", "_")})
	}
	for _, w := range f.Texts {
		out = append(out, provider.Attribute{Description: w})
	}
	return out
}

type placedSearch struct {
	provider, search string
	types            []string // any of them is right
	place            int      // 0 if it is not among those that are returned
}

func readSearches(t *testing.T, file string) []placedSearch {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "search", file))
	if err != nil {
		t.Fatal(err)
	}
	var out []placedSearch
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			t.Fatalf("%s: %q", file, line)
		}
		place, err := strconv.Atoi(f[3])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, placedSearch{f[0], f[1], strings.Fields(f[2]), place})
	}
	return out
}

// readSearched has the schemas of each provider, as far as a search looks at them.
func readSearched(t *testing.T, file string) map[string]stackSchema {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "search", file))
	if err != nil {
		t.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if b, err = io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	var in map[string]map[string]searchedType
	if err := json.Unmarshal(b, &in); err != nil {
		t.Fatal(err)
	}
	out := map[string]stackSchema{}
	for name, types := range in {
		resources := map[string]*provider.Schema{}
		for typ, s := range types {
			attrs := append(s.Attributes.attributes(), provider.Attribute{NestedAttributes: s.Nested.attributes()})
			resources[typ] = &provider.Schema{Block: provider.Block{Description: s.Description, Attributes: attrs}}
		}
		out[name] = stackSchema{Source: name, Schemas: &provider.Schemas{Resources: resources}}
	}
	return out
}

func placeInSearch(t *testing.T, s placedSearch, in stackSchema) (int, []schemaFoundJSON) {
	t.Helper()
	for _, typ := range s.types {
		if in.Schemas.Resources[typ] == nil {
			t.Errorf("%s has no type %s", s.provider, typ)
		}
	}
	out, err := searchSchemas("payments", s.search, []stackSchema{in})
	if err != nil {
		t.Fatal(err)
	}
	return 1 + slices.IndexFunc(out.ResourceTypes, func(f schemaFoundJSON) bool { return slices.Contains(s.types, f.Type) }), out.ResourceTypes
}

// TestSchema_SearchOwnProviders: what people write, over all the types of ubx's own
// providers. searches.tsv has the place of each, so a change of the weights shows
// what it does to every one.
func TestSchema_SearchOwnProviders(t *testing.T) {
	searched := readSearched(t, "own.json.gz")
	first, three := 0, 0
	for _, s := range readSearches(t, "own.tsv") {
		place, found := placeInSearch(t, s, searched[s.provider])
		if place != s.place {
			t.Errorf("%s, %q: %v is at %d, and own.tsv has %d. The first are %v", s.provider, s.search, s.types, place, s.place, found[:min(4, len(found))])
		}
		if place == 1 {
			first++
		}
		if place >= 1 && place <= 3 {
			three++
		}
	}
	if first < 240 || three < 268 {
		t.Errorf("%d searches have the right type first, and %d among the first three", first, three)
	}
	for _, s := range []placedSearch{
		{"google", "gke", []string{"google_container_cluster"}, 1},
		{"google", "vm", []string{"google_compute_instance"}, 1},
		{"google", "vpc", []string{"google_compute_network"}, 1},
		{"azure", "vm", []string{"azure_compute_virtual_machine"}, 1},
		{"azure", "kubernetes cluster", []string{"azure_container_service_managed_cluster"}, 1},
		{"aws", "virtual machine", []string{"aws_instance"}, 1},
	} {
		if place, found := placeInSearch(t, s, searched[s.provider]); place != 1 {
			t.Errorf("%s, %q: %v is at %d: %v", s.provider, s.search, s.types, place, found[:min(4, len(found))])
		}
	}
}

// TestSchema_SearchTerraformProvider: the types of Terraform's providers have no other
// names in their descriptions, and most have no description at all. terraform.tsv has
// the places from before there were other names, and none may be worse.
func TestSchema_SearchTerraformProvider(t *testing.T) {
	searched := readSearched(t, "terraform.json.gz")
	for _, s := range readSearches(t, "terraform.tsv") {
		place, found := placeInSearch(t, s, searched[s.provider])
		if s.place != 0 && (place == 0 || place > s.place) {
			t.Errorf("%q: %v is at %d, and was at %d. The first are %v", s.search, s.types, place, s.place, found[:min(4, len(found))])
		}
	}
}

func TestOtherNames(t *testing.T) {
	for says, want := range map[string]string{
		"A cluster. Also called GKE cluster, GKE or K8s cluster.":          "[[gke cluster] [gke] [k8s cluster]]",
		"A rule. Also called firewall or SG. Use it to block or allow it.": "[[firewall] [sg]]",
		"A subnet. Also called subnetworks.":                               "[[subnetwork]]",
		"Manages a cluster (also known as AKS).":                           "[]",
		"":                                                                 "[]",
	} {
		if got := fmt.Sprint(otherNames(says)); got != want {
			t.Errorf("%q: %s, want %s", says, got, want)
		}
	}
}

// TestSchema_MakeSearched writes own.json.gz and terraform.json.gz again, if it is told where
// the schemas are: UBX_TEST_SEARCH_MIRROR is a directory that cmd/local-mirror of
// ubx-provider-dynamic made, and UBX_TEST_SEARCH_TERRAFORM a version of Terraform's
// provider for AWS. A new search in one of the lists needs it, for its words.
func TestSchema_MakeSearched(t *testing.T) {
	mirror, version := os.Getenv("UBX_TEST_SEARCH_MIRROR"), os.Getenv("UBX_TEST_SEARCH_TERRAFORM")
	if mirror == "" && version == "" {
		t.Skip("only to make the files again")
	}
	ctx := context.Background()
	schemas := func(program string, opts ...provider.Option) *provider.Schemas {
		c, err := provider.Launch(ctx, program, &stackSecrets{}, append(opts, provider.WithHandshakeTimeout(dynamicProviderHandshakeTimeout))...)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		s, err := c.Provider.Schema(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if mirror != "" {
		program, _ := filepath.Glob(filepath.Join(mirror, "programs", "*", "*", "ubx-provider-dynamic"))
		if len(program) != 1 {
			t.Fatalf("programs: %q", program)
		}
		writeSearched(t, "own", func(name string) *provider.Schemas {
			snapshot, _ := filepath.Glob(filepath.Join(mirror, "schemas", "ubiquex", name, "*"))
			if len(snapshot) != 1 {
				t.Fatalf("schemas of %s: %q", name, snapshot)
			}
			return schemas(program[0], provider.WithEnv("UBX_DYNAMIC_PROVIDER_NAME="+name, "UBX_SNAPSHOT_PATH="+snapshot[0]))
		})
	}
	if version != "" {
		writeSearched(t, "terraform", func(name string) *provider.Schemas {
			got, err := provider.Acquire(ctx, provider.Source{Hostname: "registry.opentofu.org", Namespace: "hashicorp", Type: name}, version, provider.WithCacheRoot(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			s := schemas(got.Path)
			// HashiCorp's texts are not copied. Six types have one.
			for _, r := range s.Resources {
				r.Block.Description = ""
			}
			return s
		})
	}
}

func writeSearched(t *testing.T, list string, schemas func(provider string) *provider.Schemas) {
	t.Helper()
	searches := map[string][][]string{}
	for _, s := range readSearches(t, list+".tsv") {
		searches[s.provider] = append(searches[s.provider], searchWords(s.search))
	}
	out := map[string]map[string]searchedType{}
	for name, all := range searches {
		words := map[string]bool{}
		for _, s := range all {
			for _, w := range s {
				words[w] = true
			}
		}
		// find adds what text has of the words and the phrases to into.
		find := func(into map[string]int, text string) {
			low, has := strings.ToLower(text), false
			for w := range words {
				if wordAt(low, w) >= 0 {
					into[w], has = 1, true
				}
			}
			for _, s := range all {
				if has && len(s) > 1 && (&typeSearch{words: s}).text(text).phrase {
					into[strings.Join(s, " ")]++
				}
			}
		}
		found := func(attrs []provider.Attribute) *wordsFound {
			names, texts := map[string]int{}, map[string]int{}
			for _, a := range attrs {
				find(names, strings.ReplaceAll(a.Name, "_", " "))
				find(texts, a.Description)
			}
			list := func(in map[string]int) (out []string) {
				for _, w := range slices.Sorted(maps.Keys(in)) {
					out = append(out, slices.Repeat([]string{w}, min(in[w], 3))...)
				}
				return out
			}
			if len(names)+len(texts) == 0 {
				return nil
			}
			return &wordsFound{list(names), list(texts)}
		}
		out[name] = map[string]searchedType{}
		for typ, s := range schemas(name).Resources {
			var nested []provider.Attribute
			for _, a := range s.Block.Attributes {
				nested = append(nested, a.NestedAttributes...)
			}
			out[name][typ] = searchedType{s.Block.Description, found(s.Block.Attributes), found(nested)}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var zipped bytes.Buffer
	w, _ := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("testdata", "search", list+".json.gz"), zipped.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
