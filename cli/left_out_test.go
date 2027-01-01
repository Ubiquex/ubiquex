package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-408, ADR 0023: what a change leaves out and the provider decided stays, at
// every depth, and null takes it out. The types of mode cloud-v6 are in
// provider/internal/fakeprovider/cloud.go.

// cloud is a served stack with one resource, b, of typ.
type cloud struct {
	*changeHarness
	typ string
}

func cloudStack(t *testing.T, typ string) cloud {
	t.Helper()
	root := t.TempDir()
	t.Setenv("FAKEPROVIDER_MODE", "cloud-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	t.Setenv(pwVar, pwValue)
	t.Setenv(otherVar, otherValue)
	withSettings(t, root, "payments", secrets("db_password", "other"))
	return cloud{newChangeHarnessFor(t, root, "payments."+typ+".b"), typ}
}

func (c cloud) args(op string, config obj) obj {
	return change(op+" b", obj{"type": c.typ, "name": "b", "op": op, "config": config})
}

func (c cloud) create(t *testing.T, config obj) string {
	t.Helper()
	return vaultApplied(t, c.changeHarness, c.args("create", config))
}

// modify plans it and returns the plan, and what it changes.
func (c cloud) modify(t *testing.T, config obj) (planJSON, core.Modification) {
	t.Helper()
	p := c.plan(t, c.args("modify", config))
	return p, c.planned(t, p)
}

func (c cloud) planned(t *testing.T, p planJSON) core.Modification {
	t.Helper()
	mods := c.waiting(t, "payments", p.ProposalHash).Delta.Modifies
	if len(mods) != 1 {
		t.Fatalf("%d modifies", len(mods))
	}
	return mods[0]
}

func (c cloud) applied(t *testing.T, p planJSON) {
	t.Helper()
	c.approveAll(t, p)
	if out := c.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
}

func (c cloud) scanB(t *testing.T) scanServedResource {
	t.Helper()
	var out scanServedJSON
	callToolJSON(t, c.session, "scan", obj{"stack": "payments", "address": c.addr}, &out)
	return out.Resources[0]
}

// settled fails unless a scan is clean, and config planned again changes nothing.
func (c cloud) settled(t *testing.T, config obj) {
	t.Helper()
	if got := c.scanB(t); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
	if _, mod := c.modify(t, config); len(mod.Before)+len(mod.After) > 0 {
		t.Errorf("planned again: %s", jsonOf(t, mod))
	}
}

func (c cloud) file() string {
	return filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), c.typ+"-b.json")
}

func (c cloud) held(t *testing.T) (held obj) {
	t.Helper()
	raw, err := os.ReadFile(c.file())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &held); err != nil {
		t.Fatal(err)
	}
	return held
}

// setHeld changes what the provider has at path, behind ubx's back. nil takes it
// away.
func (c cloud) setHeld(t *testing.T, path string, v any) {
	t.Helper()
	held := map[string]any(c.held(t))
	if v == nil {
		core.RemoveValueAt(held, path)
	} else if !core.SetValueAt(held, path, v) {
		keep, _ := core.ValueAt(held, path[:strings.LastIndex(path, ".")])
		keep.(map[string]any)[path[strings.LastIndex(path, ".")+1:]] = v
	}
	writeFile(t, c.file(), jsonOf(t, held))
}

// sent is what the provider was sent last, without what is null.
func (c cloud) sent(t *testing.T) (sent obj) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), "sent.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if err := json.Unmarshal(lines[len(lines)-1], &sent); err != nil {
		t.Fatal(err)
	}
	return sent
}

// sentNull fails unless the last change that the provider was asked for has null at
// paths, and unknown nowhere where the state before it has something (UBI-406).
func sentNull(t *testing.T, stateDir string, paths ...string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "asked.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	var asked struct{ Prior, Planned obj }
	if err := json.Unmarshal(lines[len(lines)-1], &asked); err != nil {
		t.Fatal(err)
	}
	if len(asked.Prior) == 0 {
		t.Fatal("the last one was a create")
	}
	for k, was := range asked.Prior {
		if was != nil && strings.Contains(jsonOf(t, asked.Planned[k]), "(unknown)") {
			t.Errorf("%s was %s and was sent as %s", k, jsonOf(t, was), jsonOf(t, asked.Planned[k]))
		}
	}
	for _, path := range paths {
		if v, there := core.ValueAt(map[string]any(asked.Planned), path); !there || v != nil {
			t.Errorf("%s was sent as %s", path, jsonOf(t, v))
		}
	}
}

func (c cloud) sentNull(t *testing.T, paths ...string) {
	t.Helper()
	sentNull(t, os.Getenv("FAKEPROVIDER_STATE_DIR"), paths...)
}

// at is the JSON of what v has at path.
func at(t *testing.T, v obj, path string) string {
	t.Helper()
	got, _ := core.ValueAt(map[string]any(v), path)
	return jsonOf(t, got)
}

