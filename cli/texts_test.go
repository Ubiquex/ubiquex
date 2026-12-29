package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/ubiquex/ubiquex/core"
)

// fakeIsAWS makes the fake provider's types count as AWS's, for what ubx says
// when an audit log is there and can't be read.
func fakeIsAWS(t *testing.T) {
	t.Helper()
	auditLogs["fake"] = auditLogs["aws"]
	t.Cleanup(func() { delete(auditLogs, "fake") })
}

var (
	quotedCommand = regexp.MustCompile("(?:[\"`']|next: |[Rr]un )ubx ([a-z][a-z-]*)|^ubx ([a-z][a-z-]*)(?:$| %| <| --)")
	quotedSub     = regexp.MustCompile("[\"`']ubx ([a-z][a-z-]*) ([a-z][a-z-]*)")
	removedNamed  = regexp.MustCompile(`\bubx (` + strings.Join(removedCommands, "|") + `)\b|[a-z]/(` + strings.Join(removedCommands, "|") + `)/[a-z]`)
	saysSigned    = regexp.MustCompile(`(?i)\b(?:un|co|counter|re)?-?sign(?:s|ed|ing|er|ers|ature|atures|-?off)?\b`)
	configFile    = regexp.MustCompile(`(?i)\.ubx/config|\bconfig files?\b|\bconfig\.(?:hcl|toml|yaml)\b|\bcascad|\[{1,2}(?:thirdparty_providers|dynamic_provider(?:s|_groups)|provider_configs|providers|secrets|k8s_audit|known_dependents)\b|\bthirdparty_providers\b|\bshow_defaults\b|\binit_format\b`)
	noConfigFile  = regexp.MustCompile(`there is no config file`)
	olderUbx      = regexp.MustCompile(`(?i)\b(?:older|earlier|old|previous|former) (?:versions? of )?ubx\b|\bubx (?:used to|no longer|did not use to)\b|\bfrom before\b|\balias(?:es)?\b|\blegacy\b`)
	beforeV010    = regexp.MustCompile(`ledger (?:is )?from before (?:ubx )?v0\.1\.0`)
	namedFlag     = regexp.MustCompile(`(?:^|[\s"` + "`" + `(/])--([a-z][a-z0-9-]*)`)
)

