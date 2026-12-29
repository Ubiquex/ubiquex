package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// versionsMux serves a fake "list versions" endpoint at
// /v1/providers/<namespace>/<type>/versions, returning versions verbatim
// -- mirrors acquire_test.go's own httptest.NewServer(mux) convention.
func versionsMux(t *testing.T, namespace, typ string, versions []string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/providers/"+namespace+"/"+typ+"/versions", func(w http.ResponseWriter, r *http.Request) {
		var resp versionsResponse
		for _, v := range versions {
			resp.Versions = append(resp.Versions, struct {
				Version string `json:"version"`
			}{Version: v})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})
	return httptest.NewServer(mux)
}

func TestLatestVersion_PicksHighestRealSemver(t *testing.T) {
	srv := versionsMux(t, "hashicorp", "aws", []string{"6.54.0", "6.57.1", "6.2.0", "6.56.0"})
	defer srv.Close()

	src := Source{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "aws"}
	got, err := LatestVersion(context.Background(), src, WithVersionsHTTPClient(srv.Client()), WithVersionsAPIBase(srv.URL+"/v1/providers"))
	if err != nil {
		t.Fatalf("LatestVersion: %v", err)
	}
	if got != "6.57.1" {
		t.Fatalf("LatestVersion = %q, want %q", got, "6.57.1")
	}
}

// TestLatestVersion_PrereleaseExcluded confirms a pre-release is never
// picked as "latest" over a real stable release, even one nominally
// higher (6.60.0-beta1 vs 6.57.1) -- real semver PRECEDENCE alone ranks
// 6.60.0-beta1 above 6.57.1 (a pre-release only ranks below its OWN
// associated stable release), so this needs the explicit pre-release
// filter, confirmed by first writing this test WITHOUT the filter and
// watching it fail exactly this way, not assumed correct from the
// library's own name.
func TestLatestVersion_PrereleaseExcluded(t *testing.T) {
	srv := versionsMux(t, "hashicorp", "aws", []string{"6.57.1", "6.60.0-beta1"})
	defer srv.Close()

	src := Source{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "aws"}
	got, err := LatestVersion(context.Background(), src, WithVersionsHTTPClient(srv.Client()), WithVersionsAPIBase(srv.URL+"/v1/providers"))
	if err != nil {
		t.Fatalf("LatestVersion: %v", err)
	}
	if got != "6.57.1" {
		t.Fatalf("LatestVersion = %q, want %q (a pre-release must never be picked over a real stable release)", got, "6.57.1")
	}
}

// TestLatestVersion_AllPrerelease_FallsBack confirms a provider with NO
// stable release at all still returns its own highest pre-release,
// rather than the zero-versions error -- the filter's own real edge case.
func TestLatestVersion_AllPrerelease_FallsBack(t *testing.T) {
	srv := versionsMux(t, "hashicorp", "aws", []string{"6.60.0-alpha1", "6.60.0-beta1"})
	defer srv.Close()

	src := Source{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "aws"}
	got, err := LatestVersion(context.Background(), src, WithVersionsHTTPClient(srv.Client()), WithVersionsAPIBase(srv.URL+"/v1/providers"))
	if err != nil {
		t.Fatalf("LatestVersion: %v", err)
	}
	if got != "6.60.0-beta1" {
		t.Fatalf("LatestVersion = %q, want %q", got, "6.60.0-beta1")
	}
}

func TestLatestVersion_ZeroVersions_Errors(t *testing.T) {
	srv := versionsMux(t, "hashicorp", "aws", nil)
	defer srv.Close()

	src := Source{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "aws"}
	_, err := LatestVersion(context.Background(), src, WithVersionsHTTPClient(srv.Client()), WithVersionsAPIBase(srv.URL+"/v1/providers"))
	if err == nil || !strings.Contains(err.Error(), "zero versions") {
		t.Fatalf("expected a zero-versions error, got: %v", err)
	}
}

func TestLatestVersion_RegistryError_Errors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/providers/hashicorp/aws/versions", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal error"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	src := Source{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "aws"}
	_, err := LatestVersion(context.Background(), src, WithVersionsHTTPClient(srv.Client()), WithVersionsAPIBase(srv.URL+"/v1/providers"))
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected a real registry-error to surface, got: %v", err)
	}
}

