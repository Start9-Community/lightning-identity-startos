// Package edge is the public HTTP process: LNURL-pay, Lightning Address,
// NIP-05, the embedded relay and an optional static site. It holds no
// credentials; the only privileged thing it can do is ask core for an invoice
// over a unix socket with a fixed, bounded schema.
package edge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fiatjaf/khatru"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/httpx"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/site"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/zap"
)

// Options configures the edge server.
type Options struct {
	Identities *identity.Watcher
	Core       *ipc.Client
	Relay      *khatru.Relay
	// SitesDir holds the optional static sites, one folder per domain:
	// SitesDir/<domain>/index.html is that domain's landing page.
	SitesDir string
	// SharedSites are the domains whose site is a folder on a shared
	// volume. Such a domain's site is that folder and never the one in
	// SitesDir, also while the volume is away.
	SharedSites map[string]site.Shared
	Log         *slog.Logger
	// Rate limits: per-identity invoice requests and per-client requests
	// (the bucket holds one minute's worth, so that is also the burst).
	InvoicesPerMinute int
	RequestsPerMinute int
}

// DefaultRequestsPerMinute is the per-client limit. A browser needs about
// seven requests for a landing page and a wallet two or three to pay a
// Lightning Address. The first value, 120 a minute with a burst of 240, let
// a scanner make 150 requests in 27 seconds without ever being refused.
const DefaultRequestsPerMinute = 60

// healthTTL is how long a core health answer is reused. /health is public,
// and each uncached answer is a call into core and on to LND.
const healthTTL = 10 * time.Second

// Server is the edge HTTP handler.
type Server struct {
	o       Options
	mux     *http.ServeMux
	perName *httpx.Limiter
	perIP   *httpx.Limiter
	noted   *httpx.Limiter // at most one "rate limited" log line a minute per client
	abuse   *missGuard

	healthMu sync.Mutex
	healthAt time.Time
	healthOK bool
}

// New wires the routes.
func New(o Options) *Server {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.InvoicesPerMinute <= 0 {
		o.InvoicesPerMinute = 60
	}
	if o.RequestsPerMinute <= 0 {
		o.RequestsPerMinute = DefaultRequestsPerMinute
	}
	s := &Server{
		o:       o,
		mux:     http.NewServeMux(),
		perName: httpx.NewLimiter(o.InvoicesPerMinute, o.InvoicesPerMinute),
		perIP:   httpx.NewLimiter(o.RequestsPerMinute, o.RequestsPerMinute),
		noted:   httpx.NewLimiter(1, 1),
		abuse:   newMissGuard(),
	}
	s.mux.HandleFunc("GET /.well-known/lnurlp/{name}", s.lnurlp)
	s.mux.HandleFunc("GET /lnurlp/{name}/callback", s.callback)
	s.mux.HandleFunc("GET /lnurlp/{name}/verify/{hash}", s.verify)
	s.mux.HandleFunc("GET /.well-known/nostr.json", s.nip05)
	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("/relay", s.relay)
	s.mux.HandleFunc("/relay/", s.relay)
	s.mux.HandleFunc("/", s.root)
	return s
}

// domainOf decides which served domain a request is for, from its Host
// header: what the client asked for, which the OS proxy passes on unchanged.
// (X-Forwarded-Host is not consulted. The OS proxy strips every
// client-supplied X-Forwarded-* header and sets only -For and -Proto, so it
// never arrives.) The header is the client's to set, and that is fine: every
// answer here is public, and each names its own domain, so a request that
// lies about its host learns what it could have asked honestly. "" means the
// request is for no domain this service has, when it has more than one (see
// identity.Doc.DomainFor).
func domainOf(doc *identity.Doc, r *http.Request) string {
	return doc.DomainFor(r.Host)
}

// logHost is the Host header for the access log, cut to a DNS name's length.
func logHost(r *http.Request) string {
	h := r.Host
	if len(h) > 253 {
		h = h[:253]
	}
	return h
}

