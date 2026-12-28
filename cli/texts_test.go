package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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
	quotedCommand = regexp.MustCompile("[\"`]ubx ([a-z][a-z-]*)")
	namedFlag     = regexp.MustCompile(`(?:^|[\s"` + "`" + `(/])--([a-z][a-z0-9-]*)`)
)

// TestHelp_NamesOnlyWhatExists reads every help text there is: a command or
// flag that one names has to be there (UBI-371).
func TestHelp_NamesOnlyWhatExists(t *testing.T) {
	commands, flags := map[string]bool{}, map[string]bool{"help": true}
	var all []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		all = append(all, c)
		c.Flags().VisitAll(func(f *pflag.Flag) { flags[f.Name] = true })
		for _, sub := range c.Commands() {
			if !c.HasParent() {
				commands[sub.Name()] = true
			}
			walk(sub)
		}
	}
	walk(NewRootCmd())
	if len(all) < 25 {
		t.Fatalf("only %d commands", len(all))
	}

	check := func(where, text string) {
		for _, m := range quotedCommand.FindAllStringSubmatch(text, -1) {
			// promote says that it refuses what `ubx chat` recorded.
			if !commands[m[1]] && !(m[1] == "chat" && strings.HasPrefix(where, "ubx promote")) {
				t.Errorf("%s names ubx %s, which doesn't exist", where, m[1])
			}
		}
		for _, m := range namedFlag.FindAllStringSubmatch(text, -1) {
			if !flags[m[1]] {
				t.Errorf("%s names --%s, which doesn't exist", where, m[1])
			}
		}
		for _, gone := range []string{"comes later", "PR-merge", "evaluation later", "current live state", "writeback"} {
			if strings.Contains(text, gone) {
				t.Errorf("%s says %q", where, gone)
			}
		}
	}
	for _, c := range all {
		check(c.CommandPath(), c.Short+"\n"+c.Long)
		c.Flags().VisitAll(func(f *pflag.Flag) {
			check(c.CommandPath()+" --"+f.Name, f.Usage)
			// pflag takes a word in backquotes for the name of the value.
			if strings.Contains(f.Usage, "`") {
				t.Errorf("%s --%s has backquotes in its text, so the flag is shown with what is in them as its value", c.CommandPath(), f.Name)
			}
		})
	}
}

func TestInit_NamesTheMCPServer(t *testing.T) {
	for name, args := range map[string][]string{
		"no provider": nil,
		"registry":    {"--source", "hashicorp/aws", "--provider-version", "6.60.0"},
		"dynamic":     {"--dynamic-source", "ubiquex/aws", "--provider-version", "0.1.0"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			out, err := runUbx(t, nil, append([]string{"init", "--dir", dir}, args...)...)
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			file, err := os.ReadFile(filepath.Join(dir, ".ubx", "config.hcl"))
			if err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"the output": out, "the file": string(file)} {
				if !strings.Contains(text, "next: ") || !strings.Contains(text, orWithAnAgent) {
					t.Errorf("%s does not name both next steps:\n%s", where, text)
				}
			}
			if cfg := loadConfigFrom(t, dir); cfg.Stack == "" {
				t.Error("the file has no stack")
			}
		})
	}
}

// TestScan_NoAuditLogForTheProvider: nothing was looked up, so scan does not
// speak of CloudTrail, nor say to look again.
func TestScan_NoAuditLogForTheProvider(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adoptViaCLI(t, ledgerDir, "payments", "fake_widget", "w", `{"name":"w","tags":{"env":"prod"}}`, env)
	out, err := runUbx(t, env, "scan", "--provider", fakeProviderBinary, "--stack", "payments", "--type", "fake_widget", "--name", "w",
		"--lookup", `{"name":"w","tags":{"env":"staging"}}`, "--ledger-dir", ledgerDir)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "attribution: not known (ubx has no audit log to read for this provider)") {
		t.Errorf("does not say that there is no audit log: %s", out)
	}
	shipped, err := runUbx(t, env, "ship", mustExtractShipHash(t, out), "--ledger-dir", ledgerDir, "--yes")
	if err != nil {
		t.Fatalf("%v: %s", err, shipped)
	}
	blamed, err := runUbx(t, nil, "blame", "payments.fake_widget.w", "--ledger-dir", ledgerDir)
	if err != nil || !strings.Contains(blamed, "unattributed (ubx has no audit log to read for this provider)") {
		t.Errorf("blame: %v: %s", err, blamed)
	}
	for where, text := range map[string]string{"scan": out, "ship": shipped, "blame": blamed} {
		for _, not := range []string{"CloudTrail", "cloudtrail", "re-scan"} {
			if strings.Contains(text, not) {
				t.Errorf("%s says %q: %s", where, not, text)
			}
		}
	}
}

// TestAuditLog_ByProvider: which log is opened, by the source as the config
// names it or by the resource type.
func TestAuditLog_ByProvider(t *testing.T) {
	cfg := &Config{Providers: map[string]map[string]any{"prod": {"source": "ubiquex/google"}, "watch": {"source": "ubiquex/datadog"}}}
	for _, tt := range []struct{ source, typ, want string }{
		{"hashicorp/aws", "aws_sqs_queue", "hashicorp/aws"},
		{"", "aws_sqs_queue", "hashicorp/aws"},
		{"", "google_storage_bucket", "hashicorp/google"},
		{"prod", "google_storage_bucket", "hashicorp/google"},
		{"hashicorp/helm", "helm_release", "hashicorp/helm"},
		{"watch", "datadog_monitor", ""},
		{"hashicorp/random", "random_pet", ""},
		{"", "fake_widget", ""},
	} {
		opened := ""
		orig := openAuditLog
		openAuditLog = func(ctx context.Context, source string, _ json.RawMessage, _ K8sAuditConfig) (core.EventLookup, core.AttributionBackend, func() error, error) {
			opened = source
			return auditLog{}, core.AttributionBackend{UnattributedKind: "audit_unattributed"}, func() error { return nil }, nil
		}
		addr := core.Address{Stack: "s", Type: tt.typ, Name: "x"}
		now := core.Resolution{ResolvedAt: time.Now().UTC().Format(time.RFC3339)}
		drift, genesis := &core.Proposal{Resolution: now}, &core.Proposal{Resolution: now}
		attributeDrift(context.Background(), core.Open(t.TempDir()), addr, &core.ScanResult{Address: addr, Observed: json.RawMessage(`{"id":"x"}`)}, drift, nil, declaredSource(cfg, tt.source), K8sAuditConfig{})
		driftOpened := opened
		opened = ""
		attributeGenesis(context.Background(), addr, json.RawMessage(`{"id":"x"}`), genesis, nil, declaredSource(cfg, tt.source), K8sAuditConfig{}, nil)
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
