// UBI-193's own real, final proof for AWS, mirroring
// dynamicprovider_pinned_live_google_test.go's own proof exactly: a
// single provider aws pin resolves the
// group against the real, live
// github.com/Ubiquex/ubx-schema-aws release, with zero schema_url
// network at resolution time. Beyond the usual real type-name checks,
// this test checks the exact count of CloudFormation resources (1,715).
// Gated
// behind UBX_CONFORMANCE_LIVE, matching every other real-network-
// touching test in this codebase -- go test ./... stays hermetic and
// credential-free everywhere else.
package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// awsSchemaCacheDir is provider.AcquireSchema's own real, documented
// cache location for this exact pinned group.
func awsSchemaCacheDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".ubx", "schemas", "ubiquex", "aws", "1.0.0")
}

// pinnedAWSParams is the real, ONLY provider aws entry a real stack
// needs -- source = "ubiquex/aws" resolves to
// github.com/Ubiquex/ubx-schema-aws, version 1.0.0 is the real, live
// GitHub Release cut by that repo's own publish.yml.
var pinnedAWSParams = map[string]any{
	"source":  "ubiquex/aws",
	"version": "1.0.0",
}

// wantAWSResourceTypes are real, hand-picked, stable CloudFormation-
// sourced resource type names -- core AWS concepts unlikely to
// disappear between this checkpoint and whenever this test next runs.
var wantAWSResourceTypes = []string{
	"aws_s3_bucket",
	"aws_iam_role",
	"aws_lambda_function",
}

// wantAWSResourceCount is the real, exact count confirmed at generation
// time (--dump-group-summary against the real, locally generated
// snapshot).
const wantAWSResourceCount = 1715

// TestConformance_DynamicProvider_AWS_Pinned_PopulatesCache is phase 1
// of the real, two-process proof: deletes any existing cache entry so
// this run proves a REAL first-time fetch from the real, live GitHub
// Release, then resolves the ONE pin and confirms it returns real
// resource types from a single call, checking actual
// type names AND the exact count, not just nonzero. Real
// acquisition wall time is logged -- this is this arc's largest real
// archive extraction (430 members, ~203MB raw content).
func TestConformance_DynamicProvider_AWS_Pinned_PopulatesCache(t *testing.T) {
	requireDynamicProviderPinLive(t)

	cacheDir := awsSchemaCacheDir(t)
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("clear existing cache at %s: %v", cacheDir, err)
	}

	start := time.Now()
	schemas, err := loadDynamicProviderSchema(context.Background(), "aws", pinnedAWSParams, noSecrets(), nil, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("loadDynamicProviderSchema (pinned, aws): %v", err)
	}
	t.Logf("real, first-time acquisition (download + extract + merge 430 real members) took %s", elapsed)
	if len(schemas.Resources) == 0 {
		t.Fatal("pinned resolution returned zero resource types")
	}
	t.Logf("real, pinned resolution from ONE entry returned %d resource types", len(schemas.Resources))

	if len(schemas.Resources) != wantAWSResourceCount {
		t.Errorf("resource type count = %d, want exactly %d", len(schemas.Resources), wantAWSResourceCount)
	}

	requireDynamicProviderTypeNames(t, "resource", schemas.Resources, wantAWSResourceTypes, "")

	manifestPath := filepath.Join(cacheDir, "manifest.json")
	info, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("expected a real, verified group manifest cached at %s after a real fetch+extract from the live release: %v", manifestPath, err)
	}
	t.Logf("real cache populated at %s (extracted from the real, live snapshot.tar.gz release asset)", manifestPath)

	var totalSize int64
	var fileCount int
	err = filepath.Walk(cacheDir, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			totalSize += fi.Size()
			fileCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk real cache dir %s: %v", cacheDir, err)
	}
	t.Logf("real, extracted cache: %d files, %d bytes total (~%.1fMB) -- manifest itself: %d bytes", fileCount, totalSize, float64(totalSize)/1e6, info.Size())
}

// TestConformance_DynamicProvider_AWS_Pinned_ZeroNetworkOnCacheHit is
// phase 2: run as a SEPARATE `go test` process (see the Kubernetes
// sibling test's own doc comment for why this can't be one test
// function). This process sets an unreachable proxy for ALL of its own
// HTTP traffic before ubx ever runs -- if AcquireSchema attempted so
// much as one real HTTP request, it would fail immediately rather than
// silently succeeding. Real cache-hit resolution time (430 real
// members, zero network) is logged too, for comparison against phase
// 1's own real first-fetch time. Re-checks the same exact
// count as phase 1.
func TestConformance_DynamicProvider_AWS_Pinned_ZeroNetworkOnCacheHit(t *testing.T) {
	requireDynamicProviderPinLive(t)

	cacheDir := awsSchemaCacheDir(t)
	manifestPath := filepath.Join(cacheDir, "manifest.json")
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("expected phase 1 (TestConformance_DynamicProvider_AWS_Pinned_PopulatesCache) to have already cached a real group manifest at %s: %v", manifestPath, err)
	}

	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")

	start := time.Now()
	schemas, err := loadDynamicProviderSchema(context.Background(), "aws", pinnedAWSParams, noSecrets(), nil, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("loadDynamicProviderSchema (pinned, network poisoned) failed -- this means real network was attempted and blocked, not that resolution is cache-only: %v", err)
	}
	t.Logf("real cache-hit resolution (430 real members, zero network) took %s", elapsed)
	if len(schemas.Resources) == 0 {
		t.Fatal("pinned resolution with network poisoned returned zero resource types")
	}
	if len(schemas.Resources) != wantAWSResourceCount {
		t.Errorf("resource type count = %d, want exactly %d", len(schemas.Resources), wantAWSResourceCount)
	}
	t.Logf("real, pinned resolution from ONE entry succeeded with ALL network poisoned: %d resource types, served entirely from the real, verified local cache", len(schemas.Resources))
	requireDynamicProviderTypeNames(t, "resource", schemas.Resources, wantAWSResourceTypes, "")
}
