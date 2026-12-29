package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveAndPlan_RefuseAnUnknownField: a field that ubx does not know in an
// intent file is refused and named, wherever it is, with exit 2. Left out, the
// proposal would say less than the file. Nothing is written.
func TestResolveAndPlan_RefuseAnUnknownField(t *testing.T) {
	const intent = `{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": {"summary": "a widget"},
  "resources": [{"type": "fake_widget", "name": "a", "op": "create", "config": {"name": "widget-a"}, "sources": [{"kind": "issue", "ref": "PAY-1"}]}]}`
	for says, content := range map[string]string{
		`unknown field "more"`:    strings.Replace(intent, `"resources"`, `"more": [{"name": "b"}], "resources"`, 1),
		`unknown field "count"`:   strings.Replace(intent, `"op"`, `"count": 3, "op"`, 1),
		`unknown field "version"`: strings.Replace(intent, `"ref"`, `"version": "v1", "ref"`, 1),
		"there is more after":     intent + intent,
		"":                        intent,
	} {
		dir, root := t.TempDir(), t.TempDir()
		file, out := filepath.Join(dir, "intent.json"), filepath.Join(dir, "resolved.json")
		writeFile(t, file, content)
		withSettings(t, root, "payments")
		before := snapshot(t, root)
		for _, args := range [][]string{{"resolve", file, "--out", out}, {"plan", file}} {
			printed, err := runUbx(t, []string{"FAKEPROVIDER_MODE=ok-v6"}, append(args, "--ledger", root)...)
			if says == "" {
				requireExitCode(t, err, 0, printed)
				continue
			}
			if exitCode(err) != 2 || !strings.Contains(errText(err), says) || !strings.Contains(errText(err), file) {
				t.Errorf("ubx %s, %q: exit %d, %v", args[0], says, exitCode(err), err)
			}
		}
		if says == "" {
			continue
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("%q: ubx resolve wrote a file (%v)", says, err)
		}
		if got := changed(before, snapshot(t, root)); len(got) > 0 {
			t.Errorf("%q left %q in the ledger's directory", says, got)
		}
	}
}
