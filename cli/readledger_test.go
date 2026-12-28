package cli

import (
	"encoding/json"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// readLedger is what why, history or state answers about the ledger in dir,
// as text and, unless into is nil, in into. It is for a test of something
// else that has to see what the ledger holds. dir needs no config; without a
// stack in args it is that of the newest proposal.
func readLedger(t *testing.T, dir, tool string, args map[string]any, into any) string {
	t.Helper()
	ask := map[string]any{}
	for k, v := range args {
		ask[k] = v
	}
	if ask["stack"] == nil {
		l := core.Open(dir)
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		p, err := l.Read(head)
		if err != nil {
			t.Fatalf("the newest proposal in %s: %v", dir, err)
		}
		ask["stack"] = p.Stack
	}
	stack := ask["stack"].(string)
	served := &servedStacks{byName: map[string]*servedStack{}, startTimer: startTimer}
	served.byName[stack] = &servedStack{Name: stack, Root: dir, Cfg: &Config{Stack: stack}, set: served}
	res := callTool(t, connectServed(t, served), tool, ask)
	text := toolTextContent(t, res)
	if res.IsError {
		t.Fatalf("%s %v: %s", tool, args, text)
	}
	if into != nil {
		if err := json.Unmarshal([]byte(text), into); err != nil {
			t.Fatalf("%s %v: %v\n%s", tool, args, err, text)
		}
	}
	return text
}

// whyOf is readLedger for why on one subject.
func whyOf(t *testing.T, dir, subject string) (whyServedJSON, string) {
	t.Helper()
	var out whyServedJSON
	text := readLedger(t, dir, "why", map[string]any{"subject": subject}, &out)
	return out, text
}
