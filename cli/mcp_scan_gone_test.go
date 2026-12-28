package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-335: scan on a resource that was destroyed, and after the stack's
// config moved to another version of a provider.

// TestMCPScan_DestroyedResource: by address, a destroyed resource is read
// with the last lookup and the provider the ledger recorded. The stack
// scan leaves it out, and one created again is live.
func TestMCPScan_DestroyedResource(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}, "two": {"fake_widget"}}, live: func(_ context.Context, lookup string) (string, error) {
		switch {
		case strings.Contains(lookup, "gone"):
			return "", nil
		case strings.Contains(lookup, "denied"):
			return "", errors.New("access denied")
		}
		return `{"id":"there","note":"n","secret":"hunter2"}`, nil
	}}
	root, session := serveLive(t, l)
	for _, name := range []string{"gone", "there", "denied", "back"} {
		addr, lookup := paymentsAddr("fake_widget", name), `{"id":"before-`+name+`"}`
		adopt(t, root, addr, `{"id":"`+name+`"}`, lookup)
		shipDestroyWith(t, core.Open(root), addr, json.RawMessage(`{"id":"`+name+`"}`), &core.ProviderRef{Source: "two"}, json.RawMessage(lookup))
	}
	createdBy(t, root, "back", "two", "")
	before := snapshot(t, root)

	for _, c := range []struct{ name, status, reason, read string }{
		{"gone", scanNotFound, "the resource no longer exists, or that lookup no longer finds it", `two fake_widget {"id":"before-gone"}`},
		{"there", scanUnmanaged, "", `two fake_widget {"id":"before-there"}`},
		{"denied", scanUnreadable, "access denied", `two fake_widget {"id":"before-denied"}`},
	} {
		l.take()
		out, text := scanCall(t, session, map[string]any{"address": "payments.fake_widget." + c.name})
		if len(out.Resources) != 1 || out.Resources[0].Status != c.status || !strings.Contains(out.Resources[0].Reason, c.reason) || out.Summary.Total != 1 {
			t.Errorf("%s: %s", c.name, text)
			continue
		}
		if reads := l.take(); reads != c.read {
			t.Errorf("%s: read by %q, want %q", c.name, reads, c.read)
		}
		r := out.Resources[0]
		if (r.State != nil) != (c.status == scanUnmanaged) || r.Diff != nil || r.Attribution != nil {
			t.Errorf("%s: %+v", c.name, r)
		}
		if strings.Contains(text, "hunter2") {
			t.Errorf("%s returns a sensitive value: %s", c.name, text)
		}
	}

	l.take()
	out, text := scanCall(t, session, nil)
	if statuses(out) != "payments.fake_widget.back drifted" {
		t.Errorf("the stack: %s", text)
	}
	if got := changed(before, snapshot(t, root)); strings.Join(got, ",") != ".gitignore,"+filepath.Join(".ubx", "salt") {
		t.Errorf("scan changed %v", got)
	}
}

// TestMCPScan_DestroyedButManagedUnderAnotherAddress: a is destroyed, and
// b is recorded with the same lookup. scan on a finds b's resource, and
// says whose it is (UBI-336).
func TestMCPScan_DestroyedButManagedUnderAnotherAddress(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget", "fake_other"}}, live: func(_ context.Context, lookup string) (string, error) {
		if strings.Contains(lookup, "gone") {
			return "", nil
		}
		return `{"id":"there"}`, nil
	}}
	root, session := serveLive(t, l)
	record := func(name, lookup string) { adopt(t, root, paymentsAddr("fake_widget", name), `{"id":"there"}`, lookup) }
	destroy := func(name, lookup string) {
		record(name, lookup)
		shipDestroyWith(t, core.Open(root), paymentsAddr("fake_widget", name), json.RawMessage(`{"id":"there"}`), &core.ProviderRef{Source: "one"}, json.RawMessage(lookup))
	}
	scan := func(name string) (scanServedResource, string) {
		t.Helper()
		out, text := scanCall(t, session, map[string]any{"address": "payments.fake_widget." + name})
		if len(out.Resources) != 1 {
			t.Fatalf("scan %s: %s", name, text)
		}
		return out.Resources[0], text
	}

	destroy("a", `{"id":"there","n":9007199254740993}`)
	// Not the same resource: another number, another type, one destroyed.
	record("near", `{"id":"there","n":9007199254740992}`)
	adopt(t, root, paymentsAddr("fake_other", "b"), `{"id":"there"}`, `{"id":"there","n":9007199254740993}`)
	destroy("also", `{"id":"there","n":9007199254740993}`)
	if r, text := scan("a"); r.Status != scanUnmanaged || r.ManagedAs != nil || strings.Contains(text, "managed_as") {
		t.Errorf("before anything else manages it: %s", text)
	}

	record("b", `{"n":9007199254740993,"id":"there"}`)
	r, text := scan("a")
	if r.Status != scanUnmanaged || r.State == nil || strings.Join(r.ManagedAs, " ") != "payments.fake_widget.b" {
		t.Errorf("recorded again as b: %s", text)
	}
	record("c", `{"id":"there","n":9007199254740993}`)
	if r, text := scan("a"); strings.Join(r.ManagedAs, " ") != "payments.fake_widget.b payments.fake_widget.c" {
		t.Errorf("recorded twice: %s", text)
	}

	// Nothing is found, so there is nothing to say whose it is. A live
	// resource never carries it.
	destroy("vanished", `{"id":"gone"}`)
	record("heir", `{"id":"gone"}`)
	if r, text := scan("vanished"); r.Status != scanNotFound || r.ManagedAs != nil {
		t.Errorf("nothing there: %s", text)
	}
	if r, text := scan("b"); r.Status != scanClean || r.ManagedAs != nil {
		t.Errorf("a live one: %s", text)
	}
}

