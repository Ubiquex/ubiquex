package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// ownCloudStack is cloudStack with the fake as one of ubx's own programs, acquired
// as a real one is. identity is the snapshot's identity.json, "" for none.
func ownCloudStack(t *testing.T, typ, identity string) cloud {
	t.Helper()
	noCloudCredentials(t)
	schemas, programs, root := t.TempDir(), t.TempDir(), t.TempDir()
	ownIdentity(t, schemas, identity)
	at := filepath.Join(programs, pinnedProgram, runtime.GOOS+"_"+runtime.GOARCH, "ubx-provider-dynamic")
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fakeProviderBinary, at); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UBX_SCHEMA_MIRROR", schemas)
	t.Setenv("UBX_DYNAMIC_PROVIDER_MIRROR", programs)
	t.Setenv("UBX_PROVIDER_DYNAMIC_EXACT", "1")
	t.Setenv("UBX_PROVIDER_DYNAMIC_REPO", "")
	t.Setenv("FAKEPROVIDER_MODE", "cloud-v6")
	t.Setenv("FAKEPROVIDER_STATE_DIR", t.TempDir())
	t.Setenv(pwVar, pwValue)
	t.Setenv(otherVar, otherValue)
	withSettings(t, root, "payments", secrets("db_password", "other"),
		with(core.SettingsProvider{Kind: core.ProviderUbx, Name: "cloud", Source: "ubiquex/cloud", Version: "1.4.0", Needs: fakeNeeds()}))
	return cloud{newChangeHarnessFor(t, root, "payments."+typ+".b"), typ}
}

// ownIdentity makes identity the identity.json of the snapshot in the mirror schemas.
func ownIdentity(t *testing.T, schemas, identity string) {
	t.Helper()
	at := filepath.Join(schemas, "ubiquex", "cloud", "1.4.0")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(at, "manifest.json"), fakeManifest("cloud", "1.4.0", pinnedProgram))
	if identity != "" {
		writeFile(t, filepath.Join(at, "identity.json"), identity)
	}
}

// TestNothingSent: one of ubx's own providers says of a refusal that nothing was
// sent (UBI-406). A create is then failed and can be planned again without a look
// at the provider. Without the mark, and from any other program, it may exist.
func TestNothingSent(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		own, sent  bool
	}{
		{"own, with the mark", "fail-marked", true, false},
		{"own, without it", "fail", true, true},
		{"another program, with the mark", "fail-marked", false, true},
		{"another program, without it", "fail", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c cloud
			if tc.own {
				c = ownCloudStack(t, "fake_mixed", "")
			} else {
				c = cloudStack(t, "fake_mixed")
			}
			t.Setenv("FAKEPROVIDER_APPLY_MODE", tc.mode)
			create := c.args("create", obj{"name": "b"})
			out := c.apply(t, c.planApproved(t, create))
			state, _ := entryOf(t, out, c.addr).LastState()
			if want := map[bool]core.ResourceState{false: core.ResourceFailed, true: core.ResourceUnknownPostTimeout}[tc.sent]; state != want {
				t.Errorf("the entry is %s, not %s", state, want)
			}
			if got := strings.Contains(out.Note, "may exist"); got != tc.sent {
				t.Errorf("the note says that it may exist: %v\n%s", got, out.Note)
			}
			if !strings.Contains(jsonOf(t, out), "the request was refused") {
				t.Errorf("it doesn't say what the provider said: %s", jsonOf(t, out))
			}
			p := c.plan(t, create)
			if got := strings.Contains(p.Render, "The resource may be there already"); got != tc.sent {
				t.Errorf("the next plan wants a look: %v\n%s\n%s", got, p.Next, p.Render)
			}
			t.Setenv("FAKEPROVIDER_APPLY_MODE", "")
			c.applied(t, p)
		})
	}
}

