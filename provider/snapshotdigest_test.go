package provider

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSnapshotDigest: whatever changes in a snapshot changes its digest, and
// where the snapshot is doesn't. A mirror can be made of symlinks.
func TestSnapshotDigest(t *testing.T) {
	write := func(dir, name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func() string {
		dir := t.TempDir()
		write(dir, "manifest.json", "{}")
		write(dir, "members/a.json", "one")
		write(dir, "members/b.json", "two")
		return dir
	}
	digest := func(dir string) string {
		t.Helper()
		d, err := SnapshotDigest(dir)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	want := digest(snapshot())
	if got := digest(snapshot()); got != want {
		t.Error("the same files in another directory have another digest")
	}

	needs := snapshot()
	write(needs, "manifest.json", `{"needs":{"environment":["AWS_PROFILE"]}}`)
	declares := digest(needs)
	write(needs, "manifest.json", `{"needs":{"environment":["AWS_PROFILE","GITHUB_TOKEN"]}}`)
	if got := digest(needs); got == declares || got == want {
		t.Error("what the provider declares can change without the digest")
	}

	link := filepath.Join(t.TempDir(), "1.0.0")
	if err := os.Symlink(snapshot(), link); err != nil {
		t.Skip(err)
	}
	if got := digest(link); got != want {
		t.Error("a snapshot behind a symlink has another digest")
	}
	inside, members := t.TempDir(), t.TempDir()
	write(inside, "manifest.json", "{}")
	write(members, "a.json", "one")
	write(members, "b.json", "two")
	if err := os.Symlink(members, filepath.Join(inside, "members")); err != nil {
		t.Fatal(err)
	}
	if got := digest(inside); got != want {
		t.Error("a snapshot with a symlink in it has another digest")
	}
	write(members, "b.json", "owt")
	if got := digest(inside); got == want {
		t.Error("a change behind a symlink in the snapshot isn't seen")
	}

	seen := map[string]string{want: "nothing"}
	for what, change := range map[string]func(dir string){
		"other content of the same size": func(dir string) { write(dir, "members/a.json", "eno") },
		"content from one file to the next": func(dir string) {
			write(dir, "members/a.json", "onet")
			write(dir, "members/b.json", "wo")
		},
		"one more file": func(dir string) { write(dir, "members/c.json", "") },
		"one file less": func(dir string) { os.Remove(filepath.Join(dir, "members/b.json")) },
		"another name": func(dir string) {
			os.Rename(filepath.Join(dir, "members/b.json"), filepath.Join(dir, "members/c.json"))
		},
	} {
		dir := snapshot()
		change(dir)
		got := digest(dir)
		if before, ok := seen[got]; ok {
			t.Errorf("%s has the digest of %s", what, before)
		}
		seen[got] = what
	}
	if _, err := SnapshotDigest(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a snapshot that isn't there has a digest")
	}
}