// changes fails unless mod changes exactly these paths, each to this JSON, and ""
// takes one out.
func changes(t *testing.T, mod core.Modification, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for path := range mod.Before {
		got[path] = ""
	}
	for path, raw := range mod.After {
		got[path] = string(raw)
	}
	if jsonOf(t, got) != jsonOf(t, want) {
		t.Errorf("it changes\n%s\nand not\n%s", jsonOf(t, got), jsonOf(t, want))
	}
}

// shapes is what an author writes for each type, and a change to it that says
// nothing about the rest.
func shapes() map[string]struct {
	config  func() obj
	edit    func(obj)
	changes map[string]string
} {
	type shape = struct {
		config  func() obj
		edit    func(obj)
		changes map[string]string
	}
	in := func(v any, keys ...string) obj {
		for _, k := range keys {
			v = v.(obj)[k]
		}
		return v.(obj)
	}
	labels := func() obj { return obj{"app": "web"} }
	return map[string]shape{
		"fake_network": {
			func() obj {
				return obj{"name": "b", "tags": obj{"team": "a"}, "properties": obj{"addressSpace": obj{"addressPrefixes": []any{"10.0.0.0/16"}},
					"subnets": []any{obj{"name": "one", "properties": obj{"addressPrefix": "10.0.1.0/24"}}, obj{"name": "two", "properties": obj{"addressPrefix": "10.0.2.0/24"}}}}}
			},
			func(c obj) { in(c, "tags")["team"] = "b" },
			map[string]string{"tags.team": `"b"`},
		},
		"fake_storage": {
			func() obj {
				return obj{"name": "b", "kind": "StorageV2", "sku": obj{"name": "Standard_LRS"},
					"properties": obj{"allowedCopyScope": "AAD", "networkAcls": obj{"defaultAction": "Deny", "ipRules": []any{obj{"value": "192.0.2.1"}}}}}
			},
			func(c obj) { in(c, "properties")["accessTier"] = "Cool" },
			map[string]string{"properties.accessTier": `"Cool"`},
		},
		"fake_deployment": {
			func() obj {
				return obj{"metadata": obj{"name": "b", "labels": labels(), "annotations": obj{"owner": "me"}}, "spec": obj{"selector": obj{"matchLabels": labels()},
					"template": obj{"metadata": obj{"labels": labels()}, "spec": obj{"containers": []any{
						obj{"name": "web", "image": "web:1", "ports": []any{obj{"containerPort": 80}}, "env": []any{obj{"name": "A", "value": "1"}}},
						obj{"name": "sidecar", "image": "proxy:1"}}}}}}
			},
			func(c obj) { in(c, "spec")["replicas"] = 3 },
			map[string]string{"spec.replicas": `3`},
		},
		"fake_service": {
			func() obj {
				return obj{"metadata": obj{"name": "b"}, "spec": obj{"selector": labels(), "ports": []any{obj{"port": 80}}}}
			},
			func(c obj) { in(c, "spec", "selector")["app"] = "api" },
			map[string]string{"spec.selector.app": `"api"`},
		},
		"fake_webhook": {
			func() obj {
				return obj{"name": "b", "config": obj{"url": "https://a.example", "secret": ref("db_password")}}
			},
			func(c obj) { in(c, "config")["url"] = "https://b.example" },
			map[string]string{"config.url": `"https://b.example"`},
		},
	}
}

// TestLeftOut_TheSameAgain: the same config planned again right after it was
// applied has nothing to change, and a scan is clean, for a create and for a
// change of something else. The provider is sent all that it decided.
func TestLeftOut_TheSameAgain(t *testing.T) {
	for typ, shape := range shapes() {
		t.Run(typ, func(t *testing.T) {
			c := cloudStack(t, typ)
			config := shape.config()
			c.create(t, config)
			c.settled(t, config)
			shape.edit(config)
			p, mod := c.modify(t, config)
			changes(t, mod, shape.changes)
			if strings.Contains(p.Render, "leaves them out") || strings.Contains(p.Next, "leaves them out") {
				t.Errorf("something is named as left out:\n%s\n%s", p.Next, p.Render)
			}
			before := c.held(t)
			c.applied(t, p)
			c.settled(t, config)
			for path, want := range shape.changes {
				if got := at(t, c.held(t), path); got != want {
					t.Errorf("%s: %s", path, got)
				}
				core.SetValueAt(map[string]any(before), path, json.RawMessage(want))
			}
			after := c.held(t)
			for _, own := range []string{"etag", "updated_at", "status", "metadata.generation", "metadata.resourceVersion", `metadata.annotations["deployment.kubernetes.io/revision"]`} {
				core.RemoveValueAt(map[string]any(before), own)
				core.RemoveValueAt(map[string]any(after), own)
			}
			if jsonOf(t, before) != jsonOf(t, after) {
				t.Errorf("the provider had\n%s\nand has\n%s", jsonOf(t, before), jsonOf(t, after))
			}
		})
	}
}