// TestTexts_NameOnlyWhatExists reads every help text there is, and every other
// text in the code: errors, hints, what the MCP tools say of themselves. A command, a command under another or a flag
// that one names has to be there (UBI-371, UBI-319, UBI-375).
//
// None of them, nor the README or the release notes, says that something is
// signed, except for what is (UBI-297). An approval is recorded, and nothing
// signs it.
//
// And none speaks of a config file, of a table in one, or of where one comes from,
// but for the texts of `ubx sdk gen`, which has one of its own (UBI-384).
//
// Nor does one speak of what an older ubx did, wrote or took, except for the
// refusal of a ledger from before v0.1.0 (UBI-393).
func TestTexts_NameOnlyWhatExists(t *testing.T) {
	commands, flags := map[string]bool{}, map[string]bool{"help": true}
	under, takesWords := map[string][]string{}, map[string]bool{}
	var all []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		all = append(all, c)
		c.Flags().VisitAll(func(f *pflag.Flag) { flags[f.Name] = true })
		for _, sub := range c.Commands() {
			if !c.HasParent() {
				commands[sub.Name()] = true
				takesWords[sub.Name()] = strings.Contains(sub.Use, " ")
			} else if c.Parent() == c.Root() {
				under[c.Name()] = append(under[c.Name()], sub.Name())
			}
			walk(sub)
		}
	}
	walk(NewRootCmd())
	if len(all) < 20 {
		t.Fatalf("only %d commands", len(all))
	}

	check := func(where, text string) {
		t.Helper()
		file, _, _ := strings.Cut(where, ".go:")
		also := slices.Concat(alsoNamed[where], alsoNamed[file+".go"])
		for _, m := range quotedCommand.FindAllStringSubmatch(text, -1) {
			if name := m[1] + m[2]; !commands[name] && !slices.Contains(removedCommands, name) && !slices.Contains(also, name) {
				t.Errorf("%s names ubx %s, which doesn't exist", where, name)
			}
		}
		for _, m := range quotedSub.FindAllStringSubmatch(text, -1) {
			if commands[m[1]] && !takesWords[m[1]] && !slices.Contains(under[m[1]], m[2]) {
				t.Errorf("%s names ubx %s %s, which doesn't exist", where, m[1], m[2])
			}
		}
		for _, m := range removedNamed.FindAllString(text, -1) {
			t.Errorf("%s names %s, which was removed", where, m)
		}
		if m := saysSigned.FindString(text); m != "" && !slices.Contains(reallySigned, file+".go") {
			t.Errorf("%s says %q. An approval or a proposal is not signed. If this is about something that is, add the file to reallySigned: %s", where, m, text)
		}
		if m := olderUbx.FindString(beforeV010.ReplaceAllString(text, "")); m != "" {
			t.Errorf("%s says %q, and no text speaks of an older ubx: %s", where, m, text)
		}
		if m := configFile.FindString(text); m != "" && text != "[dynamic_providers.%s]: %w" && !slices.Contains(readsAFile, file+".go") && !slices.Contains(readsAFile, strings.TrimSpace(strings.Split(where, " --")[0])) {
			t.Errorf("%s says %q, and the settings of a stack are in its ledger: %s", where, m, text)
		}
		if !strings.Contains(text, " ") {
			return // an argument that ubx gives another program
		}
		for _, m := range namedFlag.FindAllStringSubmatch(text, -1) {
			if !flags[m[1]] && !slices.Contains(also, m[1]) {
				t.Errorf("%s names --%s, which doesn't exist", where, m[1])
			}
		}
	}
	for _, c := range all {
		check(c.CommandPath(), c.Use+"\n"+c.Short+"\n"+c.Long+"\n"+c.Example)
		for _, gone := range []string{"comes later", "PR-merge", "evaluation later", "current live state", "writeback"} {
			if strings.Contains(c.Short+c.Long, gone) {
				t.Errorf("%s says %q", c.CommandPath(), gone)
			}
		}
		c.Flags().VisitAll(func(f *pflag.Flag) {
			check(c.CommandPath()+" --"+f.Name, f.Usage)
			// pflag takes a word in backquotes for the name of the value.
			if strings.Contains(f.Usage, "`") {
				t.Errorf("%s --%s has backquotes in its text, so the flag is shown with what is in them as its value", c.CommandPath(), f.Name)
			}
		})
	}
	notes, err := filepath.Glob("../.github/release-notes/*.md")
	if err != nil || len(notes) == 0 {
		t.Fatalf("the release notes: %v, %v", notes, err)
	}
	for _, path := range append(notes, "../README.md") {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if m := saysSigned.FindString(string(b)); m != "" {
			t.Errorf("%s says %q, and an approval or a proposal is not signed", path, m)
		}
		if m := olderUbx.FindString(beforeV010.ReplaceAllString(string(b), "")); m != "" {
			t.Errorf("%s says %q, and no text speaks of an older ubx", path, m)
		}
		if m := configFile.FindString(noConfigFile.ReplaceAllString(string(b), "")); m != "" {
			t.Errorf("%s says %q, and the settings of a stack are in its ledger", path, m)
		}
	}
	texts := textsInCode(t)
	if len(texts) < 5000 {
		t.Fatalf("only %d texts", len(texts))
	}
	for _, text := range texts {
		check(text.where, text.text)
	}
}

// alsoNamed is what isn't ubx's and is named all the same: a command that is
// gone, by a text that says what it left behind, and what another program or a
// stylesheet has.
var alsoNamed = map[string][]string{
	"../conformance/registry.go": {"replicas", "set"}, // kubectl, helm
	"../approval/loopback.go":    {"fg", "bg", "muted", "line", "warn", "ok"},
}

// reallySigned is the code whose texts are about a signature that there is: the
// one of a provider that ubx downloads. The last has the name of a key.
var reallySigned = []string{"../provider/acquire.go", "../provider/verify.go", "../core/secretnames.go"}

// readsAFile is `ubx sdk gen` and what belongs to it.
var readsAFile = []string{"ubx sdk gen", "ubx sdk init-repo", "../cli/sdk.go", "../cli/sdkinitrepo.go", "../cli/sdkgenconfig.go"}

type textInCode struct{ where, text string }

// textsInCode is every text in this module's code, tests aside. What is put
// together with + is one text, with a line break for what isn't a literal.
func textsInCode(t *testing.T) (texts []textInCode) {
	t.Helper()
	files := token.NewFileSet()
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.BasicLit, *ast.BinaryExpr:
			var text strings.Builder
			var add func(ast.Expr)
			add = func(e ast.Expr) {
				switch e := e.(type) {
				case *ast.BinaryExpr:
					add(e.X)
					add(e.Y)
				case *ast.BasicLit:
					if s, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
						text.WriteString(s)
					}
				default:
					text.WriteString("\n")
					ast.Inspect(e, visit)
				}
			}
			add(n.(ast.Expr))
			if strings.TrimSpace(text.String()) != "" {
				at := files.Position(n.Pos())
				texts = append(texts, textInCode{fmt.Sprintf("%s:%d", filepath.ToSlash(at.Filename), at.Line), text.String()})
			}
			return false
		}
		return true
	}
	root := ".."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			_, err := os.Stat(filepath.Join(path, "go.mod"))
			if path != root && (err == nil || strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "fakeprovider") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".pb.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, visit)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return texts
}

