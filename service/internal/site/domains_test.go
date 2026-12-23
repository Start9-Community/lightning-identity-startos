package site

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A domain's site folder is sites/<domain>, and nothing that is not a DNS
// name gets to be a path segment.
func TestDomainDir(t *testing.T) {
	sites := t.TempDir()
	for _, bad := range []string{"", ".", "..", "../etc", "a/b", `a\b`, ".hidden", "-a.example", "a..example", "A.example", "a example", "a.example/"} {
		if dir, err := DomainDir(sites, bad, true); err == nil {
			t.Errorf("%q was accepted as a domain: %s", bad, dir)
		}
	}
	if left, _ := os.ReadDir(sites); len(left) != 0 {
		t.Fatalf("a refused name left something behind: %v", left)
	}

	// Not there, and not asked to make it.
	if _, err := DomainDir(sites, "a.example", false); !errors.Is(err, ErrNoDomainFolder) {
		t.Fatalf("a missing folder, create off: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sites, "a.example")); err == nil {
		t.Fatal("create off made the folder")
	}
	dir, err := DomainDir(sites, "a.example", true)
	if err != nil || dir != filepath.Join(sites, "a.example") {
		t.Fatalf("create: %q %v", dir, err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() || st.Mode().Perm() != 0o755 {
		t.Fatalf("the made folder: %v %v", st, err)
	}
	if again, err := DomainDir(sites, "a.example", false); err != nil || again != dir {
		t.Fatalf("an existing folder: %q %v", again, err)
	}

	// A link where the folder would be is never followed: the install that
	// comes next runs as root.
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(sites, "b.example")); err != nil {
		t.Fatal(err)
	}
	if dir, err := DomainDir(sites, "b.example", true); err == nil {
		t.Fatalf("a link was accepted as a site folder: %s", dir)
	}
	// Nor is a file a folder.
	write(t, sites, "c.example", "not a folder")
	if dir, err := DomainDir(sites, "c.example", true); err == nil {
		t.Fatalf("a file was accepted as a site folder: %s", dir)
	}
	// And the sites folder has to be there.
	if _, err := DomainDir(filepath.Join(sites, "missing"), "a.example", true); err == nil {
		t.Fatal("a missing sites folder was accepted")
	}
}

// The site from before sites were per domain becomes the site of the domain
// it was served on.
func TestMigrate(t *testing.T) {
	t.Run("no old site", func(t *testing.T) {
		root := t.TempDir()
		did, err := Migrate(filepath.Join(root, "site"), filepath.Join(root, "sites", "a.example"))
		if err != nil || did != MigratedNothing {
			t.Fatalf("%q %v", did, err)
		}
	})
	t.Run("an empty old folder is removed", func(t *testing.T) {
		root := t.TempDir()
		old := filepath.Join(root, "site")
		write(t, old, ".incoming/half.html", "leftover") // work folders are not a site
		did, err := Migrate(old, filepath.Join(root, "sites", "a.example"))
		if err != nil || did != MigratedEmpty {
			t.Fatalf("%q %v", did, err)
		}
		if _, err := os.Stat(old); err == nil {
			t.Error("the empty old folder is still there")
		}
		if _, err := os.Stat(filepath.Join(root, "sites", "a.example")); err == nil {
			t.Error("an empty site made a domain folder")
		}
	})
	for _, name := range []string{"the domain has no folder", "the domain has an empty folder"} {
		t.Run("moved: "+name, func(t *testing.T) {
			root := t.TempDir()
			old, dest := filepath.Join(root, "site"), filepath.Join(root, "sites", "a.example")
			write(t, old, "index.html", "home")
			write(t, old, "img/a.png", "PNG")
			write(t, old, ".well-known/security.txt", "x")
			write(t, old, ".incoming/half.html", "leftover")
			if err := os.Chmod(old, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "sites"), 0o755); err != nil {
				t.Fatal(err)
			}
			if name == "the domain has an empty folder" {
				if err := os.Mkdir(dest, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			did, err := Migrate(old, dest)
			if err != nil || did != MigratedMoved {
				t.Fatalf("%q %v", did, err)
			}
			if _, err := os.Stat(old); err == nil {
				t.Error("the old folder is still there")
			}
			if !Present(dest) {
				t.Fatal("the domain has no site after the move")
			}
			got := tree(t, dest)
			for _, want := range []string{"index.html", "img/a.png", ".well-known/security.txt"} {
				if _, ok := got[want]; !ok {
					t.Errorf("%s did not move: %v", want, got)
				}
			}
			if _, ok := got[".incoming/half.html"]; ok {
				t.Error("a half-finished install moved with the site")
			}
			if st, _ := os.Stat(dest); st.Mode().Perm() != 0o755 {
				t.Errorf("the domain folder is %v; edge reads it as another user", st.Mode().Perm())
			}
		})
	}
	t.Run("a domain that has a site keeps it", func(t *testing.T) {
		root := t.TempDir()
		old, dest := filepath.Join(root, "site"), filepath.Join(root, "sites", "a.example")
		write(t, old, "index.html", "old")
		write(t, dest, "index.html", "new")
		did, err := Migrate(old, dest)
		if err != nil || did != MigratedKept {
			t.Fatalf("%q %v", did, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dest, "index.html")); string(b) != "new" {
			t.Errorf("the domain's site was overwritten: %q", b)
		}
		if b, _ := os.ReadFile(filepath.Join(old, "index.html")); string(b) != "old" {
			t.Errorf("the old site was touched: %q", b)
		}
		if _, err := Remove(dest); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(dest); err != nil {
			t.Fatal(err)
		}
		if did, err := Migrate(old, dest); err != nil || did != MigratedKept {
			t.Fatalf("after the site was removed and a restart: %q %v", did, err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the removed site was recreated: %v", err)
		}
		if b, _ := os.ReadFile(filepath.Join(old, "index.html")); string(b) != "old" {
			t.Errorf("the retained legacy site was touched: %q", b)
		}
	})
	t.Run("a link is not an old site", func(t *testing.T) {
		root, target := t.TempDir(), t.TempDir()
		write(t, target, "index.html", "someone else's")
		old, dest := filepath.Join(root, "site"), filepath.Join(root, "sites", "a.example")
		if err := os.Symlink(target, old); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "sites"), 0o755); err != nil {
			t.Fatal(err)
		}
		if did, err := Migrate(old, dest); err == nil {
			t.Fatalf("a link was migrated: %q", did)
		}
		if b, _ := os.ReadFile(filepath.Join(target, "index.html")); string(b) != "someone else's" {
			t.Error("the link's target was touched")
		}
		if _, err := os.Lstat(dest); err == nil {
			t.Error("the link became the domain's site")
		}
	})
}
