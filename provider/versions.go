package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"golang.org/x/mod/semver"
)

// Which versions there are of a provider is asked where ubx downloads it from:
// registryAPIBase for one of Terraform's, and the releases of the schema for one
// of ubx's own (UBI-383). Another registry can have a version that this one does
// not, and ubx could not get it. Only a name goes out and only names and versions
// come back. Nothing is downloaded.

// ErrNotPublished means that the place was asked, and has nothing of that name.
var ErrNotPublished = errors.New("there is no such provider")

// versionsResponse is the part that ubx reads of a registry's answer to "list
// versions".
type versionsResponse struct {
	Versions []struct {
		Version string `json:"version"`
	} `json:"versions"`
}

// maxVersionsAnswer is how much of an answer is read.
const maxVersionsAnswer = 32 << 20

type versionsConfig struct {
	httpClient   *http.Client
	apiBase      string
	releasesBase string
}

// VersionsOption says to ask somewhere else, for a test.
type VersionsOption func(*versionsConfig)

// WithVersionsHTTPClient overrides http.DefaultClient.
func WithVersionsHTTPClient(c *http.Client) VersionsOption {
	return func(cfg *versionsConfig) { cfg.httpClient = c }
}

// WithVersionsAPIBase overrides registryAPIBase.
func WithVersionsAPIBase(base string) VersionsOption {
	return func(cfg *versionsConfig) { cfg.apiBase = base }
}

// WithReleasesAPIBase overrides githubAPIBase.
func WithReleasesAPIBase(base string) VersionsOption {
	return func(cfg *versionsConfig) { cfg.releasesBase = base }
}

func versionsFrom(opts []VersionsOption) versionsConfig {
	cfg := versionsConfig{httpClient: http.DefaultClient, apiBase: registryAPIBase, releasesBase: githubAPIBase}
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// Versions are the versions of one of Terraform's providers that ubx could use,
// the newest first: those of the registry and those in UBX_PROVIDER_MIRROR. After
// an error they are those in the mirror. src.Hostname is not used, as in Acquire.
func Versions(ctx context.Context, src Source, opts ...VersionsOption) ([]string, error) {
	cfg := versionsFrom(opts)
	versions := mirrored(providerMirrorEnv, src.Namespace, src.Type, func(version string) bool {
		return lookupMirror(src, version, runtime.GOOS, runtime.GOARCH) != ""
	})
	published, err := registryVersions(ctx, cfg, src)
	return newestFirst(append(versions, published...)), err
}

func registryVersions(ctx context.Context, cfg versionsConfig, src Source) ([]string, error) {
	url := fmt.Sprintf("%s/%s/%s/versions", cfg.apiBase, src.Namespace, src.Type)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("versions of %s/%s: %w", src.Namespace, src.Type, err)
	}
	resp, err := cfg.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("versions of %s/%s: %w", src.Namespace, src.Type, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrNotPublished, url)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("versions of %s/%s: %s answered %s", src.Namespace, src.Type, url, resp.Status)
	}
	var parsed versionsResponse
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, maxVersionsAnswer)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("versions of %s/%s: the answer of %s can't be read: %w", src.Namespace, src.Type, url, err)
	}
	if len(parsed.Versions) == 0 {
		return nil, fmt.Errorf("%w: %s lists zero versions", ErrNotPublished, url)
	}
	var out []string
	for _, v := range parsed.Versions {
		out = append(out, v.Version)
	}
	return out, nil
}

// SchemaVersions is Versions for one of ubx's own providers, whose version is
// that of its schema: the releases that AcquireSchema could download, and those
// in UBX_SCHEMA_MIRROR. want is a version that is asked for by itself if there
// are more releases than one answer has, unless it is no exact version. It can be
// empty.
func SchemaVersions(ctx context.Context, src SchemaSource, want string, opts ...VersionsOption) ([]string, error) {
	cfg := versionsFrom(opts)
	versions := mirrored(schemaMirrorEnv, src.Namespace, src.Type, func(version string) bool {
		return lookupSchemaMirror(src, version) != ""
	})
	releases, err := listReleases(ctx, cfg.httpClient, cfg.releasesBase, src.Namespace, src.repo())
	if err == nil && exact(want) && len(releases) == releasesInAnAnswer && !slices.ContainsFunc(releases, func(r githubRelease) bool { return r.TagName == "v"+want }) {
		var one *githubRelease
		if one, err = fetchRelease(ctx, cfg.httpClient, cfg.releasesBase, src.Namespace, src.repo(), "v"+want); err == nil {
			releases = append(releases, *one)
		} else if errors.Is(err, ErrSchemaNotFound) {
			err = nil
		}
	}
	for _, r := range releases {
		_, archive := r.asset(archiveFilename)
		_, sums := r.asset(checksumsFilename)
		if len(r.TagName) > 1 && r.TagName[0] == 'v' && archive && sums {
			versions = append(versions, r.TagName[1:])
		}
	}
	if err == nil && len(versions) == 0 {
		err = fmt.Errorf("%w: %s/%s/%s has no release of a schema", ErrNotPublished, src.Hostname, src.Namespace, src.repo())
	}
	return newestFirst(versions), err
}

// mirrored are the versions of a provider in the mirror that env names. A mirror
// comes before the place it stands for, so what is in it can be used.
func mirrored(env, namespace, name string, usable func(version string) bool) []string {
	dir := os.Getenv(env)
	if dir == "" {
		return nil
	}
	entries, _ := os.ReadDir(filepath.Join(dir, namespace, name))
	var out []string
	for _, e := range entries {
		if usable(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// newestFirst sorts versions and leaves out what is no exact one, as the settings
// of a stack need it, and what is there twice.
func newestFirst(versions []string) []string {
	out := slices.DeleteFunc(versions, func(v string) bool { return !exact(v) })
	slices.SortFunc(out, func(a, b string) int { return semver.Compare("v"+b, "v"+a) })
	return slices.Compact(out)
}

func exact(version string) bool { return semver.Canonical("v"+version) == "v"+version }

// Newest is the one of versions, which has the newest first, to take if nobody
// says which. A pre-release is newer than every release with a lower number, so
// it counts only if there is nothing else. It is empty if there are none.
func Newest(versions []string) string {
	for _, v := range versions {
		if semver.Prerelease("v"+v) == "" {
			return v
		}
	}
	if len(versions) == 0 {
		return ""
	}
	return versions[0]
}

// LatestVersion is the newest release that the registry has of src.
func LatestVersion(ctx context.Context, src Source, opts ...VersionsOption) (string, error) {
	versions, err := registryVersions(ctx, versionsFrom(opts), src)
	if err != nil {
		return "", err
	}
	latest := Newest(newestFirst(versions))
	if latest == "" {
		return "", fmt.Errorf("%w: no version that the registry lists of %s is one", ErrNotPublished, src)
	}
	return latest, nil
}