// TestNothingSent_AModifyAndADestroy: these too are failed, and nothing is said of
// a change that may have been made.
func TestNothingSent_AModifyAndADestroy(t *testing.T) {
	c := ownCloudStack(t, "fake_mixed", "")
	c.create(t, obj{"name": "b", "note": "one"})
	for _, op := range []string{"modify", "destroy"} {
		args := c.args(op, obj{"name": "b", "note": "two"})
		if op == "destroy" {
			args = obj{"intent": obj{"summary": "destroy b"}, "destroys": []any{c.addr}}
		}
		t.Setenv("FAKEPROVIDER_APPLY_MODE", "fail-marked")
		out := c.apply(t, c.planApproved(t, args))
		if state, _ := entryOf(t, out, c.addr).LastState(); state != core.ResourceFailed {
			t.Errorf("a %s is %s: %s", op, state, jsonOf(t, out))
		}
	}
}

const (
	byPath  = `{"fake_deployment":["metadata.name","metadata.namespace"]}`
	byWhole = `{"fake_deployment":["metadata"]}`
	inPaths = `{"metadata":{"name":"b","namespace":"default"}}`
)

func deployment(name string, replicas int) obj {
	return obj{"metadata": obj{"name": name}, "spec": obj{"replicas": replicas, "selector": obj{"matchLabels": obj{"app": name}},
		"template": obj{"metadata": obj{"labels": obj{"app": name}}, "spec": obj{"containers": []any{obj{"name": "web", "image": "web:1"}}}}}}
}

func (c cloud) lookup(t *testing.T, addr string) string {
	t.Helper()
	a, ok := core.ParseAddress(addr)
	lookup, has, err := core.Open(c.root).LastLookup(a)
	if err != nil || !ok || !has {
		t.Fatalf("no lookup of %s: %v", addr, err)
	}
	var out bytes.Buffer
	if err := json.Compact(&out, lookup); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// readBy fails unless the last read was sent want and nothing else.
func (c cloud) readBy(t *testing.T, want string) {
	t.Helper()
	reads := linesOf(t, "read.jsonl")
	if len(reads) == 0 || reads[len(reads)-1] != want {
		t.Errorf("the reads were sent %v, and the last one has to be %s", reads, want)
	}
}

func (c cloud) destroyed(t *testing.T) {
	t.Helper()
	c.applied(t, c.plan(t, obj{"intent": obj{"summary": "destroy it"}, "destroys": []any{c.addr}}))
	if _, err := os.Stat(c.file()); !os.IsNotExist(err) {
		t.Errorf("it is still there: %v", err)
	}
}

// TestIdentityPath: identity.json can name metadata.name, and the lookup is then an
// object with only that (UBI-406). It is recorded, read by, scanned and destroyed.
func TestIdentityPath(t *testing.T) {
	c := ownCloudStack(t, "fake_deployment", byPath)
	c.create(t, deployment("b", 1))
	if got := c.lookup(t, c.addr); got != inPaths {
		t.Errorf("the lookup is %s", got)
	}
	if got := c.scanB(t); got.Status != scanClean {
		t.Errorf("a scan says %+v", got)
	}
	// The rest of metadata is sent too, as it is recorded: a provider can rely on it.
	reads := linesOf(t, "read.jsonl")
	if got := reads[len(reads)-1]; !strings.Contains(got, `"uid":"uid-b"`) || !strings.Contains(got, `"resourceVersion":"1001"`) {
		t.Errorf("the read was sent %s", got)
	}
	p, _ := c.modify(t, deployment("b", 2))
	c.applied(t, p)
	if got := c.lookup(t, c.addr); got != inPaths {
		t.Errorf("the lookup after a modify is %s", got)
	}

	// One that is at the provider already. The hint has the form that --lookup takes.
	raw, err := os.ReadFile(c.file())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, strings.TrimSuffix(c.file(), "b.json")+"c.json", strings.ReplaceAll(string(raw), `"name":"b"`, `"name":"c"`))
	scan := func(lookup string) (string, error) {
		return runUbx(t, nil, "scan", "--type", c.typ, "--name", "c", "--lookup", lookup, "--ledger", c.root, "--no-attribution")
	}
	out, err := scan(`{"metadata":{"name":"nobody"}}`)
	if said := out + errText(err); !strings.Contains(said, `"metadata.name" and "metadata.namespace"`) ||
		!strings.Contains(said, `--lookup '{"metadata":{"name":"<name>","namespace":"<namespace>"}}'`) {
		t.Errorf("the hint: %s", said)
	}
	if out, err := scan(`{"metadata":{"name":"c"}}`); err != nil && exitCode(err) != 1 {
		t.Errorf("%v\n%s", err, out)
	}
	c.readBy(t, `{"metadata":{"name":"c"}}`)

	c.destroyed(t)
}