// TestScan_NoAuditLogForTheProvider: nothing was looked up, so scan does not
// speak of CloudTrail, nor say to look again.
func TestScan_NoAuditLogForTheProvider(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adoptViaCLI(t, ledgerDir, "payments", "fake_widget", "w", `{"name":"w","tags":{"env":"prod"}}`, env)
	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--type", "fake_widget", "--name", "w",
		"--lookup", `{"name":"w","tags":{"env":"staging"}}`, "--ledger", ledgerDir, "--propose", "adopt")
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "attribution: not known (ubx has no audit log to read for this provider)") {
		t.Errorf("does not say that there is no audit log: %s", out)
	}
	shipped, err := runUbx(t, env, "ship", mustExtractShipHash(t, out), "--ledger", ledgerDir, "--yes")
	if err != nil {
		t.Fatalf("%v: %s", err, shipped)
	}
	why, _ := whyOf(t, ledgerDir, "payments.fake_widget.w")
	told := why.Words[core.ReasonNoAuditLog]
	if a := why.Records[0].Attribution; a == nil || a.UnattributedReason != core.ReasonNoAuditLog || !strings.Contains(told, "ubx has no audit log to read for this provider") {
		t.Errorf("why: %+v, %q", a, told)
	}
	for where, text := range map[string]string{"scan": out, "ship": shipped, "why": told} {
		for _, not := range []string{"CloudTrail", "cloudtrail", "re-scan"} {
			if strings.Contains(text, not) {
				t.Errorf("%s says %q: %s", where, not, text)
			}
		}
	}
}

// TestAuditLog_ByProvider: which log is opened, by the source as the settings
// name it.
func TestAuditLog_ByProvider(t *testing.T) {
	cfg := &Config{Providers: map[string]map[string]any{"prod": {"source": "ubiquex/google"}, "watch": {"source": "ubiquex/datadog"}}}
	for _, tt := range []struct{ source, typ, want string }{
		{"hashicorp/aws", "aws_sqs_queue", "hashicorp/aws"},
		{"prod", "google_storage_bucket", "hashicorp/google"},
		{"hashicorp/helm", "helm_release", "hashicorp/helm"},
		{"watch", "datadog_monitor", ""},
		{"hashicorp/random", "random_pet", ""},
	} {
		opened := ""
		orig := openAuditLog
		openAuditLog = func(ctx context.Context, source string, _ json.RawMessage, _ core.K8sAudit) (core.EventLookup, core.AttributionBackend, func() error, error) {
			opened = source
			return auditLog{}, core.AttributionBackend{UnattributedKind: "audit_unattributed"}, func() error { return nil }, nil
		}
		addr := core.Address{Stack: "s", Type: tt.typ, Name: "x"}
		now := core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339)}
		drift, genesis := &core.Proposal{Resolution: now}, &core.Proposal{Resolution: now}
		attributeDrift(context.Background(), core.Open(t.TempDir()), addr, &core.ScanResult{Address: addr, Observed: json.RawMessage(`{"id":"x"}`)}, drift, nil, declaredSource(cfg, tt.source), core.K8sAudit{})
		driftOpened := opened
		opened = ""
		attributeGenesis(context.Background(), addr, json.RawMessage(`{"id":"x"}`), genesis, nil, declaredSource(cfg, tt.source), core.K8sAudit{}, nil)
		openAuditLog = orig
		if driftOpened != tt.want || opened != tt.want {
			t.Errorf("%s %s: opened %q for drift and %q for a new resource, want %q", tt.source, tt.typ, driftOpened, opened, tt.want)
		}
		for _, p := range []*core.Proposal{drift, genesis} {
			if len(p.Intent.Sources) != 1 || (p.Intent.Sources[0].Reason == core.ReasonNoAuditLog) != (tt.want == "") {
				t.Errorf("%s %s: recorded %+v", tt.source, tt.typ, p.Intent.Sources)
			}
		}
	}
}

func TestRevertPlan_SaysWhichValuesShipCantRestore(t *testing.T) {
	got := redactedTargets([]core.Modification{
		{Target: core.Address{Stack: "s", Type: "fake_db", Name: "plain"}, After: map[string]json.RawMessage{"note": json.RawMessage(`"n"`)}},
		{Target: core.Address{Stack: "s", Type: "fake_db", Name: "secret"}, After: map[string]json.RawMessage{"note": json.RawMessage(`"n"`), "password": json.RawMessage(`{"$redacted":{"salted_sha256":"ab"}}`)}},
	})
	if len(got) != 1 || got[0] != "s.fake_db.secret" {
		t.Errorf("got %v", got)
	}
}
