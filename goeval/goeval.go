// Package goeval is ubiquex-knowledge/records/retired/sdk.md's own "The Go evaluator: decided
// empirically" (UBI-35 session 1) made real: the Go-side wrapper that
// compiles a Go SDK program to a real binary and runs it, hermetically,
// as the sandboxed unit -- unlike tseval (TypeScript), which spawns a
// sandboxed INTERPRETER (Deno) that re-parses the program's own source
// on every run, a compiled Go program already IS the whole sandboxed
// unit once built: hermeticity comes from OS-level process restriction
// (sandbox-exec on macOS, bubblewrap on Linux -- see sandbox_darwin.go/
// sandbox_linux.go), not from a language-level permission system.
//
// A real, meaningful consequence of "compiled, not interpreted": building
// happens exactly ONCE, outside any sandbox (Go compilation does not
// execute the source it compiles -- CGO_ENABLED=0 and no `go generate`
// step means there is no arbitrary-code-execution risk during `go
// build`, only during running the result); core.DoubleRun then runs the
// SAME already-built binary twice, sandboxed both times, to catch
// runtime nondeterminism. TS's own evaluator, by contrast, has no
// separate build phase to hoist out of the double-run loop -- Deno both
// parses and executes on every invocation, so DoubleRun there wraps the
// whole "load + run" step, not just "run."
//
// A new top-level package, not folded into cli/, matching tseval's own
// precedent (ubiquex-knowledge/records/retired/sdk.md, "the Go side lives in cli/ or a new tseval/
// package" -- decided there, applied identically here).
package goeval

import (
	"context"
	"fmt"

	"github.com/ubiquex/ubiquex/core"
)

// Evaluate builds entryFile's own Go module into a binary (once), then
// runs that binary TWICE via core.DoubleRun, each run sandboxed by the
// current platform's own mechanism (sandbox_darwin.go/sandbox_linux.go),
// requiring byte-identical stdout across both. Once confirmed stable,
// stamps real provenance (stampDocumentSource) and re-canonicalizes,
// exactly mirroring tseval.Evaluate's own structure and return
// contract: canonical (RFC 8785/JCS-style, core.CanonicalJSONBytes)
// intent/v1 bytes, provenance-stamped, on success; core.ErrDoubleRunMismatch
// if the two runs disagree; a structural-validation error if the result
// doesn't match ubx:intent/v1's own real shape.
func Evaluate(ctx context.Context, entryFile string) ([]byte, error) {
	return EvaluateWithBlueprintRoots(ctx, entryFile, "")
}

// blueprintRootsSymbol is the runtime variable the blueprint root
// manifest is linked into. A string literal rather than a reference,
// because this package cannot import the published runtime module: a
// program brings its own version of it, and the two are deliberately
// not coupled at compile time.
//
// A runtime that does not declare this variable is not an error. `go
// build -ldflags -X` on an unknown symbol is silently ignored, so an
// older SDK simply keeps the behaviour it always had, which is the
// right failure mode for a mechanism that only ever ADDS provenance.
const blueprintRootsSymbol = "github.com/ubiquex/ubx-sdk-go/runtime.blueprintRootsB64"

// EvaluateWithBlueprintRoots is Evaluate with UBI-266's call-site
// attribution enabled: blueprintRoots is the base64 manifest from
// blueprint.EncodeBlueprintRootManifest, naming every blueprint whose
// code this program can reach. Empty disables it entirely, which is
// what an ordinary stack that imports no blueprint gets.
func EvaluateWithBlueprintRoots(ctx context.Context, entryFile, blueprintRoots string) ([]byte, error) {
	return EvaluateWithBlueprints(ctx, entryFile, blueprintRoots, nil)
}

// EvaluateWithBlueprints is EvaluateWithBlueprintRoots plus the module
// directories a stack's own declared blueprints contribute to the build
// workspace, so a program imports one by its module path instead of
// wiring a require and replace into its own go.mod by hand.
//
// They become `use` entries, not `replace` ones. A replace only
// redirects a module something already requires, and a stack that
// declares a blueprint in .ubx/config has no require for it; a workspace
// module is importable without one. The workspace is the file
// writeBuildWorkspace already synthesizes in the build directory, so the
// author's go.mod is never touched.
func EvaluateWithBlueprints(ctx context.Context, entryFile, blueprintRoots string, blueprintDirs []string) ([]byte, error) {
	binaryPath, cleanup, err := buildProgram(ctx, entryFile, blueprintRoots, blueprintDirs)
	if err != nil {
		return nil, fmt.Errorf("goeval: %w", err)
	}
	defer cleanup()

	rawCanon, err := core.DoubleRun(func() ([]byte, error) {
		raw, errOut, err := runSandboxed(ctx, binaryPath)
		if err != nil {
			return nil, err
		}
		canon, err := core.CanonicalJSONBytes(raw)
		if err != nil {
			return nil, core.ExplainEvaluatorOutput(raw, errOut, core.HintGo, err)
		}
		return canon, nil
	})
	if err != nil {
		return nil, fmt.Errorf("goeval: %w", err)
	}

	stamped, err := stampDocumentSource(rawCanon, entryFile)
	if err != nil {
		return nil, err
	}
	final, err := core.CanonicalJSONBytes(stamped)
	if err != nil {
		return nil, fmt.Errorf("goeval: %w", err)
	}

	if err := validateIntentShape(final); err != nil {
		return nil, err
	}
	return final, nil
}