// TestLeftOut_SubnetsOfTheirOwn: a network whose subnets are resources of their
// own keeps them when a tag of the network changes. A write without them deletes
// them.
func TestLeftOut_SubnetsOfTheirOwn(t *testing.T) {
	c := cloudStack(t, "fake_network")
	config := obj{"name": "b", "tags": obj{"team": "a"}, "properties": obj{"addressSpace": obj{"addressPrefixes": []any{"10.0.0.0/16"}}}}
	c.create(t, config)
	c.setHeld(t, "properties.subnets", []any{obj{"name": "one", "id": "/subnets/x", "properties": obj{"addressPrefix": "10.0.1.0/24", "privateEndpointNetworkPolicies": "Enabled", "provisioningState": "Succeeded"}}})
	// Somebody could have added it by hand, so the network says so once.
	if got := c.scanB(t); got.Status != scanDrifted {
		t.Fatalf("scan: %+v", got)
	}
	var keep planJSON
	callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "keep"), &keep)
	c.approve(t, keep.ApprovalURL)

	config["tags"] = obj{"team": "b"}
	p, mod := c.modify(t, config)
	changes(t, mod, map[string]string{"tags.team": `"b"`})
	if strings.Contains(p.Render, "subnets") {
		t.Errorf("the page:\n%s", p.Render)
	}
	c.applied(t, p)
	if got := at(t, c.sent(t), "properties.subnets"); got != `[{"id":"/subnets/x","name":"one","properties":{"addressPrefix":"10.0.1.0/24","privateEndpointNetworkPolicies":"Enabled","provisioningState":"Succeeded"}}]` {
		t.Errorf("the provider was sent the subnets %s", got)
	}
	c.settled(t, config)
}

// removals fails unless the page has each path as before, and nothing after.
func removals(t *testing.T, p planJSON, paths ...string) {
	t.Helper()
	for _, path := range paths {
		_, rest, ok := strings.Cut(p.Render, "\n    "+path+"\n      before  ")
		_, rest, _ = strings.Cut(rest, "\n")
		if !ok || !strings.HasPrefix(strings.TrimSpace(rest), "after   (not set)") {
			t.Errorf("the page shows no removal of %s:\n%s", path, p.Render)
		}
	}
}

func mixedConfig(more obj) obj {
	config := obj{"name": "b", "note": "n", "zone": "z9", "options": obj{"note": "on", "size": 7, "token": "t"}, "keys": obj{"mine": "1", "too": "2"}, "labels": obj{"l": "1"},
		"named": []any{obj{"name": "x", "note": "nx", "made": "own"}, obj{"name": "y", "note": "ny"}}}
	for k, v := range more {
		config[k] = v
	}
	return config
}

// TestLeftOut_Null: null takes a value out at the top, in an object, in an object
// in a list, and a key of a map. The page shows each as a removal, and then it
// stays out.
func TestLeftOut_Null(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, mixedConfig(nil))
	config := obj{"name": "b", "note": nil, "zone": nil, "options": obj{"note": nil, "size": nil, "token": "t"}, "keys": obj{"mine": nil, "too": "2"}, "labels": obj{"l": nil},
		"named": []any{obj{"name": "x", "note": nil, "made": nil}, obj{"name": "y", "note": "ny"}}}
	p, mod := c.modify(t, config)
	removals(t, p, "note", "zone", "options.note", "options.size", "keys.mine", "labels.l")
	saysAll(t, "the page", p.Render, []string{"taken out of what was there before:", `named.0.note = "nx"`, `named.0.made = "own"`})
	if strings.Contains(string(mod.After["keys"])+string(mod.After["labels"]), "null") {
		t.Errorf("a key is null: %s", jsonOf(t, mod.After))
	}
	c.applied(t, p)
	c.sentNull(t, "note", "zone", "options.note", "options.size", "named.0.note", "named.0.made")
	sent := c.sent(t)
	for path, want := range map[string]string{"note": "null", "zone": "null", "options.note": "null", "options.size": "null", "keys": `{"too":"2"}`, "labels": "{}", "named.0.note": "null", "named.0.made": "null", "named.1.made": `"of-y"`} {
		if got := at(t, sent, path); got != want {
			t.Errorf("the provider was sent %s: %s", path, got)
		}
	}
	// The provider decides again, and that is no drift and no change.
	if got := at(t, c.held(t), "options.size") + at(t, c.held(t), "zone") + at(t, c.held(t), "named.0.made"); got != `3"z1""of-x"` {
		t.Errorf("the provider made %s", got)
	}
	c.settled(t, config)
	// And what it made stays, and is nothing that a change had set.
	left := obj{"name": "b", "options": obj{"token": "t"}, "keys": obj{"too": "2"}, "named": []any{obj{"name": "x"}, obj{"name": "y", "note": "ny"}}}
	c.settled(t, left)
	if p, _ := c.modify(t, left); strings.Contains(p.Next, "leaves them out") {
		t.Errorf("next: %s", p.Next)
	}
}