// ServeHTTP applies the per-client limits and security headers, then routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r)
	key := httpx.RateKey(ip)
	local := httpx.FromThisHost(r)
	if !local {
		// A blocked scanner is refused before anything else and without a
		// log line: the block itself was logged, once.
		blocked, left, lifted := s.abuse.refuse(key)
		if lifted != nil {
			s.o.Log.Info("edge: block expired", "ip", ip, "refused", lifted.refused)
		}
		if blocked {
			w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if !s.perIP.Allow(key) {
			if s.noted.Allow(key) {
				s.o.Log.Warn("edge: rate limited", "ip", ip, "path", r.URL.Path, "note", "logged at most once a minute per address")
			}
			w.Header().Set("Retry-After", "5")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// One access-log line per request with the client address (rightmost
	// X-Forwarded-For, which the OS proxy sets; see README). WebSocket
	// upgrades on /relay are logged at upgrade time, with the hijacked
	// status left as 101.
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	s.mux.ServeHTTP(sw, r)
	if sw.hijacked {
		sw.status = http.StatusSwitchingProtocols
	}
	s.o.Log.Info("edge: request", "ip", ip, "host", logHost(r), "method", r.Method, "path", r.URL.Path, "status", sw.status, "ms", time.Since(start).Milliseconds(), "ua", r.UserAgent())
	if !local && isMiss(sw.status) && blockable(ip) && s.abuse.miss(key) {
		s.o.Log.Warn("edge: address blocked", "ip", ip, "why", "more than "+strconv.Itoa(MissesPerMinute)+" not-found requests in a minute", "minutes", int(BlockFor.Minutes()), "last_path", r.URL.Path)
	}
}

// statusWriter records the status code (and whether the connection was
// hijacked for a WebSocket) for the access log.
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	w.hijacked = true
	return hj.Hijack()
}

func cors(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
}

func (s *Server) lnurlp(w http.ResponseWriter, r *http.Request) {
	cors(w)
	doc := s.o.Identities.Doc()
	e := doc.Find(domainOf(doc, r), r.PathValue("name"))
	if e == nil {
		httpx.LNURLError(w, http.StatusNotFound, "unknown address")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=60")
	httpx.JSON(w, http.StatusOK, lnurl.BuildPayResponse(e))
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	cors(w)
	doc := s.o.Identities.Doc()
	name := strings.ToLower(r.PathValue("name"))
	e := doc.Find(domainOf(doc, r), name)
	if e == nil {
		httpx.LNURLError(w, http.StatusNotFound, "unknown address")
		return
	}
	// One budget per address: the same name on another domain is another
	// identity, and must not be starved by this one's traffic.
	if !s.perName.Allow(e.Address()) {
		httpx.LNURLError(w, http.StatusTooManyRequests, "too many invoice requests for this address, try again shortly")
		return
	}
	q := r.URL.Query()
	amount, err := strconv.ParseInt(q.Get("amount"), 10, 64)
	if err != nil {
		httpx.LNURLError(w, http.StatusBadRequest, "amount (msat) is required")
		return
	}
	if err := lnurl.ValidateAmount(e.MinMsat, e.MaxMsat, amount); err != nil {
		httpx.LNURLError(w, http.StatusBadRequest, err.Error())
		return
	}
	req := lnurl.CallbackRequest{Identity: name, Domain: e.Domain, AmountMsat: amount}
	if c := q.Get("comment"); c != "" {
		if err := lnurl.ValidateComment(e.CommentAllowed, c); err != nil {
			httpx.LNURLError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Comment = c
	}
	if pd := q.Get("payerdata"); pd != "" {
		clean, err := lnurl.ValidatePayerData(pd)
		if err != nil {
			httpx.LNURLError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.PayerData = clean
	}
	if zr := q.Get("nostr"); zr != "" {
		if e.ZapPubkey == "" {
			httpx.LNURLError(w, http.StatusBadRequest, "zaps are not enabled for this address")
			return
		}
		if len(zr) > lnurl.MaxZapRequest {
			httpx.LNURLError(w, http.StatusBadRequest, "zap request too large")
			return
		}
		zreq, err := zap.Validate(zr, amount)
		if err != nil {
			s.o.Log.Warn("zap request rejected", "address", e.Address(), "amount_msat", amount, "ip", httpx.ClientIP(r), "err", err)
			httpx.LNURLError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.o.Log.Info("nostr: zap request", "kind", zreq.Event.Kind, "id", zreq.Event.ID, "pubkey", zreq.Event.PubKey, "p", zreq.Recipient, "e", zreq.EventID, "address", e.Address(), "amount_msat", amount, "relays", zreq.Relays, "ip", httpx.ClientIP(r))
		req.ZapRequest = zr
	}
	var res struct {
		PR          string `json:"pr"`
		PaymentHash string `json:"payment_hash"`
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.o.Core.Call(ctx, "create_invoice", req, &res); err != nil {
		var re *ipc.RemoteError
		if errors.As(err, &re) {
			httpx.LNURLError(w, http.StatusBadGateway, re.Msg)
		} else {
			s.o.Log.Warn("edge: core unavailable", "err", err)
			httpx.LNURLError(w, http.StatusServiceUnavailable, "the node is not available right now")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, lnurl.CallbackResponse{
		PR:     res.PR,
		Routes: []string{},
		Verify: strings.TrimRight(e.BaseURL, "/") + "/lnurlp/" + name + "/verify/" + res.PaymentHash,
	})
}

func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	cors(w)
	hash := strings.ToLower(r.PathValue("hash"))
	if len(hash) != 64 {
		httpx.LNURLError(w, http.StatusBadRequest, "bad payment hash")
		return
	}
	// Whose invoice it is, core decides, not the document: the document
	// lists the identities that take payments now, and an invoice outlives
	// that (its identity may since have been disabled, or moved). What is
	// settled here is which domain the request is for and that the name
	// could be one, so that core is never asked about a string a stranger
	// made up at any length.
	doc := s.o.Identities.Doc()
	domain := domainOf(doc, r)
	name := strings.ToLower(r.PathValue("name"))
	if domain == "" || !identity.ValidName(name) {
		httpx.LNURLError(w, http.StatusNotFound, "unknown invoice")
		return
	}
	var res lnurl.VerifyResponse
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.o.Core.Call(ctx, "verify_invoice", map[string]string{"payment_hash": hash, "identity": name, "domain": domain}, &res); err != nil {
		httpx.LNURLError(w, http.StatusNotFound, "unknown invoice")
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (s *Server) nip05(w http.ResponseWriter, r *http.Request) {
	cors(w)
	doc := s.o.Identities.Doc()
	names := map[string]string{}
	want := strings.ToLower(r.URL.Query().Get("name"))
	// NIP-05 names belong to the domain they are asked of: a name verified
	// on one domain says nothing about the same name on another.
	domain := domainOf(doc, r)
	for _, e := range doc.Identities {
		if !e.NIP05 || e.UserPubkey == "" || domain == "" || e.Domain != domain {
			continue
		}
		if want != "" && e.Name != want {
			continue
		}
		names[e.Name] = e.UserPubkey
	}
	// No "relays" hint on purpose: NIP-05's hint says where the user's own
	// events live, and this service's relay is not that — it holds zap
	// receipts and NWC traffic only. Wallet apps learn the NWC relay from
	// the connection string.
	out := map[string]any{"names": names}
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.JSON(w, http.StatusOK, out)
}

// health answers whether the service can do its job: 200 {"ok":true} when
// core (and through it LND) answers, 503 {"ok":false} when it does not. It
// says nothing else. This endpoint is on the public interface, so it tells
// a stranger neither how many identities there are nor how long the service
// has been up, and however often it is asked, core is asked at most once
// per healthTTL.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if s.coreHealthy() {
		httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	httpx.JSON(w, http.StatusServiceUnavailable, map[string]bool{"ok": false})
}

// coreHealthy returns core's status, asking it only when the last answer is
// older than healthTTL. The lock is held across the call on purpose: a
// burst of requests waits for one answer instead of each making its own.
func (s *Server) coreHealthy() bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if !s.healthAt.IsZero() && time.Since(s.healthAt) < healthTTL {
		return s.healthOK
	}
	var st struct {
		OK bool `json:"ok"`
	}
	// Not the request's context: a caller that hangs up must not leave a
	// false "unhealthy" behind for the next ten seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s.healthOK = s.o.Core.Call(ctx, "status", nil, &st) == nil && st.OK
	s.healthAt = time.Now()
	return s.healthOK
}

func (s *Server) relay(w http.ResponseWriter, r *http.Request) {
	if s.o.Relay == nil {
		http.NotFound(w, r)
		return
	}
	// khatru answers the WebSocket upgrade and the NIP-11 document itself;
	// a plain browser GET gets a one-line explanation instead of a 404.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || strings.Contains(r.Header.Get("Accept"), "application/nostr+json") {
		s.o.Relay.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("This is a Nostr relay. Connect with a Nostr client over WebSocket.\n"))
}

func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	// Everything served from here is a document to read. (A file server
	// answers a POST with the file just the same, which is how a scanner's
	// POST / came back 200.)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Each domain has its own site folder, and a site is served while that
	// folder holds an index.html, which is checked on each request: the
	// Configure Sites action (or an operator with a file
	// manager, or whoever writes to a shared volume) changes the folders
	// while this runs, and a restart to notice would drop every wallet's
	// relay connection.
	if root := s.openSite(r); root != nil {
		defer root.Close()
		// Hidden files are never part of a site: not a .env or .git that
		// came along with the folder, not the installer's work folders.
		if !site.Served(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		// Every file is opened through the root, so neither a name in the
		// request nor a link in the folder reaches a file outside it.
		http.FileServer(noDirListing{http.FS(root.FS())}).ServeHTTP(w, r)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("Lightning addresses are served from this domain.\n"))
}

// openSite opens the site of the domain a request is for: the folder on a
// shared volume if the domain has one, else the folder named after the
// domain in SitesDir. nil when the request is for no domain of this service
// or that domain has no site now. The name is one of the served domains, and
// is checked again to be a DNS name before it becomes part of a path.
func (s *Server) openSite(r *http.Request) *os.Root {
	domain := domainOf(s.o.Identities.Doc(), r)
	if !identity.ValidDomain(domain) {
		return nil
	}
	var root *os.Root
	var err error
	if shared, ok := s.o.SharedSites[domain]; ok {
		root, err = shared.Open()
	} else if s.o.SitesDir != "" {
		root, err = site.Open(filepath.Join(s.o.SitesDir, domain))
	} else {
		return nil
	}
	if err != nil {
		return nil
	}
	return root
}

// noDirListing hides directory indexes from the static site, and answers
// "not found" for whatever cannot be opened: a file edge may not read and a
// link that leads out of the folder are not part of the site, and a visitor
// is told no more than that.
type noDirListing struct{ fs http.FileSystem }

func (n noDirListing) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, os.ErrNotExist
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, os.ErrNotExist
	}
	if st.IsDir() {
		idx, err := n.fs.Open(path.Join(name, "index.html"))
		if err != nil {
			f.Close()
			return nil, os.ErrNotExist
		}
		idx.Close()
	}
	return f, nil
}

// marshal is used by tests.
func marshal(v any) string { b, _ := json.Marshal(v); return string(b) }
