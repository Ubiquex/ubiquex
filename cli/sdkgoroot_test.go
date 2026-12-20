package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// sdkGoModuleRoot resolves this repo's own sdk/go module root (the
// ubx-sdk-go submodule), for a test program's go.mod to replace the
// published runtime with.
func sdkGoModuleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller: could not determine this test file's own path")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", "sdk", "go"))
	if err != nil {
		t.Fatalf("resolve sdk/go path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected %s to be sdk/go's own module root (containing go.mod): %v", root, err)
	}
	return root
}