// TestMCPScan_DestroyedButManagedByAnotherStack: billing, also served,
// holds what payments destroyed. scan on payments does not say so.
func TestMCPScan_DestroyedButManagedByAnotherStack(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}}, live: func(context.Context, string) (string, error) { return `{"id":"there"}`, nil }}
	payments, _ := serveLive(t, l)
	billing := t.TempDir()
	writeConfig(t, billing, "stack = \"billing\"\n\n[providers.one]\nsource = \"ubiquex/one\"\n")
	a, lookup := paymentsAddr("fake_widget", "a"), `{"id":"there"}`
	adopt(t, payments, a, `{"id":"there"}`, lookup)
	shipDestroyWith(t, core.Open(payments), a, json.RawMessage(`{"id":"there"}`), &core.ProviderRef{Source: "one"}, json.RawMessage(lookup))
	adopt(t, billing, core.Address{Stack: "billing", Type: "fake_widget", Name: "b"}, `{"id":"there"}`, lookup)

	out, text := scanCall(t, connectMCPTestClientServing(t, payments, billing), map[string]any{"address": a.String()})
	if len(out.Resources) != 1 || out.Resources[0].Status != scanUnmanaged || strings.Contains(text, "billing") || strings.Contains(text, "managed_as") {
		t.Errorf("scan: %s", text)
	}
}

// TestMCPScan_LookupOfWhatTheStackManages: a lookup from the call, under a
// name the ledger does not know, that finds what the stack already manages
// says at which addresses (UBI-340).
func TestMCPScan_LookupOfWhatTheStackManages(t *testing.T) {
	found := `{"id":"there"}`
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget", "fake_other"}}, live: func(context.Context, string) (string, error) { return found, nil }}
	root, _ := serveLive(t, l)
	billing := t.TempDir()
	writeConfig(t, billing, "stack = \"billing\"\n\n[providers.one]\nsource = \"ubiquex/one\"\n")
	session := connectMCPTestClientServing(t, root, billing)
	const lookup = `{"id":"there","n":9007199254740993}`
	scan := func(lookup string) (scanServedResource, string) {
		t.Helper()
		out, text := scanCall(t, session, map[string]any{"type": "fake_widget", "name": "found", "lookup": lookup})
		if len(out.Resources) != 1 {
			t.Fatalf("scan: %s", text)
		}
		return out.Resources[0], text
	}

	// Not the same resource by the ledger: another number, another type,
	// one destroyed, one of another stack's.
	adopt(t, root, paymentsAddr("fake_widget", "near"), found, `{"id":"there","n":9007199254740992}`)
	adopt(t, root, paymentsAddr("fake_other", "other"), found, lookup)
	adopt(t, root, paymentsAddr("fake_widget", "gone"), found, lookup)
	shipDestroyWith(t, core.Open(root), paymentsAddr("fake_widget", "gone"), json.RawMessage(found), &core.ProviderRef{Source: "one"}, json.RawMessage(lookup))
	adopt(t, billing, core.Address{Stack: "billing", Type: "fake_widget", Name: "theirs"}, found, lookup)
	if r, text := scan(lookup); r.Status != scanUnmanaged || r.State == nil || strings.Contains(text, "managed_as") || strings.Contains(text, "billing") {
		t.Errorf("before the stack manages it: %s", text)
	}

	adopt(t, root, paymentsAddr("fake_widget", "b"), found, lookup)
	adopt(t, root, paymentsAddr("fake_widget", "c"), found, lookup)
	for _, same := range []string{lookup, `{ "n":9007199254740993, "id":"there" }`} {
		if r, text := scan(same); r.Status != scanUnmanaged || r.State == nil || strings.Join(r.ManagedAs, " ") != "payments.fake_widget.b payments.fake_widget.c" {
			t.Errorf("%s: %s", same, text)
		}
	}
	if r, text := scan(`{"id":"there"}`); r.Status != scanUnmanaged || r.ManagedAs != nil {
		t.Errorf("a lookup with other attributes: %s", text)
	}

	found = ""
	if r, text := scan(lookup); r.Status != scanUnreadable || r.ManagedAs != nil {
		t.Errorf("nothing there: %s", text)
	}
}

