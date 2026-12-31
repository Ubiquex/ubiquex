package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"
)

// snapshotManifestFields is the minimal, real subset of manifest.json
// (ubx-provider-dynamic's own internal/snapshot package -- SaveSplit's
// own real, committed shape) this package ever needs to read directly.
// ubiquex deliberately never imports ubx-provider-dynamic's own Go
// packages (a separate module, launched only as a real subprocess over
// tfplugin) -- this is a small, independent, intentionally-minimal
// decode of the two real fields UBI-194's own version resolution needs,
// not a shared type kept in lockstep with that other repo's own struct.
type snapshotManifestFields struct {
	SchemaFormat int    `json:"schema_format"`
	Provider     string `json:"provider"`
	Version      string `json:"version"`

	// GeneratedByBinaryVersion is the post-UBI-249 name for what used to
	// be min_binary_version. The old name promised a floor the field has
	// never computed: it records which ubx-provider-dynamic binary CUT
	// the snapshot, which is a version known to work, not the lowest one
	// that would. The rename changed nothing about resolution.
	GeneratedByBinaryVersion string `json:"generated_by_binary_version"`

	// LegacyMinBinaryVersion is the pre-rename spelling, still read
	// because every ubx-schema-<provider> snapshot published before the
	// rename carries only this key -- confirmed against all eight real
	// published manifests, not assumed. Dropping this read would make
	// each of them resolve as absent and silently fall through to the
	// SchemaFormat bootstrap table below, downgrading cloudflare's real
	// 1.0.10 to 1.0.0 while logging a "published before UBI-194" line
	// that is not true of them.
	LegacyMinBinaryVersion string `json:"min_binary_version"`

	Needs json.RawMessage `json:"needs"` // see ReadSnapshotNeeds
}

// generatedByBinaryVersion prefers the current name and falls back to
// the pre-rename one, so an already-published snapshot and a freshly
// cut one both resolve identically.
func (m snapshotManifestFields) generatedByBinaryVersion() string {
	if m.GeneratedByBinaryVersion != "" {
		return m.GeneratedByBinaryVersion
	}
	return m.LegacyMinBinaryVersion
}

// ReadSnapshotNeeds is the object needs of the manifest of the snapshot in
// schemaDir, which is what its provider declares (UBI-402). It is as it was
// published, and nothing has checked it. Nil is that it declares nothing.
func ReadSnapshotNeeds(schemaDir string) (json.RawMessage, error) {
	m, err := readSnapshotManifest(schemaDir)
	return m.Needs, err
}

func readSnapshotManifest(schemaDir string) (snapshotManifestFields, error) {
	data, err := os.ReadFile(filepath.Join(schemaDir, manifestFilename))
	if err != nil {
		return snapshotManifestFields{}, err
	}
	var m snapshotManifestFields
	if err := json.Unmarshal(data, &m); err != nil {
		return snapshotManifestFields{}, fmt.Errorf("parse %s: %w", manifestFilename, err)
	}
	return m, nil
}

// dynamicProviderBinaryBootstrapVersions is UBI-194's own real,
// EXPLICIT, TEMPORARY bootstrap fallback -- used ONLY when a real
// snapshot's own manifest.json has no real GeneratedByBinaryVersion at all
// (every one of the six real provider snapshots published before that
// field existed: kubernetes, datadog, github, google, aws, azure). This
// is deliberately NOT the primary resolution mechanism -- that's the
// snapshot's own exact, generation-time-stamped GeneratedByBinaryVersion
// (internal/snapshot's own doc comment in ubx-provider-dynamic has the
// full real reasoning: a hand-maintained table keyed by schema_format
// cannot distinguish a pre-fix from a post-fix snapshot declaring the
// identical schema_format, the exact real gap AWS's own mixed-source
// case exposed). This map exists ONLY to give the six already-published
// releases something to resolve against until each one's own next real
// regeneration stamps a real GeneratedByBinaryVersion instead -- every real
// hash-watch.yml in this org already builds ubx-provider-dynamic fresh
// on every real run, so this self-heals per provider automatically, not
// something anyone needs to remember to clean up as a separate task.
//
// A provider's own real entry should be REMOVED from this map, not
// bumped, once that provider's own real release carries a real
// GeneratedByBinaryVersion -- keeping a stale entry around after that point
// would silently reintroduce the identical failure mode this whole
// design exists to avoid (an entry here always wins over an absent
// field, never over a REAL, present one, so a stale entry is inert
// once the real field exists -- but an inert, unremoved entry is still
// a real, silent trap for the next person who doesn't know it's dead).
var dynamicProviderBinaryBootstrapVersions = map[int]string{
	3: "1.0.0",
}

