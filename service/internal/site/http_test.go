package site

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// get asks Serve for one path, and fails the test if no answer comes: a
// special file must never keep a request waiting.
func get(t *testing.T, root *os.Root, target string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Serve(root, rec, r)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no answer", target)
	}
	return rec
}

// What a site answers with: its regular files and the index.html of its
// folders, and for everything else "not found", never a listing, a link's
// target, a hidden file or a wait.
func TestServe(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "site")
	plant(t, base, map[string]string{
		"secret.txt":                        "beside the site",
		"site/index.html":                   "home",
		"site/about.html":                   "about",
		"site/docs/index.html":              "docs",
		"site/docs/a b.txt":                 "spaced",
		"site/img/logo.png":                 "PNG",
		"site/drafts/index.html/index.html": "an index.html that is a folder",
		"site/.env":                         "SECRET=1",
		"site/.well-known/security.txt":     "Contact: me",
		"site/docs/.htaccess":               "deny",
		"site/out.txt":                      "->../secret.txt",
		"site/abs.txt":                      "->" + filepath.Join(base, "secret.txt"),
		"site/same.html":                    "->about.html",
		"site/env.txt":                      "->.env",
		"site/docs-alias":                   "->docs",
		"site/linked-index/index.html":      "->../about.html",
		"site/linked-index/real.html":       "real",
	})
	for _, name := range []string{"pipe", "pipes/index.html"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for target, want := range map[string]string{
		"/":                         "home",
		"/about.html":               "about",
		"/docs/":                    "docs",
		"/docs/a%20b.txt":           "spaced",
		"/img/logo.png":             "PNG",
		"/.well-known/security.txt": "Contact: me",
		"/linked-index/real.html":   "real",
	} {
		if rec := get(t, root, target); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", target, rec.Code, rec.Body.String(), want)
		}
	}
	for _, target := range []string{
		"/missing.html", "/img/", "/drafts/",
		"/.env", "/docs/.htaccess", "/.well-known/",
		"/out.txt", "/abs.txt", "/same.html", "/env.txt", "/docs-alias/", "/docs-alias/index.html", "/docs-alias/a%20b.txt",
		"/linked-index/", "/pipe", "/pipes/",
		"/../secret.txt", "/docs/../../secret.txt", "//about.html", "/docs//index.html", "/./about.html", "/.",
	} {
		rec := get(t, root, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d %q (Location %q), want 404", target, rec.Code, rec.Body.String(), rec.Header().Get("Location"))
		}
	}
	// One address for each thing: a folder with a slash, a file without,
	// and a folder's index under the folder's own address. The query is kept.
	for target, want := range map[string]string{
		"/docs":                "/docs/",
		"/docs?x=1":            "/docs/?x=1",
		"/index.html":          "/",
		"/docs/index.html?x=1": "/docs/?x=1",
		"/about.html/":         "/about.html",
	} {
		rec := get(t, root, target)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != want {
			t.Errorf("%s: %d to %q, want a redirect to %q", target, rec.Code, rec.Header().Get("Location"), want)
		}
	}
	// A part of a file, for a player or a resumed download.
	if rec := get(t, root, "/about.html", "Range", "bytes=1-3"); rec.Code != http.StatusPartialContent || rec.Body.String() != "bou" {
		t.Errorf("a range: %d %q", rec.Code, rec.Body.String())
	}
	if rec := get(t, root, "/"); rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("the home page is served as %q", rec.Header().Get("Content-Type"))
	}

	// A folder whose index.html is a link or a special file is no site.
	for _, name := range []string{"linked-index", "pipes"} {
		done := make(chan error, 1)
		go func() {
			r, err := Open(filepath.Join(dir, name))
			if err == nil {
				r.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s was taken for a site", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: opening it as a site did not return", name)
		}
	}
	if os.Getuid() == 0 {
		return // root reads everything
	}
	plant(t, dir, map[string]string{"locked.html": "x", "shut/index.html": "x"})
	if err := os.Chmod(filepath.Join(dir, "locked.html"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "shut"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "shut"), 0o755) })
	for _, target := range []string{"/locked.html", "/shut/", "/shut/index.html"} {
		if rec := get(t, root, target); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", target, rec.Code)
		}
	}
}
