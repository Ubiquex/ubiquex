package cli

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-420. What the API filled in stays, with little written each time.

// little is the least that somebody writes for each type, and one thing that they
// change.
func little() map[string]struct {
	config  obj
	at      string
	to      any
	changes string // the path that changes, if it isn't at
} {
	type least = struct {
		config  obj
		at      string
		to      any
		changes string
	}
	meta := func() obj { return obj{"name": "b"} }
	labels := func() obj { return obj{"app": "web"} }
	return map[string]least{
		"fake_namespace": {obj{"metadata": meta()}, "metadata.labels", obj{"team": "a"}, "metadata.labels.team"},
		"fake_deployment": {obj{"metadata": meta(), "spec": obj{"selector": obj{"matchLabels": labels()}, "replicas": 1,
			"template": obj{"metadata": obj{"labels": labels()}, "spec": obj{"containers": []any{obj{"name": "web", "image": "web:1"}}}}}}, "spec.replicas", 2, ""},
		"fake_service": {obj{"metadata": meta(), "spec": obj{"selector": labels(), "ports": []any{obj{"port": 80}}}}, "spec.selector.app", "api", ""},
	}
}

// writtenByTheAPI is what the API changes by itself with each write.
var writtenByTheAPI = []string{"etag", "status.observedGeneration", "metadata.generation", "metadata.resourceVersion", `metadata.annotations["deployment.kubernetes.io/revision"]`}

// plain is v as JSON has it, without what is null.
func plain(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(jsonOf(t, v)), &out); err != nil {
		t.Fatal(err)
	}
	return noNulls(out).(map[string]any)
}

func noNulls(v any) any {
	switch v := v.(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, el any) bool { return el == nil })
		for _, el := range v {
			noNulls(el)
		}
	case []any:
		for _, el := range v {
			noNulls(el)
		}
	}
	return v
}

// put sets what is at path in v, also if the object that it is in isn't there.
func put(t *testing.T, v map[string]any, path string, to any) {
	t.Helper()
	if i := strings.LastIndex(path, "."); i > 0 {
		if in, _ := core.ValueAt(v, path[:i]); in == nil {
			put(t, v, path[:i], map[string]any{})
		}
	}
	if !core.SetValueAt(v, path, to) {
		t.Fatalf("nothing can be set at %s", path)
	}
}

// TestFilledIn_LittleWritten: a resource is made, planned again, changed in one
// thing, scanned and deleted, with only what somebody has to write each time. The
// plan has that one thing, and nothing that the API filled in goes from the ledger.
func TestFilledIn_LittleWritten(t *testing.T) {
	for typ, l := range little() {
		t.Run(typ, func(t *testing.T) {
			c := cloudStack(t, typ)
			c.create(t, l.config)
			c.settled(t, l.config)
			before := map[string]any(recordedState(t, c.changeHarness, c.addr))
			if has, api := jsonOf(t, plain(t, before)), jsonOf(t, plain(t, c.held(t))); has != api {
				t.Errorf("the ledger has\n%s\nand the API\n%s", has, api)
			}

			config := plain(t, l.config)
			put(t, config, l.at, l.to)
			p, mod := c.modify(t, config)
			path, to := l.at, jsonOf(t, l.to)
			if l.changes != "" {
				path = l.changes
				for _, v := range l.to.(obj) {
					to = jsonOf(t, v)
				}
			}
			for path, raw := range mod.After {
				var v any
				if err := json.Unmarshal(raw, &v); err != nil {
					t.Fatal(err)
				}
				mod.After[path] = json.RawMessage(jsonOf(t, v))
			}
			changes(t, mod, map[string]string{path: to})
			c.applied(t, p)
			c.settled(t, config)

			after := map[string]any(recordedState(t, c.changeHarness, c.addr))
			put(t, before, path, json.RawMessage(to))
			for _, name := range writtenByTheAPI {
				core.RemoveValueAt(before, name)
				core.RemoveValueAt(after, name)
			}
			if had, has := jsonOf(t, plain(t, before)), jsonOf(t, plain(t, after)); had != has {
				t.Errorf("the ledger had\n%s\nand has\n%s", had, has)
			}
			c.destroyed(t)
		})
	}
}