// ResolveDynamicProviderBinaryVersion decides which real
// ubx-provider-dynamic version to acquire for a real, already-acquired
// schema snapshot at schemaDir (an AcquireSchemaResult.Path). Reads the
// snapshot's own real GeneratedByBinaryVersion first (falling back to
// the pre-rename min_binary_version key) -- UBI-194's own real,
// primary, exact mechanism, needing no table at all. Falls back to
// dynamicProviderBinaryBootstrapVersions, keyed by the snapshot's own
// real SchemaFormat, ONLY when that field is genuinely absent (a real,
// explicit, LOGGED bootstrap case, never a silent, permanent second
// resolution mode). The log line names the real
// provider and version every time the fallback fires, so which of the
// six real releases still need to regenerate past it stays visible,
// not something only discoverable by reading this file's own source.
func ResolveDynamicProviderBinaryVersion(schemaDir string) (string, error) {
	man, err := readSnapshotManifest(schemaDir)
	if err != nil {
		return "", fmt.Errorf("read snapshot manifest at %s: %w", schemaDir, err)
	}
	if v := man.generatedByBinaryVersion(); v != "" {
		return v, nil
	}

	fallback, ok := dynamicProviderBinaryBootstrapVersions[man.SchemaFormat]
	if !ok {
		return "", fmt.Errorf("%w: %s@%s (schema_format %d) has no real generated_by_binary_version (nor the pre-rename min_binary_version) and no bootstrap fallback is registered for that schema_format -- regenerate and republish this snapshot with a real ubx-provider-dynamic release",
			ErrDynamicProviderBinaryAssetMissing, man.Provider, man.Version, man.SchemaFormat)
	}
	fmt.Fprintf(os.Stderr, "ubx: %s@%s has no real generated_by_binary_version or min_binary_version (published before ubx recorded either) -- falling back to bootstrap ubx-provider-dynamic version %s for schema_format %d; this fallback is removed automatically once %s regenerates and republishes past it\n",
		man.Provider, man.Version, fallback, man.SchemaFormat, man.Provider)
	return fallback, nil
}

// exactDynamicProviderBinaryEnv pins acquisition to a snapshot's own
// stamped version exactly, disabling the floor resolution below. For a
// caller who needs a byte-identical rebuild of an older run rather than
// the newest compatible binary.
const exactDynamicProviderBinaryEnv = "UBX_PROVIDER_DYNAMIC_EXACT"

// ResolveNewestCompatibleDynamicProviderBinary turns a snapshot's own
// stamped version into the version to actually acquire: the newest
// published ubx-provider-dynamic release sharing its MAJOR, or floor
// itself when nothing newer qualifies (UBI-268 follow-up).
//
// The stamp is a FLOOR, and the field says so about itself. It records
// which binary CUT the snapshot, "a version known to work, not the lowest
// one that would" (see snapshotManifestFields above, and the UBI-249
// rename that replaced the misleading min_binary_version name for exactly
// this reason). Acquiring it EXACTLY read the field as a pin, which is the
// one thing it documents itself not to be.
//
// Reading it as a pin had a cost that took two incidents to see. A real
// encoder bug made every DynamicPseudoType attribute unencodable, which
// reached a founder's stack as a create that succeeded in AWS and then
// failed returning "unknown type tftypes.DynamicPseudoType". It was fixed
// and released as 1.3.1 within the hour, and then could not reach anyone:
//
//	aws         stamped 1.3.0
//	azure       stamped 1.2.0
//	datadog     stamped 1.2.0
//	github      stamped 1.2.0
//	google      stamped 1.2.0
//	kubernetes  stamped 1.2.0
//	cloudflare  stamped 1.0.10
//	digitalocean stamped 1.0.4
//
// All eight pinned a binary predating the fix, and the bug was in code
// every source shares (internal/schema's own translator emits
// DynamicPseudoType; internal/wire is imported by the Smithy, OpenAPI and
// CloudFormation servers alike). Under an exact pin, shipping a provider
// patch means regenerating and re-releasing eight repos, each then owing a
// schema version bump for a change that touched no schema. A one-line
// bugfix became an eight-repo migration, and the workaround for the one
// stack that hit it was an ambient-binary env var nobody would find.
//
// Bounded at the MAJOR rather than the minor because the minor bound
// helps only whichever provider happens to be stamped at the newest
// minor, leaving the same trap for every other one: no 1.2.x patch
// exists, so seven of the eight above would still be stuck. The real
// compatibility contract is schema_format, which is 3 for all eight, and
// which this resolution does not cross.
//
// Degrades to floor on ANY failure, deliberately and silently. Offline, a
// rate limit, a GitHub outage: acquiring the stamped version is exactly
// what happened before this existed and is known to work, so a failure to
// find something better must never become a failure to run at all.
func ResolveNewestCompatibleDynamicProviderBinary(ctx context.Context, floor string, opts ...AcquireDynamicProviderBinaryOption) string {
	if floor == "" || os.Getenv(exactDynamicProviderBinaryEnv) != "" {
		return floor
	}

	cfg := acquireDynamicProviderBinaryConfig{httpClient: http.DefaultClient, apiBase: githubAPIBase}
	for _, opt := range opts {
		opt(&cfg)
	}

	rels, err := listReleases(ctx, cfg.httpClient, cfg.apiBase, dynamicProviderBinaryOwner, dynamicProviderBinaryRepo)
	if err != nil {
		return floor
	}
	return newestCompatibleVersion(floor, rels)
}

// newestCompatibleVersion is the pure selection half, so the rule is
// testable without a network.
//
// Pre-releases are excluded: a snapshot stamped 1.3.0 must not silently
// start running 1.4.0-rc1. semver.Prerelease is the same exclusion
// provider/versions.go already applies when picking a registry provider
// version, not a new convention.
func newestCompatibleVersion(floor string, rels []githubRelease) string {
	fv := "v" + strings.TrimPrefix(floor, "v")
	if !semver.IsValid(fv) {
		return floor
	}

	best := fv
	for _, r := range rels {
		v := "v" + strings.TrimPrefix(r.TagName, "v")
		if !semver.IsValid(v) || semver.Prerelease(v) != "" {
			continue
		}
		if semver.Major(v) != semver.Major(fv) {
			continue
		}
		if semver.Compare(v, best) > 0 {
			best = v
		}
	}
	return strings.TrimPrefix(best, "v")
}