// mirrorWidgets puts acme/widgets 1.0.0 and 2.0.0 in a provider mirror.
// Both are the fake provider; each launch is appended to the log, and with
// V2_TAG set, 2.0.0 reports a tag 1.0.0 does not.
func mirrorWidgets(t *testing.T) (launches func() string) {
	t.Helper()
	noCloudCredentials(t)
	mirror, log := t.TempDir(), filepath.Join(t.TempDir(), "launches")
	for _, version := range []string{"1.0.0", "2.0.0"} {
		dir := filepath.Join(mirror, "acme", "widgets", version, runtime.GOOS+"_"+runtime.GOARCH)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho " + version + " >> '" + log + "'\n"
		if version == "2.0.0" {
			script += "[ -n \"$V2_TAG\" ] && export FAKEPROVIDER_EXTRA_TAG=\"$V2_TAG\"\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "provider"), []byte(script+"exec '"+fakeProviderBinary+"' \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("UBX_PROVIDER_MIRROR", mirror)
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	ensureFakeProviderStateDir(t)
	return func() string {
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		os.Remove(log)
		return strings.Join(strings.Fields(string(b)), " ")
	}
}

// TestMCPScan_ReadsThroughThePinnedVersion: the stack made its resources
// with acme/widgets 1.0.0 and now pins 2.0.0, in a table or in [provider].
// scan reads them through 2.0.0 and says so.
func TestMCPScan_ReadsThroughThePinnedVersion(t *testing.T) {
	for name, config := range map[string]string{
		"table":  "[thirdparty_providers]\n\"acme/widgets\" = \"VERSION\"\n",
		"single": "[provider]\nsource = \"acme/widgets\"\nversion = \"VERSION\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			launches := mirrorWidgets(t)
			root := t.TempDir()
			pin := func(version string) {
				writeConfig(t, root, "stack = \"payments\"\n\n"+strings.ReplaceAll(config, "VERSION", version))
			}
			pin("1.0.0")
			ship := func(verb string, args ...string) {
				t.Helper()
				out, err := runUbx(t, nil, append([]string{verb}, append(args, "--ledger-dir", root)...)...)
				if err != nil {
					t.Fatalf("%s: %v\n%s", verb, err, out)
				}
				if out, err = runUbx(t, nil, "ship", mustExtractPlanHash(t, root, out), "--ledger-dir", root, "--yes", "--confirm-destroys"); err != nil {
					t.Fatalf("ship: %v\n%s", err, out)
				}
			}
			withConfigSearchDir(t, root)
			for _, widget := range []string{"made", "old"} {
				intent := filepath.Join(t.TempDir(), "intent.json")
				writeFile(t, intent, `{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": {"summary": "make it"},
  "resources": [{"type": "fake_widget", "name": "`+widget+`", "op": "create", "config": {"name": "`+widget+`-widget", "tags": {"env": "prod"}}}], "destroys": []}`)
				ship("plan", intent)
			}
			remove := filepath.Join(t.TempDir(), "remove.json")
			writeFile(t, remove, `{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": {"summary": "remove it"}, "destroys": ["payments.fake_widget.old"]}`)
			ship("plan", remove)

			scan := func(address string) (scanServedResource, string) {
				t.Helper()
				launches()
				out, text := scanCall(t, connectMCPTestClientServing(t, root), map[string]any{"address": address})
				return out.Resources[0], text
			}
			const made, old = "payments.fake_widget.made", "payments.fake_widget.old"
			r, text := scan(made)
			if r.Status != scanClean || launches() != "1.0.0" || strings.Contains(text, "_version") {
				t.Errorf("before the bump: %s", text)
			}

			pin("2.0.0")
			r, text = scan(made)
			if used := launches(); r.Status != scanClean || used != "2.0.0" || r.RecordedVersion != "1.0.0" || r.ReadVersion != "2.0.0" {
				t.Errorf("after the bump, read by %q: %s", used, text)
			}
			r, text = scan(old)
			if used := launches(); r.Status != scanUnmanaged || used != "2.0.0" || r.RecordedVersion != "1.0.0" || r.ReadVersion != "2.0.0" {
				t.Errorf("destroyed, after the bump, read by %q: %s", used, text)
			}

			// Nobody touched the resource: 2.0.0 reports it differently.
			t.Setenv("V2_TAG", "new=default")
			r, text = scan(made)
			if r.Status != scanDrifted || len(r.Diff) != 1 || r.Diff[0].Path != "tags.new" || r.RecordedVersion != "1.0.0" || r.ReadVersion != "2.0.0" {
				t.Errorf("a version that reads differently: %s", text)
			}
		})
	}
}
