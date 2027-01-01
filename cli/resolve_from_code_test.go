package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// requireDeno skips a test when the real deno binary isn't on PATH --
// same reasoning as tseval's own requireDeno (a new, genuinely hard
// dependency this arc introduces; skip loudly rather than hard-fail
// `go test ./...` for a contributor who hasn't installed it yet).
func requireDeno(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno not found in PATH -- skipping ubx resolve --from-code's own real-subprocess tests")
	}
}

// TestResolveFromCode_SimpleCreate mirrors TestResolveAccept_SimpleCreate
// (resolve_test.go) exactly, but authors the same logical intent in
// TypeScript instead of hand-written JSON -- slice 5's own CLI wiring,
// end to end, through the real evaluator, real resolve, real accept,
// real why.
func TestResolveFromCode_SimpleCreate(t *testing.T) {
	requireDeno(t)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	entryPath := filepath.Join("testdata", "sdk_resolve", "create_widget.ts")

	resolvedPath := filepath.Join(ledgerDir, "resolved.json")
	withSettings(t, ledgerDir, "payments")
	resolveOut, err := runUbx(t, env, "resolve",
		"--from-code", entryPath,
		"--ledger", ledgerDir,
		"--out", resolvedPath,
	)
	if err != nil {
		t.Fatalf("ubx resolve --from-code: %v\noutput: %s", err, resolveOut)
	}
	if !strings.Contains(resolveOut, "1 create(s), 0 change(s)") {
		t.Fatalf("expected a 1-create summary, got: %s", resolveOut)
	}

	raw, err := os.ReadFile(resolvedPath)
	if err != nil {
		t.Fatal(err)
	}
	resolved := string(raw)
	if !strings.Contains(resolved, `"kind": "change"`) {
		t.Fatalf("resolved proposal missing kind:change: %s", resolved)
	}
	if !strings.Contains(resolved, `"fake_widget"`) || !strings.Contains(resolved, `"widget1"`) {
		t.Fatalf("resolved proposal missing the TS-authored fake_widget/widget1 resource: %s", resolved)
	}

	// The provenance stamp: a real "document" source naming the real
	// entry file and its own real content hash (ubiquex-knowledge/records/retired/sdk.md's own
	// slice-5 decision -- a single "document" entry, the same kind the
	// md medium already uses, not a bespoke "sdk"/"sdk_evaluator" pair).
	if !strings.Contains(resolved, `"kind": "document"`) {
		t.Fatalf("resolved proposal missing a document intent.sources entry: %s", resolved)
	}
	if !strings.Contains(resolved, `"ref": "`+entryPath+`"`) {
		t.Fatalf("resolved proposal's document source doesn't name the real entry file (UBI-60: the full given path, not just the basename): %s", resolved)
	}
	entryBytes, err := os.ReadFile(entryPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(entryBytes)
	wantHash := "sha256:" + hex.EncodeToString(sum[:])
	if !strings.Contains(resolved, wantHash) {
		t.Fatalf("resolved proposal's document source content_hash doesn't match the real entry file's own bytes (want %s): %s", wantHash, resolved)
	}

	acceptOut, err := runUbx(t, env, "accept", resolvedPath, "--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx accept (from-code resolved): %v\noutput: %s", err, acceptOut)
	}
	changeID := mustExtractID(t, acceptOut)

	requireFromDocument(t, ledgerDir, changeID, entryPath)
}

// requireFromDocument fails unless the ledger has id as a change that came
// from the program at path.
func requireFromDocument(t *testing.T, ledgerDir, id, path string) {
	t.Helper()
	why, text := whyOf(t, ledgerDir, id)
	rec := why.Records[0]
	if rec.Kind != core.KindChange {
		t.Fatalf("why output missing change kind: %s", text)
	}
	if !slices.ContainsFunc(rec.Sources, func(s whyServedSource) bool { return s.Kind == core.SourceKindDocument && s.Ref == path }) {
		t.Fatalf("why output missing the document provenance source: %s", text)
	}
}