// TestVersions_AreAskedWhereTheyAreDownloaded: a registry that ubx does not
// download from can have a version that it could not get.
func TestVersions_AreAskedWhereTheyAreDownloaded(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.Method+" "+r.URL.String())
		body := `{"versions":[{"version":"1.0.0"}]}`
		if r.URL.Host == "api.github.com" {
			body = `[{"tag_name":"v2.0.0","assets":[{"name":"snapshot.tar.gz"},{"name":"SHA256SUMS"}]}]`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	for i := range 2 {
		var got []string
		var err error
		if i == 0 {
			got, err = Versions(context.Background(), Source{Namespace: "acme", Type: "widgets"}, WithVersionsHTTPClient(client))
		} else {
			got, err = SchemaVersions(context.Background(), SchemaSource{Namespace: "ubiquex", Type: "aws"}, "", WithVersionsHTTPClient(client))
		}
		if err != nil || len(got) != 1 {
			t.Errorf("%v %v", got, err)
		}
	}
	if latest, err := LatestVersion(context.Background(), Source{Namespace: "acme", Type: "widgets"}, WithVersionsHTTPClient(client)); latest != "1.0.0" || err != nil {
		t.Errorf("%v %v", latest, err)
	}
	want := []string{
		"GET " + registryAPIBase + "/acme/widgets/versions",
		"GET " + githubAPIBase + "/repos/ubiquex/ubx-schema-aws/releases?per_page=100",
		"GET " + registryAPIBase + "/acme/widgets/versions",
	}
	if !slices.Equal(asked, want) {
		t.Errorf("it asked %q, want %q", asked, want)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// mirrorOf writes a file for each path below a new directory, and returns that.
func mirrorOf(t *testing.T, paths ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, p := range paths {
		at := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestVersions_WhatIsInAMirrorCounts, also if nobody else can be asked, or
// knows the provider. What could not be used from there does not.
func TestVersions_WhatIsInAMirrorCounts(t *testing.T) {
	here := runtime.GOOS + "_" + runtime.GOARCH
	t.Setenv(providerMirrorEnv, mirrorOf(t, "acme/widgets/1.4.0/"+here+"/provider", "acme/widgets/1.5.0/"+here+"/provider", "acme/widgets/1.6.0/plan9_mips/provider", "acme/widgets/notes/"+here+"/provider"))
	t.Setenv(schemaMirrorEnv, mirrorOf(t, "ubiquex/vault/0.1.0/manifest.json", "ubiquex/vault/0.2.0/other"))
	src, own := Source{Namespace: "acme", Type: "widgets"}, SchemaSource{Namespace: "ubiquex", Type: "vault"}

	srv := versionsMux(t, "acme", "widgets", []string{"1.4.0", "2.0.0", "latest", "3.0", "3.0.0+built"})
	defer srv.Close()
	at := []VersionsOption{WithVersionsAPIBase(srv.URL + "/v1/providers"), WithReleasesAPIBase(srv.URL)}
	if got, err := Versions(context.Background(), src, at...); err != nil || !slices.Equal(got, []string{"2.0.0", "1.5.0", "1.4.0"}) {
		t.Errorf("%q %v", got, err)
	}
	if got, err := SchemaVersions(context.Background(), own, "", at...); !errors.Is(err, ErrNotPublished) || !slices.Equal(got, []string{"0.1.0"}) {
		t.Errorf("%q %v", got, err)
	}
	srv.Close()
	if got, err := Versions(context.Background(), src, at...); err == nil || errors.Is(err, ErrNotPublished) || !slices.Equal(got, []string{"1.5.0", "1.4.0"}) {
		t.Errorf("%q %v", got, err)
	}
}

func TestVersions_NotThereIsNotTheSameAsNotReached(t *testing.T) {
	for status, there := range map[int]bool{http.StatusNotFound: false, http.StatusForbidden: true, http.StatusTooManyRequests: true, http.StatusBadGateway: true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		at := []VersionsOption{WithVersionsAPIBase(srv.URL), WithReleasesAPIBase(srv.URL)}
		_, err := Versions(context.Background(), Source{Namespace: "acme", Type: "widgets"}, at...)
		_, ownErr := SchemaVersions(context.Background(), SchemaSource{Namespace: "ubiquex", Type: "vault"}, "1.0.0", at...)
		for _, err := range []error{err, ownErr} {
			if err == nil || errors.Is(err, ErrNotPublished) == there {
				t.Errorf("%d: %v", status, err)
			}
		}
		srv.Close()
	}
}

// TestSchemaVersions_AreThoseThatCouldBeDownloaded: of the releases of a repo,
// and with one that is not on the first page.
func TestSchemaVersions_AreThoseThatCouldBeDownloaded(t *testing.T) {
	release := func(tag string, assets ...string) string {
		var each []string
		for _, a := range assets {
			each = append(each, `{"name":"`+a+`"}`)
		}
		return `{"tag_name":"` + tag + `","assets":[` + strings.Join(each, ",") + `]}`
	}
	const archive, sums = "snapshot.tar.gz", "SHA256SUMS"
	list := []string{release("v1.2.0", archive, sums), release("v1.10.0", archive, sums), release("v1.11.0", archive), release("v1.12.0", sums), release("1.13.0", archive, sums), release("docs", archive, sums)}
	answers := map[string]string{}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if body, ok := answers[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	const repo = "/repos/ubiquex/ubx-schema-vault/releases"
	ask := func(want string) []string {
		t.Helper()
		got, err := SchemaVersions(context.Background(), SchemaSource{Namespace: "ubiquex", Type: "vault"}, want, WithReleasesAPIBase(srv.URL))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	answers[repo] = "[" + strings.Join(list, ",") + "]"
	answers[repo+"/tags/v0.1.0"] = release("v0.1.0", archive, sums)
	if got := ask("0.1.0"); !slices.Equal(got, []string{"1.10.0", "1.2.0"}) {
		t.Errorf("%q", got)
	}
	for i := len(list); i < releasesInAnAnswer; i++ {
		list = append(list, release(fmt.Sprintf("v2.0.%d", i), archive, sums))
	}
	answers[repo] = "[" + strings.Join(list, ",") + "]"
	if got := ask("0.1.0"); got[len(got)-1] != "0.1.0" || Newest(got) != "2.0.99" {
		t.Errorf("%q", got)
	}
	if got := ask("0.0.9"); slices.Contains(got, "0.0.9") {
		t.Errorf("%q", got)
	}
	// A version is a part of the address, so nothing else is asked for.
	asked = nil
	for _, want := range []string{"", "latest", "0.1", "../../../user", "0.1.0/../v2.0.99"} {
		ask(want)
	}
	if len(slices.Compact(asked)) != 1 {
		t.Errorf("it asked for %q", asked)
	}
}
