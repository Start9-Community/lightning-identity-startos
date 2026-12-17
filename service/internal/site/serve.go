package site

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
)

// Serving. A site folder is opened as an os.Root, and every file edge serves
// is opened through it, so no name in a request and no link in the folder
// leads to a file outside the folder: the kernel is asked for each step of a
// path with the folder as its ceiling. That matters most for a site on a
// shared volume, whose files are written by whoever can reach the volume
// (another service, a network share), and it holds for an uploaded site as
// well, whose folder can also be filled by hand.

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

// CleanFolder reports whether p names a folder inside a volume the way the
// package stores it: relative, slash-separated, no empty, "." or ".."
// segment; "" is the volume itself.
func CleanFolder(p string) bool {
	if p == "" {
		return true
	}
	if strings.ContainsRune(p, 0) || len(p) > maxNameLen {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Open opens the site in dir for serving. It is a site only if it holds an
// index.html that is a file; otherwise the answer is fs.ErrNotExist. Close
// what it returns.
func Open(dir string) (*os.Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return withIndex(root)
}

// Open opens the shared site for serving, as Open does a folder. The folder
// is reached through the volume, so a link on the volume cannot make another
// part of the container the site.
func (s Shared) Open() (*os.Root, error) {
	vol, err := os.OpenRoot(s.Volume)
	if err != nil {
		return nil, err
	}
	defer vol.Close()
	if s.Path == "" {
		root, err := vol.OpenRoot(".")
		if err != nil {
			return nil, err
		}
		return withIndex(root)
	}
	if !CleanFolder(s.Path) {
		return nil, fs.ErrInvalid
	}
	root, err := vol.OpenRoot(s.Path)
	if err != nil {
		return nil, err
	}
	return withIndex(root)
}

func withIndex(root *os.Root) (*os.Root, error) {
	st, err := root.Stat(indexFile)
	if err == nil && !st.Mode().IsRegular() {
		err = fs.ErrNotExist
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

// What Probe finds.
const (
	ProbeServing    = "serving"    // an index.html that can be read
	ProbeNoVolume   = "no-volume"  // the volume is not mounted
	ProbeNoFolder   = "no-folder"  // the volume has no such folder
	ProbeNotFolder  = "not-folder" // what is at the path is not a folder
	ProbeNoIndex    = "no-index"   // the folder has no index.html
	ProbeUnreadable = "unreadable" // the folder or its index.html may not be read
	ProbeRefused    = "refused"    // a link that leads out of the volume or the folder, or anything else
)

// Probe says, for the operator, whether the shared site would be served and
// if not, why not. It looks with the same calls that serve it, as the user
// it runs as, so run it as edge.
func (s Shared) Probe() string {
	vol, err := os.OpenRoot(s.Volume)
	if err != nil {
		return ProbeNoVolume
	}
	defer vol.Close()
	name := s.Path
	if name == "" {
		name = "."
	} else if !CleanFolder(name) {
		return ProbeRefused
	}
	if st, err := vol.Stat(name); err != nil {
		return probeErr(err, ProbeNoFolder)
	} else if !st.IsDir() {
		return ProbeNotFolder
	}
	root, err := vol.OpenRoot(name)
	if err != nil {
		return probeErr(err, ProbeNoFolder)
	}
	defer root.Close()
	st, err := root.Stat(indexFile)
	if err != nil {
		return probeErr(err, ProbeNoIndex)
	}
	if !st.Mode().IsRegular() {
		return ProbeNoIndex
	}
	f, err := root.Open(indexFile)
	if err != nil {
		return probeErr(err, ProbeNoIndex)
	}
	f.Close()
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
