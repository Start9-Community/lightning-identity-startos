package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/site"
)

// siteCommand is `edge site install|remove|migrate|probe`: the one-offs that
// the Configure Sites action runs in a throwaway container, the
// move of a site from before sites were per domain, which the volume
// preparation runs at start, and the look at a site on a shared volume that
// the health check runs in edge's own container. It is in this binary because edge is the
// process with nothing to protect: it links no credential code and the
// container it runs in mounts only the upload and sites folders. It prints
// a JSON report on stdout, or one sentence saying what was wrong on stderr
// and exits 1.
func siteCommand(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: edge site install|remove|migrate|probe ...")
		return 2
	}
	fl := flag.NewFlagSet("edge site "+args[0], flag.ContinueOnError)
	sites := fl.String("sites", "/sites", "the folder that holds one site folder per domain")
	domain := fl.String("domain", "", "the domain whose site this is")
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "install":
		archive := fl.String("archive", "", "the uploaded zip")
		keep := fl.Bool("keep", false, "keep the files already in the site folder")
		maxArchive := fl.Int64("max-archive", site.DefaultMaxArchive, "largest archive accepted, in bytes")
		maxBytes := fl.Int64("max-bytes", site.DefaultMaxBytes, "largest unpacked size accepted, in bytes")
		maxFiles := fl.Int("max-files", site.DefaultMaxFiles, "most files accepted")
		if err := fl.Parse(args[1:]); err != nil {
			return 2
		}
		dest, err := site.DomainDir(*sites, *domain, true)
		if err != nil {
			return fail(err)
		}
		rep, err := site.Install(*archive, dest, site.Options{Keep: *keep, MaxArchive: *maxArchive, MaxBytes: *maxBytes, MaxFiles: *maxFiles})
		if err != nil {
			return fail(err)
		}
		_ = json.NewEncoder(os.Stdout).Encode(rep)
		return 0
	case "remove":
		if err := fl.Parse(args[1:]); err != nil {
			return 2
		}
		removed := 0
		dest, err := site.DomainDir(*sites, *domain, false)
		switch {
		case errors.Is(err, site.ErrNoDomainFolder):
		case err != nil:
			return fail(err)
		default:
			if removed, err = site.Remove(dest); err != nil {
				return fail(err)
			}
			// The folder goes too: a domain without a site has none, and
			// one that has left the service leaves nothing behind.
			_ = os.Remove(dest)
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]int{"removed": removed})
		return 0
	case "migrate":
		from := fl.String("from", "", "the site folder from before sites were per domain")
		if err := fl.Parse(args[1:]); err != nil {
			return 2
		}
		if !identity.ValidDomain(*domain) {
			return fail(fmt.Errorf("%q is not a domain name", *domain))
		}
		did, err := site.Migrate(*from, filepath.Join(*sites, *domain))
		if err != nil {
			return fail(err)
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"site": did, "domain": *domain})
		return 0
	case "probe":
		volume := fl.String("volume", "", "where the shared volume is mounted")
		folder := fl.String("path", "", "the site's folder inside it")
		if err := fl.Parse(args[1:]); err != nil {
			return 2
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"state": site.Shared{Volume: *volume, Path: *folder}.Probe()})
		return 0
	}
	fmt.Fprintf(os.Stderr, "edge site: unknown command %q\n", args[0])
	return 2
}