// requireHermeticSandbox skips a test when this platform has no verified
// hermetic mechanism available for the Go evaluator (goeval) -- mirrors
// requireDeno's own reasoning, one level down (goeval's own package
// already skips identically; this mirrors it here since `ubx resolve
// --from-code` is a second, real subprocess call site for the same
// dependency).
func requireHermeticSandbox(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			t.Skip("sandbox-exec not found in PATH -- skipping ubx resolve --from-code's own Go real-subprocess tests")
		}
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			t.Skip("bubblewrap (bwrap) not found in PATH -- skipping ubx resolve --from-code's own Go real-subprocess tests")
		}
	default:
		t.Skip("no verified hermetic sandbox mechanism on this platform -- skipping ubx resolve --from-code's own Go real-subprocess tests")
	}
}

// TestResolveFromCode_Go_SimpleCreate mirrors TestResolveFromCode_SimpleCreate
// exactly, but authors the same logical intent in Go instead of
// TypeScript, through goeval instead of tseval (UBI-35's own dispatch,
// resolve.go's evaluateSDKProgram) -- proof the two languages really do
// converge on the exact same downstream pipeline, not just similar-
// looking output.
func TestResolveFromCode_Go_SimpleCreate(t *testing.T) {
	requireHermeticSandbox(t)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	entryPath := filepath.Join("testdata", "sdk_resolve_go", "create_widget.go")

	resolvedPath := filepath.Join(ledgerDir, "resolved.json")
	withSettings(t, ledgerDir, "payments")
	resolveOut, err := runUbx(t, env, "resolve",
		"--from-code", entryPath,
		"--ledger", ledgerDir,
		"--out", resolvedPath,
		"--timeout", "60s",
	)
	if err != nil {
		t.Fatalf("ubx resolve --from-code (go): %v\noutput: %s", err, resolveOut)
	}
	if !strings.Contains(resolveOut, "1 create(s), 0 change(s)") {
		t.Fatalf("expected a 1-create summary, got: %s", resolveOut)
	}

	raw, err := os.ReadFile(resolvedPath)
	if err != nil {
		t.Fatal(err)
	}
	resolved := string(raw)
	if !strings.Contains(resolved, `"kind": "change"`) {
		t.Fatalf("resolved proposal missing kind:change: %s", resolved)
	}
	if !strings.Contains(resolved, `"fake_widget"`) || !strings.Contains(resolved, `"widget1"`) {
		t.Fatalf("resolved proposal missing the Go-authored fake_widget/widget1 resource: %s", resolved)
	}
	if !strings.Contains(resolved, `"kind": "document"`) || !strings.Contains(resolved, `"ref": "`+entryPath+`"`) {
		t.Fatalf("resolved proposal missing a document intent.sources entry naming %s: %s", entryPath, resolved)
	}

	acceptOut, err := runUbx(t, env, "accept", resolvedPath, "--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx accept (from-code go resolved): %v\noutput: %s", err, acceptOut)
	}
	changeID := mustExtractID(t, acceptOut)

	requireFromDocument(t, ledgerDir, changeID, entryPath)
}

// TestResolveFromCode_Go_MissingRequiredAttribute_Refused is UBI-90's own
// confirmation that the SDK medium hits the identical gap the diagram
// medium does, not assumed: a real, buggy Go SDK program that simply never
// sets Name (fake_widget's own schema-Required attribute) -- sdk/go/
// runtime's own serializeOpaque omits a zero-value `any` field from the
// wire config entirely, producing the exact same "key entirely absent"
// shape a diagram-authored resource's always-empty config does. Proven
// through the real evaluator + real resolve, not a synthetic fake --
// core/resolver's own check is medium-agnostic (the same resolveOnce loop
// every ResourceIntent funnels through, regardless of provenance), so this
// is the SDK medium's own live confirmation of that claim, not a
// restatement of the diagram-medium test.
func TestResolveFromCode_Go_MissingRequiredAttribute_Refused(t *testing.T) {
	requireHermeticSandbox(t)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	entryPath := filepath.Join("testdata", "sdk_resolve_go_missing_required", "create_widget_missing_required.go")

	withSettings(t, ledgerDir, "payments")
	resolveOut, err := runUbx(t, env, "resolve",
		"--from-code", entryPath,
		"--ledger", ledgerDir,
		"--timeout", "60s",
	)
	if err == nil {
		t.Fatalf("ubx resolve --from-code: expected a refusal, got success: %s", resolveOut)
	}
	if !strings.Contains(err.Error(), "missing required attribute") || !strings.Contains(err.Error(), "name") {
		t.Fatalf("expected a missing-required-attribute refusal naming \"name\", got err: %v, output: %s", err, resolveOut)
	}
}

