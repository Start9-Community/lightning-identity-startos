package site

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
)

// Shared is one domain's site on a shared volume: a folder of a volume that
// StartOS mounts into edge's container, read-only.
type Shared struct {
	// Volume is where the volume is mounted.
	Volume string `json:"volume"`
	// Path is the site's folder inside it; "" is the volume itself.
	Path string `json:"path"`
}

// ParseShared reads edge's SHARED_SITES: a JSON object of domain to Shared.
// Anything in it that is not a domain name with an absolute mount path and
// a clean relative folder is an error, not an entry left out: the package
// wrote it, and a site served from somewhere else than was meant is worse
// than an edge that does not start.
func ParseShared(raw string) (map[string]Shared, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var m map[string]Shared
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("shared sites: %w", err)
	}
	for domain, s := range m {
		if !identity.ValidDomain(domain) {
			return nil, fmt.Errorf("shared sites: %q is not a domain name", domain)
		}
		if !path.IsAbs(s.Volume) || path.Clean(s.Volume) != s.Volume || s.Volume == "/" {
			return nil, fmt.Errorf("shared sites: %q is not a mount path", s.Volume)
		}
		if !CleanFolder(s.Path) {
			return nil, fmt.Errorf("shared sites: %q is not a folder inside a volume", s.Path)
		}
	}
	return m, nil
}

// CleanFolder accepts a relative, slash-separated folder with no empty,
// "." or ".." segments. An empty path selects the volume itself.
func CleanFolder(p string) bool {
	if p == "" {
		return true
	}
	if strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Open returns a site root only while it has a readable, regular index.html.
// The caller closes the root and serves its contents through Serve.
func Open(dir string) (*os.Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return withIndex(root)
}

// Open returns a servable site root confined to the granted volume.
func (s Shared) Open() (*os.Root, error) {
	root, _, err := s.openFolder()
	if err != nil {
		return nil, err
	}
	return withIndex(root)
}

func (s Shared) openFolder() (*os.Root, string, error) {
	vol, err := os.OpenRoot(s.Volume)
	if err != nil {
		return nil, probeErr(err, ProbeNoVolume), err
	}
	defer vol.Close()
	name := s.Path
	if name == "" {
		name = "."
	} else if !CleanFolder(name) {
		return nil, ProbeRefused, fs.ErrInvalid
	}
	// What is at the path is asked before it is opened: opening a file as a
	// root fails with an error that cannot be told from the others.
	st, err := vol.Stat(name)
	if errors.Is(err, unix.ENOTDIR) || (err == nil && !st.IsDir()) {
		return nil, ProbeNotFolder, fs.ErrInvalid
	}
	if err != nil {
		return nil, probeErr(err, ProbeNoFolder), err
	}
	root, err := vol.OpenRoot(name)
	if err != nil {
		return nil, probeErr(err, ProbeNoFolder), err
	}
	return root, "", nil
}

func withIndex(root *os.Root) (*os.Root, error) {
	if err := checkIndex(root); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

func checkIndex(root *os.Root) error {
	f, _, err := openIndex(root, ".")
	if err != nil {
		return err
	}
	return f.Close()
}

func openIndex(root *os.Root, dir string) (*os.File, fs.FileInfo, error) {
	f, st, err := openPublished(root, path.Join(dir, indexFile))
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fs.ErrNotExist
	}
	return f, st, nil
}

// Published paths never follow symbolic links or wait to open a FIFO.
func openPublished(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	if !fs.ValidPath(name) || (name != "." && !Served(name)) {
		return nil, nil, fs.ErrNotExist
	}
	f, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	if name != "." {
		parts := strings.Split(name, "/")
		for i, part := range parts {
			flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
			if i != len(parts)-1 {
				flags |= unix.O_DIRECTORY
			}
			fd, err := unix.Openat(int(f.Fd()), part, flags, 0)
			f.Close()
			if err != nil {
				return nil, nil, err
			}
			f = os.NewFile(uintptr(fd), part)
		}
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fs.ErrNotExist
	}
	return f, st, nil
}

// Stable results of a shared-site probe.
const (
	ProbeServing    = "serving"
	ProbeNoVolume   = "no-volume"
	ProbeNoFolder   = "no-folder"
	ProbeNotFolder  = "not-folder"
	ProbeNoIndex    = "no-index"
	ProbeUnreadable = "unreadable"
	ProbeRefused    = "refused"
)

// Probe reports whether the site is servable. The caller runs it as edge's uid.
func (s Shared) Probe() string {
	root, problem, err := s.openFolder()
	if err != nil {
		return problem
	}
	defer root.Close()
	if err := checkIndex(root); err != nil {
		return probeErr(err, ProbeNoIndex)
	}
	return ProbeServing
}

func probeErr(err error, missing string) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return missing
	case errors.Is(err, fs.ErrPermission):
		return ProbeUnreadable
	}
	return ProbeRefused
}
