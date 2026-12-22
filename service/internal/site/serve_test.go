package site

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// plant writes files (and, for a value starting with "->", links) under dir.
func plant(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if len(body) > 2 && body[:2] == "->" {
			if err := os.Symlink(body[2:], p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func read(root *os.Root, name string) (string, error) {
	f, _, err := openPublished(root, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

func TestPublishedFilesStayWithinTheSite(t *testing.T) {
	base := t.TempDir()
	plant(t, base, map[string]string{
		"secret.txt":          "beside the site",
		"other/private.txt":   "another folder",
		"site/index.html":     "home",
		"site/docs/a.txt":     "a",
		"site/same.txt":       "->docs/a.txt",
		"site/docs-alias":     "->docs",
		"site/up.txt":         "->../secret.txt",
		"site/abs.txt":        "->" + filepath.Join(base, "secret.txt"),
		"site/folder":         "->../other",
		"site/docs/up.txt":    "->../../secret.txt",
		"site/docs/back.html": "->../index.html",
	})
	root, err := Open(filepath.Join(base, "site"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, want := range map[string]string{"index.html": "home", "docs/a.txt": "a"} {
		if got, err := read(root, name); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"same.txt", "docs-alias/a.txt", "docs/back.html", "up.txt", "abs.txt", "folder/private.txt", "docs/up.txt", "../secret.txt", "docs/../../secret.txt"} {
		if got, err := read(root, name); err == nil {
			t.Errorf("%s was read through the site: %q", name, got)
		}
	}
}

// A folder is a site only with an index.html of its own that is a file.
func TestOpenWantsAnIndex(t *testing.T) {
	base := t.TempDir()
	plant(t, base, map[string]string{
		"outside.html":          "not the site's",
		"empty/about.html":      "about",
		"folder/index.html/x":   "index.html is a folder",
		"linked/index.html":     "->../outside.html",
		"inside/real.html":      "home",
		"inside/index.html":     "->real.html",
		"plain/index.html":      "home",
		"plain/.hidden/x":       "x",
		"notafolder":            "a file",
		"dangling/index.html":   "->nowhere.html",
		"absolute/index.html":   "->" + filepath.Join(base, "outside.html"),
		"plain/sub/readme.html": "readme",
	})
	for _, name := range []string{"empty", "folder", "linked", "inside", "missing", "notafolder", "dangling", "absolute"} {
		if root, err := Open(filepath.Join(base, name)); err == nil {
			root.Close()
			t.Errorf("%s was taken for a site", name)
		}
	}
	root, err := Open(filepath.Join(base, "plain"))
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
}

// A site on a shared volume is reached through the volume: no folder name
// and no link on the volume makes another part of the container the site.
func TestSharedKeepsToTheVolume(t *testing.T) {
	base := t.TempDir()
	vol := filepath.Join(base, "volume")
	plant(t, base, map[string]string{
		"identities/index.html":      "not on the volume",
		"volume/index.html":          "the volume itself",
		"volume/web/index.html":      "web",
		"volume/web/deep/index.html": "deep",
		"volume/web/leak.txt":        "->../../identities/index.html",
		"volume/photos/me.jpg":       "private",
		"volume/web/photos":          "->../photos",
		"volume/out":                 "->../identities",
		"volume/alias":               "->web",
		"volume/noindex/a.html":      "a",
		"volume/file":                "a file",
	})
	for folder, want := range map[string]string{"": "the volume itself", "web": "web", "web/deep": "deep", "alias": "web"} {
		root, err := Shared{Volume: vol, Path: folder}.Open()
		if err != nil {
			t.Errorf("%q: %v", folder, err)
			continue
		}
		if got, _ := read(root, "index.html"); got != want {
			t.Errorf("%q serves %q, want %q", folder, got, want)
		}
		root.Close()
	}
	for _, folder := range []string{"out", "..", "../identities", "web/..", "web/../../identities", "/identities", filepath.Join(base, "identities"), "web//deep", "./web", "noindex", "file", "missing", "web\x00"} {
		if root, err := (Shared{Volume: vol, Path: folder}).Open(); err == nil {
			got, _ := read(root, "index.html")
			root.Close()
			t.Errorf("folder %q was opened as a site: %q", folder, got)
		}
	}
	// Inside the site, the rest of the volume is as far away as the rest of
	// the container.
	root, err := Shared{Volume: vol, Path: "web"}.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"leak.txt", "photos/me.jpg", "../photos/me.jpg", "../index.html"} {
		if got, err := read(root, name); err == nil {
			t.Errorf("%s was read through the site: %q", name, got)
		}
	}
	// A volume that is not mounted is no site.
	if _, err := (Shared{Volume: filepath.Join(base, "unmounted"), Path: "web"}).Open(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unmounted volume: %v", err)
	}
}

func TestProbe(t *testing.T) {
	base := t.TempDir()
	vol := filepath.Join(base, "volume")
	plant(t, base, map[string]string{
		"outside/index.html":           "outside",
		"volume/web/index.html":        "web",
		"volume/empty/a.html":          "a",
		"volume/file":                  "a file",
		"volume/out":                   "->../outside",
		"volume/linked/index.html":     "->../../outside/index.html",
		"volume/dirindex/index.html/x": "x",
	})
	for folder, want := range map[string]string{
		"web":      ProbeServing,
		"empty":    ProbeNoIndex,
		"dirindex": ProbeNoIndex,
		"file":     ProbeNotFolder,
		"file/sub": ProbeNotFolder,
		"missing":  ProbeNoFolder,
		"web/sub":  ProbeNoFolder,
		"out":      ProbeRefused,
		"linked":   ProbeRefused,
		"../x":     ProbeRefused,
	} {
		if got := (Shared{Volume: vol, Path: folder}).Probe(); got != want {
			t.Errorf("%q: %s, want %s", folder, got, want)
		}
	}
	if got := (Shared{Volume: vol}).Probe(); got != ProbeNoIndex {
		t.Errorf("the volume itself: %s", got)
	}
	if got := (Shared{Volume: filepath.Join(base, "unmounted"), Path: "web"}).Probe(); got != ProbeNoVolume {
		t.Errorf("unmounted: %s", got)
	}
	// What Probe calls serving, Open opens, and nothing else.
	for _, folder := range []string{"web", "empty", "dirindex", "file", "missing", "out", "linked"} {
		root, err := Shared{Volume: vol, Path: folder}.Open()
		if err == nil {
			root.Close()
		}
		if serving := (Shared{Volume: vol, Path: folder}).Probe() == ProbeServing; serving != (err == nil) {
			t.Errorf("%q: Probe and Open disagree (open: %v)", folder, err)
		}
	}
	if os.Getuid() == 0 {
		return // root reads everything
	}
	plant(t, base, map[string]string{"volume/locked/index.html": "x", "volume/shut/index.html": "x"})
	if err := os.Chmod(filepath.Join(vol, "locked", "index.html"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(vol, "shut"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(vol, "shut"), 0o755) })
	for _, folder := range []string{"locked", "shut"} {
		site := Shared{Volume: vol, Path: folder}
		if got := site.Probe(); got != ProbeUnreadable {
			t.Errorf("%q: %s, want %s", folder, got, ProbeUnreadable)
		}
		if root, err := site.Open(); err == nil {
			root.Close()
			t.Errorf("%q opened without a readable index", folder)
		}
	}
}

func TestParseShared(t *testing.T) {
	m, err := ParseShared(`{"a.example":{"volume":"/mnt/volumes/Web Sites","path":"a/public"},"b.example":{"volume":"/mnt/volumes/b","path":""}}`)
	if err != nil || len(m) != 2 || m["a.example"] != (Shared{Volume: "/mnt/volumes/Web Sites", Path: "a/public"}) || m["b.example"].Path != "" {
		t.Fatalf("%v %v", m, err)
	}
	folder := strings.Join([]string{
		strings.Repeat("界", 80), strings.Repeat("日", 80), strings.Repeat("月", 80),
		strings.Repeat("山", 80), strings.Repeat("木", 80),
	}, "/")
	long, err := ParseShared(`{"a.example":{"volume":"/mnt/volumes/a","path":"` + folder + `"}}`)
	if err != nil || long["a.example"].Path != folder {
		t.Fatalf("shared folder with multibyte names: %v", err)
	}
	for _, empty := range []string{"", "  ", "{}"} {
		if m, err := ParseShared(empty); err != nil || len(m) != 0 {
			t.Errorf("%q: %v %v", empty, m, err)
		}
	}
	for _, bad := range []string{
		`[]`, `{"a.example":`,
		`{"A.example":{"volume":"/mnt/volumes/a","path":""}}`,
		`{"../x":{"volume":"/mnt/volumes/a","path":""}}`,
		`{"a.example":{"volume":"mnt/volumes/a","path":""}}`,
		`{"a.example":{"volume":"/","path":""}}`,
		`{"a.example":{"volume":"","path":"web"}}`,
		`{"a.example":{"volume":"/mnt/volumes/../../identities","path":""}}`,
		`{"a.example":{"volume":"/mnt/volumes/a/","path":""}}`,
		`{"a.example":{"volume":"/mnt/volumes/a","path":"../identities"}}`,
		`{"a.example":{"volume":"/mnt/volumes/a","path":"/identities"}}`,
		`{"a.example":{"volume":"/mnt/volumes/a","path":"web/"}}`,
		`{"a.example":{"volume":"/mnt/volumes/a","path":"web/./x"}}`,
	} {
		if m, err := ParseShared(bad); err == nil {
			t.Errorf("%s was accepted: %v", bad, m)
		}
	}
}
