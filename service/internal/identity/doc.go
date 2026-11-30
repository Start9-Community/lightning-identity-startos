// Package identity is the document core publishes for edge: everything the
// public process needs to answer LNURL, NIP-05 and relay-policy questions, and
// nothing secret. Core writes it atomically; edge polls its mtime.
package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// FileName is the document's name inside the shared identities directory.
const FileName = "edge.json"

// Doc is the published document.
//
// A service can answer for several domains, and an identity lives on exactly
// one of them: alice@a.example and alice@b.example are two identities with
// nothing in common. Domains is every domain the service answers for; none
// of them is special.
//
// Domain, BaseURL and RelayURL are read, never written: a document from
// before identities had domains of their own names the service's one domain
// there (see normalize).
type Doc struct {
	GeneratedAt time.Time   `json:"generated_at"`
	Domain      string      `json:"domain,omitempty"`    // old documents only
	BaseURL     string      `json:"base_url,omitempty"`  // old documents only
	RelayURL    string      `json:"relay_url,omitempty"` // old documents only
	Domains     []string    `json:"domains"`             // every domain served, lowercase
	Identities  []Entry     `json:"identities"`
	NWCClients  []NWCClient `json:"nwc_clients"`
}

// Entry is one identity as the public side sees it.
type Entry struct {
	Name           string   `json:"name"`
	Domain         string   `json:"domain"`   // the one domain this identity is on
	BaseURL        string   `json:"base_url"` // where that domain is served: https://<domain>
	DisplayName    string   `json:"display_name"`
	ZapPubkey      string   `json:"zap_pubkey"`
	NWCPubkey      string   `json:"nwc_pubkey"`
	UserPubkey     string   `json:"user_pubkey,omitempty"`
	NIP05          bool     `json:"nip05"`
	MinMsat        int64    `json:"min_msat"`
	MaxMsat        int64    `json:"max_msat"`
	CommentAllowed int      `json:"comment_allowed"`
	Relays         []string `json:"relays,omitempty"`
}

// NWCClient is a client pubkey allowed to send kind-23194 requests to a
// service pubkey.
type NWCClient struct {
	ClientPubkey  string `json:"client_pubkey"`
	ServicePubkey string `json:"service_pubkey"`
	Identity      string `json:"identity"`
}

// Address is the entry's Lightning Address and NIP-05 name.
func (e *Entry) Address() string { return e.Name + "@" + e.Domain }

// Find returns the identity with this name on this domain, or nil. The
// domain is not optional: the same name on another domain is someone else.
func (d *Doc) Find(domain, name string) *Entry {
	name = strings.ToLower(name)
	if domain == "" {
		return nil
	}
	for i := range d.Identities {
		if d.Identities[i].Name == name && d.Identities[i].Domain == domain {
			return &d.Identities[i]
		}
	}
	return nil
}

// Serves reports whether domain is one this service answers for.
func (d *Doc) Serves(domain string) bool {
	for _, have := range d.Domains {
		if have == domain {
			return true
		}
	}
	return false
}

// DomainFor decides which of the served domains a request is for, from the
// host name (or names, first match wins) it arrived with. A name that is
// one of the served domains wins. If none is, and exactly one domain is
// served, it is that one: a service with a single domain has always answered
// whatever it was called (its .local name, its onion address), and still
// does. With several domains and no match there is no answer, because any
// guess would hand one domain's identities to a request meant for another.
func (d *Doc) DomainFor(hosts ...string) string {
	for _, h := range hosts {
		if h = NormalizeHost(h); h != "" && d.Serves(h) {
			return h
		}
	}
	if len(d.Domains) == 1 {
		return d.Domains[0]
	}
	return ""
}

// NormalizeHost reduces a Host header to a bare lowercase name: no port, no
// trailing dot. It returns "" for anything that is not a plausible DNS name,
// so that what comes back can be compared, logged and used as a folder name.
func NormalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.IndexByte(host, ','); i >= 0 { // a forwarded list: the first is the original
		host = strings.TrimSpace(host[:i])
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	if !ValidDomain(host) {
		return ""
	}
	return host
}

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// ValidDomain reports whether s is a lowercase DNS name (which is also what
// makes it safe as a path segment: no slash, no "..", no leading dot).
func ValidDomain(s string) bool {
	return len(s) > 0 && len(s) <= 253 && domainRe.MatchString(s)
}

var nameRe = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// ValidName reports whether a local part is acceptable: lowercase, the LUD-16
// character set, and `_` for the bare-domain NIP-05 name.
func ValidName(name string) bool {
	return name == "_" || nameRe.MatchString(name)
}

// Write stores the document atomically in dir.
func Write(dir string, d *Doc) error {
	d.GeneratedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, FileName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, FileName))
}

// Watcher reloads the document when its mtime changes.
type Watcher struct {
	path  string
	mu    sync.RWMutex
	doc   *Doc
	mtime time.Time
	size  int64
}

// NewWatcher loads the document once and returns a watcher; a missing file
// yields an empty document rather than an error so edge can start first.
func NewWatcher(dir string) *Watcher {
	w := &Watcher{path: filepath.Join(dir, FileName), doc: &Doc{}}
	_ = w.Reload()
	return w
}

// Reload re-reads the file if it changed.
func (w *Watcher) Reload() error {
	st, err := os.Stat(w.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	w.mu.RLock()
	same := st.ModTime().Equal(w.mtime) && st.Size() == w.size
	w.mu.RUnlock()
	if same {
		return nil
	}
	raw, err := os.ReadFile(w.path)
	if err != nil {
		return err
	}
	var d Doc
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("parse %s: %w", w.path, err)
	}
	d.normalize()
	w.mu.Lock()
	w.doc, w.mtime, w.size = &d, st.ModTime(), st.Size()
	w.mu.Unlock()
	return nil
}

// normalize lowercases what is compared, and reads a document written before
// identities had domains of their own as what it meant: one domain, and
// every identity on it. (Core rewrites the document when it starts; this
// covers the moment before it has.)
func (d *Doc) normalize() {
	d.Domain = strings.ToLower(d.Domain)
	for i := range d.Domains {
		d.Domains[i] = strings.ToLower(d.Domains[i])
	}
	if len(d.Domains) == 0 && d.Domain != "" {
		d.Domains = []string{d.Domain}
	}
	for i := range d.Identities {
		e := &d.Identities[i]
		e.Name = strings.ToLower(e.Name)
		e.Domain = strings.ToLower(e.Domain)
		if e.Domain == "" {
			e.Domain = d.Domain
		}
		if e.BaseURL == "" && e.Domain != "" {
			if e.Domain == d.Domain && d.BaseURL != "" {
				e.BaseURL = d.BaseURL
			} else {
				e.BaseURL = "https://" + e.Domain
			}
		}
		e.BaseURL = strings.TrimRight(e.BaseURL, "/")
	}
}

// Doc returns the current document (never nil).
func (w *Watcher) Doc() *Doc {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.doc
}

// Run polls for changes until ctx is done.
func (w *Watcher) Run(stop <-chan struct{}, every time.Duration, onErr func(error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := w.Reload(); err != nil && onErr != nil {
				onErr(err)
			}
		}
	}
}