// TestLeftOut_NullOfWhatHasToBeThere: that is refused, and nothing is planned.
func TestLeftOut_NullOfWhatHasToBeThere(t *testing.T) {
	c := cloudStack(t, "fake_service")
	config := shapes()["fake_service"].config()
	c.create(t, config)
	config["spec"].(obj)["ports"] = []any{obj{"port": nil}}
	msg := callToolError(t, c.session, "plan", planArgs("payments", c.args("modify", config)))
	saysAll(t, "the refusal", msg, []string{"spec.ports.0.port", "can't be without"})
}

// TestLeftOut_AuthorsOnly: what only an author can set is taken out if a change
// leaves it out, in an object too, and the page shows it.
func TestLeftOut_AuthorsOnly(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, mixedConfig(nil))
	config := obj{"name": "b", "zone": "z9", "options": obj{"size": 7}, "keys": obj{"mine": "1", "too": "2"},
		"named": []any{obj{"name": "x", "made": "own"}, obj{"name": "y", "note": "ny"}}}
	p, mod := c.modify(t, config)
	removals(t, p, "note", "options.note", "options.token", "labels")
	saysAll(t, "the page", p.Render, []string{`named.0.note = "nx"`})
	if _, changed := mod.Before["options.arn"]; changed || strings.Contains(p.Next, "leaves them out") {
		t.Errorf("%s\n%s", jsonOf(t, mod), p.Next)
	}
	c.applied(t, p)
	if got := at(t, c.held(t), "options"); got != `{"arn":"arn-b","size":7}` {
		t.Errorf("the provider has %s", got)
	}
	c.settled(t, config)
}

// TestLeftOut_Lists: an element takes what it leaves out from the one that it
// surely is, and from no other.
func TestLeftOut_Lists(t *testing.T) {
	el := func(key, id string, more ...any) obj {
		o := obj{}
		if id != "" {
			o[key] = id
		}
		for i := 0; i < len(more); i += 2 {
			o[more[i].(string)] = more[i+1]
		}
		return o
	}
	for name, tc := range map[string]struct {
		attr string // named, plain or bag
		// first is what a create has. theirs is what the provider made of it by hand
		// then, by element, so that no default can stand in for it.
		first, second []obj
		made          []string // of second, "" for one that has to have nothing filled in
		gone          []string // on the page
	}{
		"a new one at the front": {"named", []obj{el("name", "x"), el("name", "y")}, []obj{el("name", "new"), el("name", "x"), el("name", "y")}, []string{"", "m0", "m1"}, nil},
		"one from the middle":    {"named", []obj{el("name", "x"), el("name", "y"), el("name", "z")}, []obj{el("name", "x"), el("name", "z")}, []string{"m0", "m2"}, []string{`named.1 = the whole element with name "y"`}},
		"two in another order":   {"named", []obj{el("name", "x"), el("name", "y")}, []obj{el("name", "y"), el("name", "x")}, []string{"m1", "m0"}, nil},
		"one changed":            {"named", []obj{el("name", "x", "note", "1"), el("name", "y")}, []obj{el("name", "x", "note", "2"), el("name", "y")}, []string{"m0", "m1"}, nil},
		"another name is another": {"named", []obj{el("name", "x"), el("name", "y")}, []obj{el("name", "x"), el("name", "w")}, []string{"m0", ""},
			[]string{`named.1 = the whole element with name "y"`}},
		"no name, a new one at the front":        {"plain", []obj{el("text", "x"), el("text", "y")}, []obj{el("text", "new"), el("text", "x"), el("text", "y")}, []string{"", "m0", "m1"}, nil},
		"no name, one from the middle":           {"plain", []obj{el("text", "x"), el("text", "y"), el("text", "z")}, []obj{el("text", "x"), el("text", "z")}, []string{"m0", "m2"}, []string{`plain.1 = {`}},
		"no name, two in another order":          {"plain", []obj{el("text", "x"), el("text", "y")}, []obj{el("text", "y"), el("text", "x")}, []string{"m1", "m0"}, nil},
		"no name, one changed":                   {"plain", []obj{el("text", "x"), el("text", "y")}, []obj{el("text", "x"), el("text", "y2")}, []string{"m0", "m1"}, nil},
		"no name, two changed":                   {"plain", []obj{el("text", "x"), el("text", "y"), el("text", "z")}, []obj{el("text", "x2"), el("text", "y2"), el("text", "z")}, []string{"", "", "m2"}, []string{"plain.0 = {", "plain.1 = {"}},
		"two that are the same":                  {"plain", []obj{el("text", "x"), el("text", "x")}, []obj{el("text", "x"), el("text", "x")}, []string{"m0", "m1"}, nil},
		"two that are the same, and a new one":   {"plain", []obj{el("text", "x"), el("text", "x")}, []obj{el("text", "y"), el("text", "x"), el("text", "x")}, []string{"", "m0", "m1"}, nil},
		"two that are the same, and a third":     {"plain", []obj{el("text", "x"), el("text", "x")}, []obj{el("text", "x"), el("text", "x"), el("text", "x")}, []string{"", "", ""}, []string{"plain.0 = {", "plain.1 = {"}},
		"two that are the same, and one is gone": {"plain", []obj{el("text", "x"), el("text", "x")}, []obj{el("text", "x")}, []string{""}, []string{"plain.0 = {", "plain.1 = {"}},
		"a set, a new one":                       {"bag", []obj{el("text", "k"), el("text", "m")}, []obj{el("text", "a"), el("text", "k"), el("text", "m")}, []string{"m0", "m1", ""}, nil},
		"a set, one taken out":                   {"bag", []obj{el("text", "k"), el("text", "m")}, []obj{el("text", "m")}, []string{"m1"}, []string{"bag.0 = {"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := cloudStack(t, "fake_mixed")
			c.create(t, obj{"name": "b", tc.attr: tc.first})
			held := c.held(t)
			for i, v := range held[tc.attr].([]any) {
				v.(map[string]any)["made"] = "m" + string(rune('0'+i))
			}
			c.setHeld(t, tc.attr, held[tc.attr])
			var keep planJSON
			callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "keep"), &keep)
			c.approve(t, keep.ApprovalURL)

			config := obj{"name": "b", "note": "too", tc.attr: tc.second}
			p, mod := c.modify(t, config)
			var after []map[string]any
			if mod.After[tc.attr] == nil { // then nothing in it changes
				mod.After[tc.attr] = json.RawMessage(jsonOf(t, held[tc.attr]))
			}
			if err := json.Unmarshal(mod.After[tc.attr], &after); err != nil {
				t.Fatalf("%v: %s", err, jsonOf(t, mod))
			}
			for i, want := range tc.made {
				got, _ := after[i]["made"].(string)
				if got != want {
					t.Errorf("element %d of %s has made %q, want %q", i, mod.After[tc.attr], got, want)
				}
			}
			if len(after) != len(tc.made) {
				t.Errorf("%s", mod.After[tc.attr])
			}
			if got := strings.Contains(p.Render, "taken out of what was there before:"); got != (len(tc.gone) > 0) {
				t.Errorf("the page:\n%s", p.Render)
			}
			saysAll(t, "the page", p.Render, tc.gone)
			c.applied(t, p)
			if got := c.scanB(t); got.Status != scanClean {
				t.Errorf("scan: %+v", got)
			}
			c.settled(t, config)
		})
	}
}