// requireWasmtime skips a test when the real wasmtime binary isn't on
// PATH -- same reasoning as requireDeno/requireHermeticSandbox: a new,
// genuinely hard dependency this arc introduces.
func requireWasmtime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("wasmtime"); err != nil {
		t.Skip("wasmtime not found in PATH -- skipping ubx resolve --from-code's own Python real-subprocess tests")
	}
}

// TestResolveFromCode_Py_SimpleCreate mirrors
// TestResolveFromCode_SimpleCreate/TestResolveFromCode_Go_SimpleCreate
// exactly, but authors the same logical intent in Python instead,
// through pyeval instead of tseval/goeval -- proof all three languages
// really do converge on the exact same downstream pipeline.
func TestResolveFromCode_Py_SimpleCreate(t *testing.T) {
	requireWasmtime(t)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	entryPath := filepath.Join("testdata", "sdk_resolve_py", "create_widget.py")

	resolvedPath := filepath.Join(ledgerDir, "resolved.json")
	withSettings(t, ledgerDir, "payments")
	resolveOut, err := runUbx(t, env, "resolve",
		"--from-code", entryPath,
		"--ledger", ledgerDir,
		"--out", resolvedPath,
		"--timeout", "120s",
	)
	if err != nil {
		t.Fatalf("ubx resolve --from-code (py): %v\noutput: %s", err, resolveOut)
	}
	if !strings.Contains(resolveOut, "1 create(s), 0 change(s)") {
		t.Fatalf("expected a 1-create summary, got: %s", resolveOut)
	}

	raw, err := os.ReadFile(resolvedPath)
	if err != nil {
		t.Fatal(err)
	}
	resolved := string(raw)
	if !strings.Contains(resolved, `"kind": "change"`) {
		t.Fatalf("resolved proposal missing kind:change: %s", resolved)
	}
	if !strings.Contains(resolved, `"fake_widget"`) || !strings.Contains(resolved, `"widget1"`) {
		t.Fatalf("resolved proposal missing the Python-authored fake_widget/widget1 resource: %s", resolved)
	}
	if !strings.Contains(resolved, `"kind": "document"`) || !strings.Contains(resolved, `"ref": "`+entryPath+`"`) {
		t.Fatalf("resolved proposal missing a document intent.sources entry naming %s: %s", entryPath, resolved)
	}

	acceptOut, err := runUbx(t, env, "accept", resolvedPath, "--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx accept (from-code py resolved): %v\noutput: %s", err, acceptOut)
	}
	changeID := mustExtractID(t, acceptOut)

	requireFromDocument(t, ledgerDir, changeID, entryPath)
}

func TestResolveFromCode_MutuallyExclusiveWithPositionalArg(t *testing.T) {
	// No requireDeno -- the mutual-exclusivity check happens before
	// tseval.Evaluate is ever called.
	ledgerDir := t.TempDir()
	entryPath := filepath.Join("testdata", "sdk_resolve", "create_widget.ts")
	intentPath := filepath.Join(ledgerDir, "intent.json")
	writeIntentFile(t, intentPath, map[string]interface{}{
		"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
		"intent": map[string]interface{}{"summary": "x"}, "resources": []map[string]interface{}{},
	})

	_, err := runUbx(t, nil, "resolve", intentPath, "--from-code", entryPath, "--ledger", ledgerDir)
	requireExitCode(t, err, 2, "")
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected a mutually-exclusive error, got: %v", err)
	}
}

func TestResolveFromCode_RequiresOneOrTheOther(t *testing.T) {
	ledgerDir := t.TempDir()
	_, err := runUbx(t, nil, "resolve", "--ledger", ledgerDir)
	requireExitCode(t, err, 2, "")
	if !strings.Contains(err.Error(), "requires a file argument") {
		t.Fatalf("expected a requires-a-file-argument error, got: %v", err)
	}
}