// TestIdentityPath_AnOldLookup: one that was recorded with the whole object still
// finds it, and the next change records the paths.
func TestIdentityPath_AnOldLookup(t *testing.T) {
	c := ownCloudStack(t, "fake_deployment", byWhole)
	c.create(t, deployment("b", 1))
	old := c.lookup(t, c.addr)
	if !strings.Contains(old, `"uid"`) {
		t.Fatalf("the lookup is %s", old)
	}
	ownIdentity(t, os.Getenv("UBX_SCHEMA_MIRROR"), byPath)
	if got := c.scanB(t); got.Status != scanClean {
		t.Errorf("a scan says %+v", got)
	}
	if got := c.lookup(t, c.addr); got != old {
		t.Errorf("a scan changed the lookup to %s", got)
	}
	p, _ := c.modify(t, deployment("b", 2))
	c.applied(t, p)
	if got := c.lookup(t, c.addr); got != inPaths {
		t.Errorf("the lookup after a modify is %s", got)
	}
	ownIdentity(t, os.Getenv("UBX_SCHEMA_MIRROR"), byWhole)
	p, _ = c.modify(t, deployment("b", 3))
	c.applied(t, p)
	ownIdentity(t, os.Getenv("UBX_SCHEMA_MIRROR"), byPath)
	c.destroyed(t)
}

// TestOwnScan_NothingThere: one of ubx's own providers says what identifies a
// resource. So a lookup that has all of that and finds nothing means that nothing
// is there, and one that lacks some of it is answered with what it takes.
func TestOwnScan_NothingThere(t *testing.T) {
	c := ownCloudStack(t, "fake_deployment", byPath)
	c.create(t, deployment("b", 1))
	look := func(lookup string) scanServedResource {
		out, _ := scanCall(t, c.session, map[string]any{"type": "fake_deployment", "name": "x", "lookup": lookup})
		return out.Resources[0]
	}
	if got := look(`{"metadata":{"name":"nobody","namespace":"default"}}`); got.Status != scanNotFound || !strings.Contains(got.Reason, "has everything that identifies a fake_deployment") || strings.Contains(got.Reason, "--lookup") {
		t.Errorf("nothing there: %+v", got)
	}
	for _, lookup := range []string{`{"metadata":{"name":"nobody"}}`, `{"metadata":{"name":"nobody","namespace":""}}`} {
		if got := look(lookup); got.Status != scanUnreadable || !strings.Contains(got.Reason, `"metadata.name" and "metadata.namespace"`) {
			t.Errorf("%s: %+v", lookup, got)
		}
	}
	if got := look(inPaths); got.Status != scanUnmanaged {
		t.Errorf("what is there: %+v", got)
	}
}