// TestLeftOut_OneImage: of a list, which is sent and shown as a whole, the page says
// which attribute of which element changes, and what is new.
func TestLeftOut_OneImage(t *testing.T) {
	c := cloudStack(t, "fake_deployment")
	config := shapes()["fake_deployment"].config()
	c.create(t, config)
	pod := config["spec"].(obj)["template"].(obj)["spec"].(obj)
	first := pod["containers"].([]any)[0].(obj)
	was := first["image"]
	first["image"] = "web:2"
	p, _ := c.modify(t, config)
	saysAll(t, "the page", p.Render, []string{fmt.Sprintf("    spec.template.spec.containers\n      what changes in it:\n        spec.template.spec.containers.0.image: %q -> \"web:2\"\n      before  [", was)})
	c.applied(t, p)
	pod["containers"] = append(pod["containers"].([]any), obj{"name": "log", "image": "log:1"})
	p, _ = c.modify(t, config)
	saysAll(t, "the page", p.Render, []string{"what changes in it:\n        spec.template.spec.containers.2 is new: the whole element with name \"log\"\n      before  ["})
	c.applied(t, p)
	c.settled(t, config)
}

// TestLeftOut_Sidecar: a container that is left out of a deployment is gone, and
// the page says which one, although the provider had filled in most of it.
func TestLeftOut_Sidecar(t *testing.T) {
	c := cloudStack(t, "fake_deployment")
	config := shapes()["fake_deployment"].config()
	c.create(t, config)
	pod := config["spec"].(obj)["template"].(obj)["spec"].(obj)
	pod["containers"] = pod["containers"].([]any)[:1]
	p, _ := c.modify(t, config)
	saysAll(t, "the page", p.Render, []string{"taken out of what was there before:\n        spec.template.spec.containers.1 = the whole element with name \"sidecar\"\n"})
	c.applied(t, p)
	c.settled(t, config)
}