// TestResolveFromCode_Go_ReferenceInAText: fmt.Sprintf writes the struct of a *Computed
// into a text, whatever the verb is, and nobody would see that before the cloud has it.
// What the refusal says to write is planned.
func TestResolveFromCode_Go_ReferenceInAText(t *testing.T) {
	requireHermeticSandbox(t)
	bindings, err := os.ReadFile(filepath.Join("testdata", "sdk_resolve_go", "bindings.go"))
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := filepath.Abs(filepath.Join("..", "sdk", "go"))
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(t *testing.T, tags string) (string, error) {
		program, ledger := t.TempDir(), t.TempDir()
		withSettings(t, ledger, "payments")
		writeFile(t, filepath.Join(program, "go.mod"), "module a\n\ngo 1.23\n\nrequire github.com/ubiquex/ubx-sdk-go v0.0.0\n\nreplace github.com/ubiquex/ubx-sdk-go => "+sdk+"\n")
		writeFile(t, filepath.Join(program, "bindings.go"), string(bindings))
		writeFile(t, filepath.Join(program, "main.go"), `package main

import (
	"encoding/json"
	"fmt"

	sdk "github.com/ubiquex/ubx-sdk-go/runtime"
)

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func main() {
	sdk.Main(sdk.Stack("payments", func() {
		sdk.Intent(sdk.IntentInfo{Summary: "two"})
		a := sdk.Resource(FakeWidget, "a", FakeWidgetConfig{Name: "a"})
		id := a.Field("id")
		_, _, _ = fmt.Sprint(id), asJSON(id), a
		sdk.Resource(FakeWidget, "b", FakeWidgetConfig{Name: "b", Tags: map[string]any{`+tags+`}})
	}))
}
`)
		out := filepath.Join(ledger, "resolved.json")
		if printed, err := runUbx(t, []string{"FAKEPROVIDER_MODE=ok-v6"}, "resolve", "--from-code", filepath.Join(program, "main.go"), "--ledger", ledger, "--out", out, "--timeout", "60s"); err != nil {
			return printed, err
		}
		b, err := os.ReadFile(out)
		return string(b), err
	}

	_, err = resolve(t, `
		"s": fmt.Sprintf("arn:%s/*", id), "v": fmt.Sprintf("arn:%v/*", id), "plus": fmt.Sprintf("%+v", id), "sharp": fmt.Sprintf("%#v", id),
		"q": fmt.Sprintf("%q", id), "sprint": fmt.Sprint("arn:", id), "list": fmt.Sprintf("%s", []any{id}), "whole": fmt.Sprint(a),
		"policy": asJSON(map[string]any{"Resource": fmt.Sprintf("%s/*", id)}),`)
	if err == nil {
		t.Fatal("it is planned")
	}
	right := `Write {"$join": ["<text>", {"$ref": {"to": "payments.fake_widget.a.id"}}, "<text>"]}, in Go as map[string]any{"$join": []any{"<text>", reference, "<text>"}}`
	for _, tag := range []string{"s", "v", "plus", "sharp", "q", "sprint", "list", "policy"} {
		at := "payments.fake_widget.b: tags." + tag
		_, rest, found := strings.Cut(err.Error(), at)
		if line, _, _ := strings.Cut(rest, "\n"); !found || !strings.Contains(line, right) {
			t.Errorf("%s: the refusal: %s", at, line)
		}
	}
	if !strings.Contains(err.Error(), `tags.whole: a reference can't be put into a text with fmt.Sprintf, which writes "&{payments.fake_widget.a}" and not its value`) {
		t.Errorf("the refusal: %v", err)
	}

	got, err := resolve(t, `"arn": map[string]any{"$join": []any{"arn:", id, "/*"}}`)
	if err != nil || !strings.Contains(got, `"$join"`) || !strings.Contains(got, `"payments.fake_widget.a.id"`) {
		t.Errorf("what it says to write: %v\n%s", err, got)
	}
}
