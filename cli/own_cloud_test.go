package cli

import (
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
		with(core.SettingsProvider{Kind: core.ProviderUbx, Name: "cloud", Source: "ubiquex/cloud", Version: "1.4.0"}))
	return cloud{newChangeHarnessFor(t, root, "payments."+typ+".b"), typ}
}

// ownIdentity makes identity the identity.json of the snapshot in the mirror schemas.
func ownIdentity(t *testing.T, schemas, identity string) {
	t.Helper()
	at := filepath.Join(schemas, "ubiquex", "cloud", "1.4.0")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(at, "manifest.json"), `{"provider":"cloud","version":"1.4.0","schema_format":3,"generated_by_binary_version":"`+pinnedProgram+`"}`)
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