// TestLeftOut_MapKeys: a key that a change has set goes when a change leaves it
// out. One that the provider made stays, and the page says so.
func TestLeftOut_MapKeys(t *testing.T) {
	const revision = `metadata.annotations["deployment.kubernetes.io/revision"]`
	c := cloudStack(t, "fake_deployment")
	config := shapes()["fake_deployment"].config()
	c.create(t, config)
	config["metadata"] = obj{"name": "b", "annotations": obj{"new": "1"}, "labels": obj{"app": "web"}}
	p, mod := c.modify(t, config)
	changes(t, mod, map[string]string{"metadata.annotations.owner": "", "metadata.annotations.new": `"1"`})
	removals(t, p, "metadata.annotations.owner")
	saysAll(t, "the page", p.Render, []string{core.WhyLeftOutKey + ":\n      " + revision + "\n"})
	if strings.Contains(p.Next, "revision") {
		t.Errorf("next: %s", p.Next)
	}
	c.applied(t, p)
	if got := at(t, c.sent(t), "metadata.annotations"); got != `{"deployment.kubernetes.io/revision":"1","new":"1"}` {
		t.Errorf("the provider was sent %s", got)
	}
	c.settled(t, config)
	// It can still be taken out by its name.
	config["metadata"].(obj)["annotations"] = obj{"new": "1", "deployment.kubernetes.io/revision": nil}
	p, _ = c.modify(t, config)
	removals(t, p, revision)
}

// TestLeftOut_NamesWhatAChangeSet: what a change had set, and the provider can
// decide, stays if it is left out. The page and next name it, at the top too, and
// say how to take it out.
func TestLeftOut_NamesWhatAChangeSet(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, mixedConfig(nil))
	config := mixedConfig(obj{"options": obj{"note": "on", "token": "t"}, "note": "other",
		"named": []any{obj{"name": "x", "note": "nx"}, obj{"name": "y", "note": "ny"}}})
	delete(config, "zone")
	delete(config, "keys")
	p, mod := c.modify(t, config)
	changes(t, mod, map[string]string{"note": `"other"`})
	saysAll(t, "the page", p.Render, []string{core.WhyLeftOutKept + ":\n      keys\n      named.0.made\n      options.size\n      zone\n"})
	saysAll(t, "next", p.Next, []string{c.addr + ": keys; " + c.addr + ": named.0.made; " + c.addr + ": options.size; " + c.addr + ": zone. ", "plan again with null in place of each"})
	c.applied(t, p)
	if got := at(t, c.sent(t), "options.size") + at(t, c.sent(t), "zone") + at(t, c.sent(t), "keys.mine"); got != `7"z9""1"` {
		t.Errorf("the provider was sent %s", got)
	}
	// They are still what a change had set.
	if p, _ := c.modify(t, config); !strings.Contains(p.Next, "options.size") {
		t.Errorf("next: %s", p.Next)
	}
}

// TestLeftOut_Drift: a difference in an object that a person can have made is
// drift, also where there was nothing before. One that only the provider can make
// is not.
func TestLeftOut_Drift(t *testing.T) {
	c := cloudStack(t, "fake_webhook")
	config := shapes()["fake_webhook"].config()
	c.create(t, config)
	c.setHeld(t, "last_response.code", 200)
	c.setHeld(t, "last_response.message", "OK")
	c.settled(t, config)

	c.setHeld(t, "config.insecure_ssl", "1")
	if got := c.scanB(t); got.Status != scanDrifted {
		t.Errorf("scan: %+v", got)
	}

	c = cloudStack(t, "fake_mixed")
	c.create(t, obj{"name": "b", "options": obj{"size": 1}, "named": []any{obj{"name": "x"}}})
	c.setHeld(t, "options.on", true) // the ledger has null
	if got := c.scanB(t); got.Status != scanDrifted {
		t.Errorf("scan: %+v", got)
	}
	c.setHeld(t, "options.on", nil)
	c.setHeld(t, "named.0.on", true)
	if got := c.scanB(t); got.Status != scanDrifted {
		t.Errorf("scan: %+v", got)
	}
}

// TestLeftOut_Secrets: a list is sent as a whole, so what is filled into it is
// sent. A secret that a change had set goes by its name, one that the provider made
// can't go, and nothing has a fingerprint or a value in it.
func TestLeftOut_Secrets(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	t.Setenv("FAKEPROVIDER_MAKES_KEY", "1")
	config := obj{"name": "b", "named": []any{obj{"name": "x", "key": ref("db_password")}, obj{"name": "y"}}}
	c.create(t, config)
	c.settled(t, config)
	config["named"] = []any{obj{"name": "new"}, obj{"name": "y", "note": "too"}, obj{"name": "x"}}
	p, mod := c.modify(t, config)
	if got := jsonOf(t, mod.After["named"]); !strings.Contains(got, `"key":{"$secret":{"name":"db_password"}}`) || strings.Contains(got, "$redacted") {
		t.Errorf("after: %s", got)
	}
	saysAll(t, "the page", p.Render, []string{"named.1.key = <sensitive, not shown>\n", core.WhyLeftOutKept + ":\n      named.2.key\n"})
	c.applied(t, p)
	sent := c.sent(t)
	if at(t, sent, "named.2.key") != jsonOf(t, pwValue) || at(t, sent, "named.1.key") != "null" || at(t, sent, "named.0.key") != "null" {
		t.Errorf("the provider was sent %s", at(t, sent, "named"))
	}
	if strings.Contains(jsonOf(t, sent), "redacted") {
		t.Errorf("a fingerprint was sent: %s", jsonOf(t, sent))
	}
	c.settled(t, config)
	if all := everyFile(t, c.root); strings.Contains(all, pwValue) || strings.Contains(all, "Made-up-key") {
		t.Error("the stack's directory has a value")
	}

	// What was set in the resource stays there too, and is taken out by its name.
	config["named"] = []any{obj{"name": "x", "key": nil}}
	p, _ = c.modify(t, config)
	saysAll(t, "the page", p.Render, []string{"named.0 = the whole element with name \"new\"", "named.2.key = <sensitive, not shown>"})
}

