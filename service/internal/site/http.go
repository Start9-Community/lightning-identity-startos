package site

import (
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

// Serve answers with a regular file or a directory's readable index.html, never a listing.
// The caller admits only GET and HEAD.
func Serve(root *os.Root, w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.URL.Path == "/" {
		name = "."
	} else if name == "." {
		http.NotFound(w, r)
		return
	}
	f, st, err := openPublished(root, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	canonical := strings.TrimSuffix(r.URL.Path, "/")
	if st.IsDir() {
		f.Close()
		f, st, err = openIndex(root, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		canonical += "/"
		name = indexFile
	} else if path.Base(name) == indexFile {
		canonical = strings.TrimSuffix(canonical, indexFile)
	}
	defer f.Close()
	if canonical != r.URL.Path {
		location := (&url.URL{Path: canonical, RawQuery: r.URL.RawQuery, ForceQuery: r.URL.ForceQuery}).String()
		http.Redirect(w, r, location, http.StatusMovedPermanently)
		return
	}
	http.ServeContent(w, r, path.Base(name), st.ModTime(), f)
}