// TestOwnScan_OptionalIdentity: a lookup doesn't have to have what a resource can be
// without, like the condition of a right at Google (UBI-429).
func TestOwnScan_OptionalIdentity(t *testing.T) {
	c := ownCloudStack(t, "fake_service", `{"fake_service":["metadata.name","metadata.namespace","spec.externalName"]}`)
	look := func(lookup string) scanServedResource {
		out, _ := scanCall(t, c.session, map[string]any{"type": "fake_service", "name": "x", "lookup": lookup})
		return out.Resources[0]
	}
	const with = `One that has "spec.externalName" is only found if the lookup has that too`
	if got := look(`{"metadata":{"name":"nobody","namespace":"default"}}`); got.Status != scanNotFound || !strings.HasSuffix(got.Reason, "account. "+with) {
		t.Errorf("without it: %+v", got)
	}
	if got := look(`{"metadata":{"name":"nobody","namespace":"default"},"spec":{"externalName":"x"}}`); got.Status != scanNotFound || strings.Contains(got.Reason, with) {
		t.Errorf("with it: %+v", got)
	}
	got := look(`{"metadata":{"name":"nobody"}}`)
	saysAll(t, "without the namespace", got.Reason, []string{
		`"metadata.name" and "metadata.namespace", and by "spec.externalName" if it has one`, `--lookup '{"metadata":{"name":"<name>","namespace":"<namespace>"}}'`,
	})
}

// TestOwnScan_WrongLookup: a lookup with a wrong key, or without one that the type
// needs, is answered with the keys and with a lookup that has them. For one of
// Terraform's nothing is known.
func TestOwnScan_WrongLookup(t *testing.T) {
	const form = `--lookup '{"metadata":{"name":"<name>","namespace":"<namespace>"}}'`
	c := ownCloudStack(t, "fake_deployment", byPath)
	c.create(t, deployment("b", 1))
	look := func(c cloud, lookup string) string {
		out, _ := scanCall(t, c.session, map[string]any{"type": "fake_deployment", "name": "x", "lookup": lookup})
		if got := out.Resources[0]; got.Status != scanUnreadable {
			t.Errorf("%s: %+v", lookup, got)
		}
		return out.Resources[0].Reason
	}
	lookups := []string{`{"name":"b"}`, `{"metadata":"b"}`, `{"metadata":{"nam":"b"}}`, `{"metadata":{"name":"b"},"name":"b"}`, `{"metadata":{"name":"b","namespace":"default"},"name":"b"}`}
	for _, lookup := range lookups {
		saysAll(t, lookup, look(c, lookup), []string{`fake_deployment is identified by "metadata.name" and "metadata.namespace"`, form})
	}

	terraform := cloudStack(t, "fake_deployment")
	for _, lookup := range lookups {
		if got := look(terraform, lookup); strings.Contains(got, "identified by") || strings.Contains(got, core.ErrUnknownLookupKey.Error()) {
			t.Errorf("one of Terraform's with %s: %s", lookup, got)
		}
	}
}

// TestPlanToFind: what a resource is found by if its state can't be recorded.
func TestPlanToFind(t *testing.T) {
	planned := json.RawMessage(`{"name":"b","n":1.5,"list":["x"],"metadata":{"name":"b","labels":{"a":"b"},"token":{"$secret":"pw"}}}`)
	for want, names := range map[string][]string{
		`"b"`:          {"name", "name"},
		`1.5`:          {"n", "n"},
		`{"name":"b"}`: {"metadata", "metadata.name", "metadata.gone", "metadata.token", "metadata.labels", "metadata"},
	} {
		if got := string(planToFind(planned, names[0], names[1:])); got != want {
			t.Errorf("%v: %s, not %s", names, got, want)
		}
	}
	if got := planToFind(json.RawMessage("null"), "metadata", []string{"metadata.name"}); got != nil {
		t.Errorf("a destroy: %s", got)
	}
	for _, name := range []string{"metadata", "list", "metadata.token"} {
		top, _, _ := strings.Cut(name, ".")
		if got := planToFind(planned, top, []string{name}); got != nil {
			t.Errorf("%s: %s", name, got)
		}
	}
}