// TestLeftOut_Undo: undo puts back what a person changed in an object, takes out
// what they added, and leaves what the provider alone decides.
func TestLeftOut_Undo(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	config := mixedConfig(nil)
	c.create(t, config)
	c.setHeld(t, "options.size", 9)
	c.setHeld(t, "options.arn", "another")
	c.setHeld(t, "options.on", true)
	c.setHeld(t, "named.0.note", "theirs")
	c.setHeld(t, "keys.theirs", "1")
	var p planJSON
	callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "undo"), &p)
	changes(t, c.planned(t, p), map[string]string{"options.size": "7", "options.on": "null", "keys.theirs": "", "named": string(c.planned(t, p).After["named"])})
	c.applied(t, p)
	c.sentNull(t, "options.on")
	if got := at(t, c.sent(t), "options.size") + at(t, c.sent(t), "named.0.note") + at(t, c.sent(t), "named.0.made") + at(t, c.sent(t), "keys"); got != `7"nx""own"{"mine":"1","too":"2"}` {
		t.Errorf("the provider was sent %s", got)
	}
	if got := c.scanB(t); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
}

// TestLeftOut_Restore: a restore puts back what a change has set since, in an
// object and in a list too, and leaves what the provider decided.
func TestLeftOut_Restore(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	first := obj{"name": "b", "options": obj{"note": "on"}, "keys": obj{"mine": "1"}, "named": []any{obj{"name": "x"}, obj{"name": "y", "note": "ny"}}}
	then := c.create(t, first)
	was := c.held(t)
	second := obj{"name": "b", "note": "too", "options": obj{"note": nil, "size": 8, "token": "t"}, "keys": obj{"other": "1"}, "named": []any{obj{"name": "y", "note": "other"}, obj{"name": "x"}}}
	p, _ := c.modify(t, second)
	c.applied(t, p)
	p = c.restored(t, then)
	mod := c.recorded(t, p)
	if _, sent := mod.After["options.arn"]; sent {
		t.Errorf("it sends what only the provider sets: %s", jsonOf(t, mod))
	}
	removals(t, p, "note", "options.token", "keys.other")
	is := c.held(t)
	if jsonOf(t, was) != jsonOf(t, is) {
		t.Errorf("it was\n%s\nand is\n%s\n%s", jsonOf(t, was), jsonOf(t, is), p.Render)
	}
	if got := c.scanB(t); got.Status != scanClean {
		t.Errorf("scan: %+v", got)
	}
	// It is as it was, so nothing is left to restore.
	var out struct {
		NothingToPlan bool `json:"nothing_to_plan"`
	}
	if callToolJSON(t, c.session, "plan", restoreArgs(then), &out); !out.NothingToPlan {
		t.Error("there is something to restore after a restore")
	}
}

// recorded is what p, which was applied, changed.
func (c cloud) recorded(t *testing.T, p planJSON) core.Modification {
	t.Helper()
	got, err := core.Open(c.root).Read(p.ProposalHash)
	if err != nil {
		t.Fatal(err)
	}
	return got.Delta.Modifies[0]
}

// TestLeftOut_ZeroThatAChangeSet: false that a change had set can be taken out too,
// in an element of a list as well. That a provider means the same by false and by
// nothing is not for ubx to say.
func TestLeftOut_ZeroThatAChangeSet(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, obj{"name": "b", "options": obj{"on": false}, "named": []any{obj{"name": "x", "on": false}, obj{"name": "y"}}})
	p, mod := c.modify(t, obj{"name": "b", "options": obj{"on": nil}, "named": []any{obj{"name": "x", "on": nil}, obj{"name": "y"}}})
	if len(mod.Before) != 2 {
		t.Errorf("it changes %s", jsonOf(t, mod))
	}
	removals(t, p, "options.on")
	saysAll(t, "the page", p.Render, []string{"named.0.on = false"})
}

// TestLeftOut_SetWithASecret: the order of a set says nothing, for a list with a
// secret in it too.
func TestLeftOut_SetWithASecret(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	c.create(t, obj{"name": "b", "bag": []any{obj{"text": "m"}, obj{"text": "q", "token": ref("other")}}})
	config := obj{"name": "b", "bag": []any{obj{"text": "a", "token": ref("db_password")}, obj{"text": "q", "token": ref("other")}, obj{"text": "m"}}}
	p, _ := c.modify(t, config)
	c.applied(t, p)
	c.settled(t, config)
}

// TestLeftOut_Adopted: no change has set anything of a resource that was there
// before. What only an author can set still goes if it is left out, and what the
// provider can decide stays.
func TestLeftOut_Adopted(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	writeFile(t, c.file(), `{"id":"mixed-b","name":"b","note":"n","zone":"z9","options":{"note":"on","size":7,"arn":"arn-b"},"keys":{"k":"1"},"labels":{"l":"1","m":"2"},"named":[{"name":"x","note":"nx","made":"m0"}]}`)
	adopt(t, c.root, core.Address{Stack: "payments", Type: c.typ, Name: "b"}, jsonOf(t, c.held(t)), `{"name":"b"}`)
	config := obj{"name": "b", "zone": "z8", "options": obj{"note": "on"}, "keys": obj{}, "labels": obj{"l": "1"}, "named": []any{obj{"name": "x"}}}
	p, mod := c.modify(t, config)
	changes(t, mod, map[string]string{"zone": `"z8"`, "note": "", "labels.m": "", "named": string(mod.After["named"])})
	saysAll(t, "the page", p.Render, []string{`named.0.note = "nx"`, core.WhyLeftOutKey + ":\n      keys.k\n"})
	if strings.Contains(p.Next, "leaves them out") || strings.Contains(p.Render, "named.0.made") {
		t.Errorf("next: %s\n%s", p.Next, p.Render)
	}
	c.applied(t, p)
	c.settled(t, config)
}

// TestLeftOut_ApplyWithoutAnAnswer: an apply whose answer got lost is settled by a
// read, for a value that was taken out as well.
func TestLeftOut_ApplyWithoutAnAnswer(t *testing.T) {
	c := cloudStack(t, "fake_mixed")
	config := mixedConfig(nil)
	c.create(t, config)
	config["options"].(obj)["token"], config["note"] = nil, nil
	p, _ := c.modify(t, config)
	c.approveAll(t, p)
	t.Setenv("FAKEPROVIDER_APPLY_MODE", "apply-then-fail")
	out := c.apply(t, p.ProposalHash)
	if out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	c.settled(t, config)
}

// TestLeftOut_OnlyTheTop: null for one attribute at the top, and nothing else in the
// change, arrives as null in each way to a change. Unknown means that the provider
// is to decide, and one of ubx's own keeps what it has then, and refuses a change
// that has nothing else in it.
func TestLeftOut_OnlyTheTop(t *testing.T) {
	taken := func(t *testing.T) cloud {
		c := cloudStack(t, "fake_mixed")
		c.create(t, obj{"name": "b", "zone": "z9"})
		return c
	}
	onlyZone := func(t *testing.T, c cloud, mod core.Modification) {
		t.Helper()
		changes(t, mod, map[string]string{"zone": ""})
		c.sentNull(t, "zone")
		if got := at(t, c.held(t), "zone"); got != `"z1"` {
			t.Errorf("the provider has %s", got)
		}
	}
	t.Run("plan", func(t *testing.T) {
		c := taken(t)
		p, mod := c.modify(t, obj{"name": "b", "zone": nil})
		c.applied(t, p)
		onlyZone(t, c, mod)
	})
	t.Run("the second attempt of an apply", func(t *testing.T) {
		c := taken(t)
		p, mod := c.modify(t, obj{"name": "b", "zone": nil})
		c.approveAll(t, p)
		t.Setenv("FAKEPROVIDER_APPLY_MODE", "fail")
		if out := c.apply(t, p.ProposalHash); out.Outcome == outcomeApplied {
			t.Fatalf("%+v", out)
		}
		c.sentNull(t, "zone")
		t.Setenv("FAKEPROVIDER_APPLY_MODE", "")
		if out := c.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
			t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
		}
		onlyZone(t, c, mod)
	})
	t.Run("restore", func(t *testing.T) {
		c := cloudStack(t, "fake_mixed")
		without := c.create(t, obj{"name": "b"}) // the provider has no value of its own for named
		p, _ := c.modify(t, obj{"name": "b", "named": []any{obj{"name": "x"}}})
		c.applied(t, p)
		c.restored(t, without)
		c.sentNull(t, "named")
	})
	t.Run("undo", func(t *testing.T) {
		c := cloudStack(t, "fake_mixed")
		c.create(t, obj{"name": "b"})
		c.setHeld(t, "named", []any{obj{"name": "x"}})
		var p planJSON
		callToolJSON(t, c.session, "plan", reconcileArgs(c.addr, "undo"), &p)
		c.applied(t, p)
		c.sentNull(t, "named")
		if got := at(t, c.held(t), "named"); got != "null" {
			t.Errorf("the provider has %s", got)
		}
	})
}
