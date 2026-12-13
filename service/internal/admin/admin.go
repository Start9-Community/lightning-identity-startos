// Package admin is the operator UI core serves on the LAN-only interface:
// identities, NWC connections, recent invoices and the node/guard status.
// It is server-rendered HTML behind a password session; nothing here is
// reachable from the public interface.
package admin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/httpx"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/numfmt"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/pw"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

// iconSVG is the package icon, shown in the header and as the favicon. It is
// a copy of icon.svg at the repository root (go:embed cannot reach outside
// the module); a test fails if the two differ.
//
//go:embed static/icon.svg
var iconSVG []byte

func sats(n int64) string {
	if n == 1 {
		return "1 sat"
	}
	return numfmt.GroupDigits(n) + " sats"
}

// exactSats writes an amount of millisats in sats without rounding it away:
// "12 sats", "0.001 sats".
func exactSats(msat int64) string {
	if msat%1000 == 0 {
		return sats(msat / 1000)
	}
	frac := strings.TrimRight(fmt.Sprintf("%03d", msat%1000), "0")
	return numfmt.GroupDigits(msat/1000) + "." + frac + " sats"
}

// signedSats is sats for an amount that may be negative (a balance after a
// debit).
func signedSats(n int64) string {
	if n < 0 {
		return "−" + sats(-n)
	}
	return sats(n)
}

// liquidityView is the guard's channel summary as the dashboard shows it.
type liquidityView struct {
	Known bool   // the guard reported one
	Error string // it could not read the channels

	Channels int `json:"channels"`
	Active   int `json:"active"`
	Offline  int

	CanSendMsat        int64 `json:"can_send_msat"`
	CanReceiveMsat     int64 `json:"can_receive_msat"`
	LargestSendMsat    int64 `json:"largest_send_msat"`
	LargestReceiveMsat int64 `json:"largest_receive_msat"`
	OfflineSendMsat    int64 `json:"offline_send_msat"`
	UnsettledMsat      int64 `json:"unsettled_msat"`

	List []struct {
		Peer           string `json:"peer"`   // alias; "" when the node has none on record
		Pubkey         string `json:"pubkey"` // node key, hex
		Active         bool   `json:"active"`
		Unannounced    bool   `json:"unannounced"`
		CanSendMsat    int64  `json:"can_send_msat"`
		CanReceiveMsat int64  `json:"can_receive_msat"`
	} `json:"list"`

	// ShortMsat is how much of the identities' balances the node could not
	// pay out right now: balances minus what it can send, when positive.
	ShortMsat int64
}

// newLiquidityView reads the "liquidity" part of the guard's status and
// compares it with what the identities hold.
func newLiquidityView(guard map[string]any, balancesMsat int64) liquidityView {
	var v liquidityView
	raw, ok := guard["liquidity"]
	if !ok || raw == nil {
		return v
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return v
	}
	var wire struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &wire)
	if err := json.Unmarshal(b, &v); err != nil {
		return liquidityView{}
	}
	v.Known, v.Error = true, wire.Error
	v.Offline = v.Channels - v.Active
	if balancesMsat > v.CanSendMsat {
		v.ShortMsat = balancesMsat - v.CanSendMsat
	}
	return v
}

const (
	sessionCookie = "li_session"
	sessionTTL    = 12 * time.Hour
)

// Options configures the admin server.
type Options struct {
	Core         *core.Service
	NWC          *nwc.Service
	PasswordHash string // scrypt hash from the package store; "" disables login
	Log          *slog.Logger
}

// Server is the admin HTTP handler.
type Server struct {
	o         Options
	mux       *http.ServeMux
	tmpl      *template.Template
	login     *httpx.Limiter
	hashSlots chan struct{}

	mu       sync.Mutex
	sessions map[string]time.Time
	flashes  map[string]flash // one-shot results keyed by session token
}

type flash struct {
	Title, Message, Secret string
	QR                     template.URL // a data: URI html/template would otherwise refuse
	Error                  bool
}

// New builds the handler.
func New(o Options) (*Server, error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	funcs := template.FuncMap{
		"msat": func(v int64) string {
			if v < 0 {
				return "−" + sats(-v/1000)
			}
			return sats(v / 1000)
		},
		// received is what a settled invoice was credited, when that is not
		// the amount it asked for; "" otherwise, and when no record of it
		// was kept. To the millisat: the case that matters is a tiny one.
		"received": func(inv *store.Invoice) string {
			if inv.State != store.InvoiceSettled || inv.AmtPaidMsat <= 0 || inv.AmtPaidMsat == inv.AmountMsat {
				return ""
			}
			return exactSats(inv.AmtPaidMsat)
		},
		"exactsats": exactSats,
		"smsat": func(v int64) string { // signed, for adjustments and positions
			if v < 0 {
				return "−" + sats(-v/1000)
			}
			return "+" + sats(v/1000)
		},
		"div1000":           func(v int64) int64 { return v / amount.MsatsPerSat },
		"div60":             func(v int64) int64 { return v / 60 },
		"pct":               func(ppm int64) string { return strconv.FormatFloat(float64(ppm)/ppmPerPercent, 'f', -1, 64) },
		"minPaySats":        func() int64 { return minPaySats },
		"maxPaySats":        func() int64 { return maxPaySats },
		"maxCommentAllowed": func() int { return lnurl.MaxCommentAllowed },
		"maxSupplySats":     func() int64 { return amount.SupplySats },
		"maxConnectionDays": func() int { return maxConnectionDays },
		"minExpiryMinutes":  func() int64 { return minExpiryMinutes },
		"maxExpiryMinutes":  func() int64 { return maxExpiryMinutes },
		"maxFeePercent":     func() float64 { return maxFeePercent },
		"maxFeeFloorSats":   func() int64 { return maxFeeFloorSats },
		"int64": func(v any) int64 {
			switch n := v.(type) {
			case float64:
				return int64(n)
			case int64:
				return n
			case int:
				return int64(n)
			case json.Number:
				i, _ := n.Int64()
				return i
			}
			return 0
		},
		"ago": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			d := time.Since(t)
			switch {
			case d < time.Minute:
				return "just now"
			case d < time.Hour:
				return fmt.Sprintf("%dm ago", int(d.Minutes()))
			case d < 48*time.Hour:
				return fmt.Sprintf("%dh ago", int(d.Hours()))
			default:
				return t.Format("2006-01-02")
			}
		},
		"short": func(s string) string {
			if len(s) > 16 {
				return s[:8] + "…" + s[len(s)-8:]
			}
			return s
		},
		"join": strings.Join,
		// dict builds the argument of a sub-template from key, value pairs.
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, errors.New("dict needs key, value pairs")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, errors.New("dict keys are strings")
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
		"npub": func(hexPK string) string {
			if n, err := encodeNpub(hexPK); err == nil {
				return n
			}
			return hexPK
		},
	}
	tmpl, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Server{
		o: o, mux: http.NewServeMux(), tmpl: tmpl,
		login: httpx.NewLimiter(10, 10), hashSlots: make(chan struct{}, 2),
		sessions: map[string]time.Time{}, flashes: map[string]flash{},
	}
	s.mux.HandleFunc("GET /login", s.loginPage)
	s.mux.HandleFunc("POST /login", s.loginPost)
	s.mux.HandleFunc("POST /logout", s.auth(s.logout))
	s.mux.HandleFunc("GET /", s.auth(s.dashboard))
	s.mux.HandleFunc("GET /system", s.auth(s.system))
	s.mux.HandleFunc("GET /identities/new", s.auth(s.identityNew))
	s.mux.HandleFunc("POST /identities", s.auth(s.identityCreate))
	s.mux.HandleFunc("GET /identities/{id}", s.auth(s.identityPage))
	s.mux.HandleFunc("POST /identities/{id}/update", s.auth(s.identityUpdate))
	s.mux.HandleFunc("POST /identities/{id}/delete", s.auth(s.identityDelete))
	s.mux.HandleFunc("POST /identities/{id}/rotate-zap", s.auth(s.identityRotateZap))
	s.mux.HandleFunc("POST /identities/{id}/rotate-nwc", s.auth(s.identityRotateNWC))
	s.mux.HandleFunc("POST /identities/{id}/adjust", s.auth(s.identityAdjust))
	s.mux.HandleFunc("POST /identities/{id}/connections", s.auth(s.connectionCreate))
	s.mux.HandleFunc("POST /connections/{id}/revoke", s.auth(s.connectionRevoke))
	s.mux.HandleFunc("POST /settings", s.auth(s.settingsUpdate))
	s.mux.HandleFunc("POST /sending/lower-caps", s.auth(s.sendingLowerCaps))
	s.mux.HandleFunc("POST /sending/disable", s.auth(s.sendingDisable))
	s.mux.HandleFunc("GET /health", s.health)
	// The icon is public (the login page shows it) and the same for
	// everyone, so unlike every page it may be cached.
	s.mux.HandleFunc("GET /icon.svg", s.icon)
	s.mux.HandleFunc("GET /favicon.ico", s.icon)
	return s, nil
}

// ServeHTTP adds headers and routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'")
	s.mux.ServeHTTP(w, r)
}

// ---- sessions ----

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.o.PasswordHash == "" {
			s.render(w, "login.html", map[string]any{"NoPassword": true, "HideLogout": true})
			return
		}
		if !s.validSession(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost {
			if !sameOrigin(r) {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			if err := r.ParseForm(); err != nil {
				http.Error(w, "could not read the form", http.StatusBadRequest)
				return
			}
		}
		next(w, r)
	}
}

func sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "same-origin" || sfs == "none"
	}
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	if src == "" {
		return false
	}
	u, err := url.Parse(src)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (s *Server) validSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.sessions, c.Value)
		return false
	}
	return true
}

func (s *Server) sessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// StartOS terminates browser TLS and sets X-Forwarded-Proto.
func writeSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	secure := r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, "login.html", map[string]any{"NoPassword": s.o.PasswordHash == "", "HideLogout": true})
}

// Bounds concurrent scrypt work independently of client address.
func (s *Server) checkPassword(password string) (match, busy bool) {
	select {
	case s.hashSlots <- struct{}{}:
		defer func() { <-s.hashSlots }()
		return s.o.PasswordHash != "" && pw.Verify(s.o.PasswordHash, password), false
	default:
		return false, true
	}
}

func (s *Server) loginPost(w http.ResponseWriter, r *http.Request) {
	if !s.login.Allow(httpx.ClientIP(r)) {
		time.Sleep(2 * time.Second)
		s.render(w, "login.html", map[string]any{"Error": "Too many attempts. Wait a minute and try again.", "HideLogout": true})
		return
	}
	match, busy := s.checkPassword(r.FormValue("password"))
	if busy {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Sign-in is busy. Try again shortly.", http.StatusServiceUnavailable)
		return
	}
	if !match {
		time.Sleep(500 * time.Millisecond)
		s.render(w, "login.html", map[string]any{"Error": "Wrong password.", "HideLogout": true})
		return
	}
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	token := hex.EncodeToString(tok)
	s.mu.Lock()
	for k, exp := range s.sessions {
		if time.Now().After(exp) {
			delete(s.sessions, k)
		}
	}
	s.sessions[token] = time.Now().Add(sessionTTL)
	s.mu.Unlock()
	writeSessionCookie(w, r, token, int(sessionTTL.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	tok := s.sessionToken(r)
	s.mu.Lock()
	delete(s.sessions, tok)
	delete(s.flashes, tok)
	s.mu.Unlock()
	writeSessionCookie(w, r, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) setFlash(r *http.Request, f flash) {
	s.mu.Lock()
	s.flashes[s.sessionToken(r)] = f
	s.mu.Unlock()
}

func (s *Server) takeFlash(r *http.Request) *flash {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok := s.sessionToken(r)
	f, ok := s.flashes[tok]
	if !ok {
		return nil
	}
	delete(s.flashes, tok)
	return &f
}

func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		s.o.Log.Error("render", "template", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// totalAvailable is the sum of what every identity has available. Each is a
// number from stored rows and can be at either end of int64, so they are
// summed whole and the total stops at an end instead of wrapping past it.
func totalAvailable(balances map[string]store.Balance) int64 {
	var sum amount.Total
	for _, b := range balances {
		sum.Add(b.Available)
	}
	return sum.Int64()
}

// ---- pages ----

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	ids, _ := s.o.Core.Store().ListIdentities()
	balances := map[string]store.Balance{}
	for _, id := range ids {
		balances[id.ID], _ = s.o.Core.Balance(id.ID)
	}
	total := totalAvailable(balances)
	guard, gerr := s.o.Core.GuardStatus(ctx)
	info, ierr := s.o.Core.NodeInfo(ctx)
	data := map[string]any{
		"OnDashboard": true,
		"HasDomains":  len(s.o.Core.Domains()) != 0,
		"Identities":  ids,
		"Balances":    balances,
		"TotalMsat":   total,
		"Guard":       guard,
		"GuardErr":    errString(gerr),
		"Problems":    append(append(problems(guard, gerr, info, ierr), s.strandedIdentities(ids)...), s.awaitingProblem(guard, gerr)...),
		"Stranded":    s.strandedSet(ids),
		"Config":      s.o.Core.Config(),
		"Flash":       s.takeFlash(r),
		"Sending":     s.o.Core.SendingEnabled(),
		"Settings":    s.o.Core.Settings(),
		"Liquidity":   newLiquidityView(guard, total),
	}
	s.render(w, "dashboard.html", data)
}

// stranded reports whether an identity is on a domain this service does not
// answer for (any more): its address resolves nowhere until the domain is
// back on the Public interface or the identity is moved.
func (s *Server) stranded(id *store.Identity) bool {
	return id.Domain != "" && !s.o.Core.ServesDomain(id.Domain)
}

// strandedSet is the ids of the stranded identities, for the list.
func (s *Server) strandedSet(ids []*store.Identity) map[string]bool {
	out := map[string]bool{}
	for _, id := range ids {
		if s.stranded(id) {
			out[id.ID] = true
		}
	}
	return out
}

// strandedIdentities is one "Needs attention" line per domain that has
// identities and is not served.
func (s *Server) strandedIdentities(ids []*store.Identity) []string {
	count := map[string]int{}
	var order []string
	for _, id := range ids {
		if s.stranded(id) {
			if count[id.Domain] == 0 {
				order = append(order, id.Domain)
			}
			count[id.Domain]++
		}
	}
	var out []string
	for _, d := range order {
		n := "identities are"
		if count[d] == 1 {
			n = "identity is"
		}
		out = append(out, fmt.Sprintf("%d %s on %s, which is not a domain of this service: those addresses do not resolve. Add the domain back to the Public interface in StartOS, or move them to another domain.", count[d], n, d))
	}
	return out
}

// onlyDomain is the domain a new identity is put on when nothing was chosen:
// the service's one domain, when it has exactly one. With several there is
// no default, since an identity put on the wrong domain has the wrong
// address, and the form asks.
func (s *Server) onlyDomain() string {
	if d := s.o.Core.Domains(); len(d) == 1 {
		return d[0]
	}
	return ""
}

// domainChoices is what the identity form's domain select offers: every
// served domain, and the identity's own if it is on one that is not.
func (s *Server) domainChoices(id *store.Identity) []string {
	out := s.o.Core.Domains()
	if id != nil && s.stranded(id) {
		out = append(out, id.Domain)
	}
	return out
}

// system is where the plumbing is shown: the node, the guard and the
// credentials it bakes. The dashboard carries only what an operator acts on,
// and names anything here that is wrong (see problems).
func (s *Server) system(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	guard, gerr := s.o.Core.GuardStatus(ctx)
	info, ierr := s.o.Core.NodeInfo(ctx)
	var endpoints []endpointView
	for _, d := range s.o.Core.Domains() {
		endpoints = append(endpoints, endpointView{Domain: d, BaseURL: s.o.Core.BaseURLOn(d), RelayURL: s.o.Core.RelayOn(d)})
	}
	sys := newSystemView(guard)
	if gerr == nil {
		sys.Awaiting = s.awaiting(guard)
	}
	s.render(w, "system.html", map[string]any{
		"Endpoints": endpoints,
		"OnSystem":  true,
		"Sys":       sys,
		"GuardErr":  errString(gerr),
		"Node":      info,
		"NodeErr":   errString(ierr),
		"Config":    s.o.Core.Config(),
		"Flash":     s.takeFlash(r),
	})
}

// endpointView is one served domain as the System page shows it.
type endpointView struct {
	Domain   string
	BaseURL  string
	RelayURL string
}

// credentialView is one baked credential as the System page shows it.
type credentialView struct {
	Baked   bool
	Expires string // "2026-11-19 14:03 UTC", empty when not baked
	Methods []string
	Caveats []string
	RootKey string // the LND root key id it is baked under, in decimal
}

// systemView is the guard's status, typed. The status arrives as JSON over
// the guard socket, where a time that was never set is year 1, not absent.
type systemView struct {
	LNDState       string
	AdminOK        bool
	LastError      string
	Receive        credentialView
	SendingEnabled bool
	InFlight       []inFlightView
	// Watched are payments the operator released while the node's record
	// of them had not ended. They hold nothing; the guard still follows
	// them. Carried: some of InFlight are from before 0.2.0:0.
	Watched []inFlightView
	Carried bool
	// Unresolved are payments the guard held and cannot account for: the
	// node has no record of them. They stay counted as spent for a day.
	Unresolved []inFlightView
	// The two limits in force; zero when the guard's status gives none.
	MaxInFlight, PayWaitSeconds int
	// Awaiting are core's pending payments that the guard cannot answer
	// for (core.PaymentsAwaitingOperator).
	Awaiting []inFlightView
	// LastRelease is what became of the operator's last request to release
	// a payment, if there has been one since the guard started.
	LastRelease *releaseView
	// PaidAfterRelease: the node paid a payment after the operator had
	// released it.
	PaidAfterRelease *releaseView
}

// releaseView is the outcome of one release request.
type releaseView struct {
	Hash, At, Result string
	Released         bool
}

// inFlightView is one payment the guard has not seen the end of.
type inFlightView struct {
	Hash, Sats, Since string
	Carried           bool
}

func guardTime(guard map[string]any, key string) (time.Time, bool) {
	raw, _ := guard[key].(string)
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil || t.Year() < 2000 {
		return time.Time{}, false
	}
	return t, true
}

func guardStrings(guard map[string]any, key string) []string {
	list, _ := guard[key].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func newCredentialView(guard map[string]any, prefix string) credentialView {
	v := credentialView{Methods: guardStrings(guard, prefix+"_methods"), Caveats: guardStrings(guard, prefix+"_caveats")}
	v.RootKey, _ = guard[prefix+"_root_key_id"].(string)
	if t, ok := guardTime(guard, prefix+"_expires"); ok {
		v.Baked = true
		v.Expires = t.UTC().Format("2006-01-02 15:04 UTC")
	}
	return v
}

func newSystemView(guard map[string]any) systemView {
	v := systemView{Receive: newCredentialView(guard, "receive")}
	v.LNDState, _ = guard["lnd_state"].(string)
	v.AdminOK, _ = guard["admin_macaroon_ok"].(bool)
	v.LastError, _ = guard["last_error"].(string)
	v.SendingEnabled, _ = guard["sending_enabled"].(bool)
	most, _ := guard["max_payments_in_flight"].(float64)
	wait, _ := guard["pay_wait_seconds"].(float64)
	v.MaxInFlight, v.PayWaitSeconds = int(most), int(wait)
	// Payments the guard is making and has not seen the end of.
	list, _ := guard["payments_in_flight"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		hash, _ := m["payment_hash"].(string)
		msat, _ := m["msat"].(float64)
		p := inFlightView{Hash: hash, Sats: strconv.FormatInt(int64(msat)/1000, 10)}
		if at, _ := m["at"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				p.Since = t.UTC().Format("2006-01-02 15:04 UTC")
			}
		}
		if released, _ := m["released"].(bool); released {
			v.Watched = append(v.Watched, p)
			continue
		}
		p.Carried, _ = m["carried"].(bool)
		v.Carried = v.Carried || p.Carried
		v.InFlight = append(v.InFlight, p)
	}
	unresolved, _ := guard["payments_unresolved"].([]any)
	for _, e := range unresolved {
		m, _ := e.(map[string]any)
		hash, _ := m["payment_hash"].(string)
		msat, _ := m["msat"].(float64)
		p := inFlightView{Hash: hash, Sats: strconv.FormatInt(int64(msat)/1000, 10)}
		if at, _ := m["at"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				p.Since = t.UTC().Format("2006-01-02 15:04 UTC")
			}
		}
		v.Unresolved = append(v.Unresolved, p)
	}
	release := func(key string) *releaseView {
		last, _ := guard[key].(map[string]any)
		if last == nil {
			return nil
		}
		rv := &releaseView{}
		rv.Hash, _ = last["payment_hash"].(string)
		rv.Result, _ = last["result"].(string)
		rv.Released, _ = last["released"].(bool)
		if at, _ := last["at"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				rv.At = t.UTC().Format("2006-01-02 15:04 UTC")
			}
		}
		return rv
	}
	v.LastRelease, v.PaidAfterRelease = release("last_release"), release("paid_after_release")
	return v
}

// awaiting lists core's pending payments that the guard has no record of
// and that are older than its record, so that only the operator can say how
// they ended.
func (s *Server) awaiting(guard map[string]any) []inFlightView {
	// Those the guard is following, and those it lists itself as
	// unresolved, are shown where the guard's status puts them.
	following := map[string]bool{}
	for _, key := range []string{"payments_in_flight", "payments_unresolved"} {
		list, _ := guard[key].([]any)
		for _, e := range list {
			m, _ := e.(map[string]any)
			if h, _ := m["payment_hash"].(string); h != "" {
				following[h] = true
			}
		}
	}
	var out []inFlightView
	for _, p := range s.o.Core.PaymentsAwaitingOperator(following) {
		out = append(out, inFlightView{Hash: p.PaymentHash, Sats: strconv.FormatInt((p.AmountMsat+p.FeeLimitMsat)/1000, 10), Since: p.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")})
	}
	return out
}

// awaitingProblem names those payments on the dashboard.
func (s *Server) awaitingProblem(guard map[string]any, guardErr error) []string {
	if guardErr != nil {
		return nil
	}
	var out []string
	if list, _ := guard["payments_unresolved"].([]any); len(list) == 1 {
		out = append(out, "The guard cannot account for 1 payment: your node has no record of it. It is counted against the 24-hour cap for a day, and its amount stays held until you settle it with the Release Payment action in StartOS. The System page lists it.")
	} else if len(list) > 1 {
		out = append(out, "The guard cannot account for "+strconv.Itoa(len(list))+" payments: your node has no record of them. They are counted against the 24-hour cap for a day, and their amounts stay held until you settle them with the Release Payment action in StartOS. The System page lists them.")
	}
	switch n := len(s.awaiting(guard)); {
	case n == 1:
		out = append(out, "1 pending payment is older than the guard's record of payments, so the guard cannot say how it ended. Its amount stays held until you settle it with the Release Payment action in StartOS. The System page lists it.")
	case n > 1:
		out = append(out, strconv.Itoa(n)+" pending payments are older than the guard's record of payments, so the guard cannot say how they ended. Their amounts stay held until you settle them with the Release Payment action in StartOS. The System page lists them.")
	}
	return out
}

// problems lists, in plain sentences, whatever on the System page stops the
// service from doing its job. Moving the detail off the dashboard must not
// hide a fault, so each one is named there until it clears.
func problems(guard map[string]any, guardErr error, node *lnd.Info, nodeErr error) []string {
	var out []string
	if guardErr != nil {
		out = append(out, "The guard is not answering ("+guardErr.Error()+"). Credentials cannot be renewed and nothing can be sent.")
	} else {
		if e, _ := guard["last_error"].(string); e != "" {
			out = append(out, "The guard reports: "+e)
		}
		if _, baked := guardTime(guard, "receive_expires"); !baked {
			out = append(out, "There is no receive credential yet, so invoices cannot be created. The guard bakes one as soon as LND is unlocked and reachable.")
		}
	}
	if nodeErr != nil {
		out = append(out, "LND is not reachable ("+nodeErr.Error()+").")
	} else if node != nil && !node.SyncedToChain {
		out = append(out, "LND is not synced to the chain yet.")
	}
	return out
}

func (s *Server) icon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(iconSVG)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Server) identityNew(w http.ResponseWriter, r *http.Request) {
	s.render(w, "identity_form.html", map[string]any{"New": true, "Config": s.o.Core.Config(), "DomainChoices": s.domainChoices(nil), "Identity": &store.Identity{Domain: s.onlyDomain(), MinSendableMsat: 1000, MaxSendableMsat: 1_000_000_000, CommentAllowed: 255, NIP05Enabled: true}})
}

func parseIdentityForm(r *http.Request, id *store.Identity) error {
	id.Name = strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	// The form always sends the domain; a request without one leaves the
	// identity where it is.
	if d := strings.ToLower(strings.TrimSpace(r.FormValue("domain"))); d != "" {
		id.Domain = d
	}
	id.DisplayName = strings.TrimSpace(r.FormValue("display_name"))
	pk := strings.ToLower(strings.TrimSpace(r.FormValue("user_pubkey")))
	if strings.HasPrefix(pk, "npub1") {
		h, err := decodeNpub(pk)
		if err != nil {
			return errors.New("that npub does not decode")
		}
		pk = h
	}
	if pk != "" && !nostr.IsValidPublicKey(pk) {
		return errors.New("Nostr pubkey must be an npub or 64 hex characters")
	}
	id.UserPubkey = pk
	id.NIP05Enabled = r.FormValue("nip05") == "on" && pk != ""
	minSat, minErr := formWhole(r, "min_sat", "the minimum payment accepted (sats)", minPaySats, maxPaySats)
	maxSat, maxErr := formWhole(r, "max_sat", "the maximum payment accepted (sats)", minPaySats, maxPaySats)
	if err := cmp.Or(minErr, maxErr); err != nil {
		return err
	}
	id.MinSendableMsat, id.MaxSendableMsat = minSat*amount.MsatsPerSat, maxSat*amount.MsatsPerSat
	if err := lnurl.CheckBounds(id.MinSendableMsat, id.MaxSendableMsat); err != nil {
		return err
	}
	comment, err := formOptionalWhole(r, "comment_allowed", "the comment length allowed", lnurl.MaxCommentAllowed)
	if err != nil {
		return err
	}
	id.CommentAllowed = int(comment)
	id.Relays = nil
	for _, line := range strings.Split(r.FormValue("relays"), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			id.Relays = append(id.Relays, l)
		}
	}
	id.NWCRelay = strings.TrimSpace(r.FormValue("nwc_relay"))
	id.Disabled = r.FormValue("disabled") == "on"
	return nil
}

func (s *Server) identityCreate(w http.ResponseWriter, r *http.Request) {
	tmp := store.Identity{Domain: s.onlyDomain()}
	if err := parseIdentityForm(r, &tmp); err != nil {
		s.render(w, "identity_form.html", map[string]any{"New": true, "Config": s.o.Core.Config(), "DomainChoices": s.domainChoices(nil), "Identity": &tmp, "Error": err.Error()})
		return
	}
	id, err := s.o.Core.NewIdentity(tmp.Domain, tmp.Name, tmp.DisplayName, tmp.UserPubkey, tmp.NIP05Enabled, tmp.MinSendableMsat, tmp.MaxSendableMsat, tmp.CommentAllowed, tmp.Relays, tmp.NWCRelay)
	if err != nil {
		s.render(w, "identity_form.html", map[string]any{"New": true, "Config": s.o.Core.Config(), "DomainChoices": s.domainChoices(nil), "Identity": &tmp, "Error": err.Error()})
		return
	}
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) identityPage(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	conns, _ := s.o.Core.Store().ListConnections(id.ID)
	invs, _ := s.o.Core.Store().ListInvoices(id.ID, 0, 25)
	short, _ := s.o.Core.Store().InvoicesSettledShort(id.ID, 100)
	pays, _ := s.o.Core.Store().ListPayments(id.ID, 0, 25)
	adjs, _ := s.o.Core.Store().ListAdjustments(id.ID, 0, 25)
	bal, _ := s.o.Core.Balance(id.ID)
	s.render(w, "identity.html", map[string]any{
		"Identity":      id,
		"Connections":   conns,
		"Invoices":      invs,
		"SettledShort":  short,
		"Payments":      pays,
		"Adjustments":   adjs,
		"Balance":       bal,
		"Address":       id.Address(),
		"Stranded":      s.stranded(id),
		"BaseURL":       s.o.Core.BaseURLOn(id.Domain),
		"DomainChoices": s.domainChoices(id),
		"Flash":         s.takeFlash(r),
		"Methods":       nwc.ReadMethods,
		"Sending":       s.o.Core.SendingEnabled(),
		"Config":        s.o.Core.Config(),
	})
}

func (s *Server) identityUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// One err for both steps. (This used to declare a second one inside the
	// if, so a refused change was reported as "Saved".)
	was := id.Address()
	err = parseIdentityForm(r, id)
	if err == nil {
		err = s.o.Core.UpdateIdentity(id)
	}
	switch {
	case err != nil:
		s.setFlash(r, flash{Title: "Not saved", Message: err.Error(), Error: true})
	case id.Address() != was:
		s.setFlash(r, flash{Title: "Moved to " + id.Address(), Message: was + " no longer resolves. Apps already connected keep working while the old domain still points at this service; new connection strings name the new one."})
	default:
		s.setFlash(r, flash{Title: "Saved", Message: "Identity updated."})
	}
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) identityDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.o.Core.DeleteIdentity(r.PathValue("id")); err != nil {
		s.setFlash(r, flash{Title: "Not deleted", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/identities/"+r.PathValue("id"), http.StatusSeeOther)
		return
	}
	s.setFlash(r, flash{Title: "Deleted", Message: "The identity and its address are gone; its NWC connections are revoked."})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) identityAdjust(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sat, err := formWhole(r, "amount_sat", "the adjustment amount (sats)", 1, amount.SupplySats)
	if err != nil {
		s.setFlash(r, flash{Title: "Not adjusted", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
		return
	}
	msat := sat * amount.MsatsPerSat
	verb := "credited"
	if r.FormValue("direction") == "debit" {
		msat, verb = -msat, "debited"
	}
	if _, err := s.o.Core.Adjust(id, msat, r.FormValue("note")); err != nil {
		s.setFlash(r, flash{Title: "Not adjusted", Message: err.Error(), Error: true})
	} else {
		bal, _ := s.o.Core.Balance(id.ID)
		s.setFlash(r, flash{Title: "Balance " + verb, Message: fmt.Sprintf("%s %s. The identity's balance is now %s. Nothing moved on the node.", sats(sat), verb, signedSats(bal.Available/1000))})
	}
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) identityRotateZap(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.o.Core.RotateZapKey(id); err != nil {
		s.setFlash(r, flash{Title: "Not rotated", Message: err.Error(), Error: true})
	} else {
		s.setFlash(r, flash{Title: "Zap key rotated", Message: "New receipts are signed by the new key; the LNURL document now advertises it."})
	}
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) identityRotateNWC(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.o.Core.RotateNWCKey(id); err != nil {
		s.setFlash(r, flash{Title: "Not rotated", Message: err.Error(), Error: true})
	} else {
		s.setFlash(r, flash{Title: "Wallet service key rotated", Message: "Every connection of this identity was revoked; create new ones."})
	}
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) connectionCreate(w http.ResponseWriter, r *http.Request) {
	id, err := s.o.Core.Store().GetIdentity(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	relayURL := s.o.Core.NWCRelayFor(id)
	if id.NWCRelay == "" && s.stranded(id) {
		s.setFlash(r, flash{Title: "No relay to connect through", Message: id.Domain + " is not a domain of this service, so an app could not reach the relay a connection string would name. Add the domain back to the Public interface in StartOS, move this identity to another domain, or give it its own NWC relay.", Error: true})
		http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
		return
	}
	if relayURL == "" {
		s.setFlash(r, flash{Title: "No relay URL", Message: "This identity has no domain yet. Choose one under Settings below (or give the identity its own NWC relay); the connection string needs the relay address.", Error: true})
		http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
		return
	}
	label := strings.TrimSpace(r.FormValue("label"))
	if label == "" {
		label = "connection " + time.Now().Format("2006-01-02 15:04")
	}
	var methods []string
	for _, m := range nwc.AllMethods() {
		if r.FormValue("m_"+m) == "on" {
			methods = append(methods, m)
		}
	}
	if len(methods) == 0 {
		methods = []string{"get_info", "make_invoice", "lookup_invoice", "list_transactions"}
	}
	budgetSat, budgetErr := formOptionalWhole(r, "budget_sat", "the budget (sats)", amount.SupplySats)
	maxPaySat, maxPayErr := formOptionalWhole(r, "max_pay_sat", "the per-payment limit (sats)", amount.SupplySats)
	days, daysErr := formOptionalWhole(r, "expires_days", "the number of days until it expires", maxConnectionDays)
	if err := cmp.Or(budgetErr, maxPayErr, daysErr); err != nil {
		s.setFlash(r, flash{Title: "Connection not created", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
		return
	}
	period := r.FormValue("budget_period")
	switch period {
	case store.PeriodDaily, store.PeriodWeekly, store.PeriodMonthly, store.PeriodYearly, store.PeriodNever:
	default:
		period = store.PeriodMonthly
	}
	clientSK := nostr.GeneratePrivateKey()
	clientPK, _ := nostr.GetPublicKey(clientSK)
	conn := &store.Connection{
		ID:           newID(),
		IdentityID:   id.ID,
		Label:        label,
		ClientPubkey: clientPK,
		Methods:      methods,
		Notify:       r.FormValue("notify") == "on",
		BudgetMsat:   budgetSat * amount.MsatsPerSat,
		BudgetPeriod: period,
		MaxPayMsat:   maxPaySat * amount.MsatsPerSat,
		CreatedAt:    time.Now().UTC(),
	}
	if days > 0 {
		t := time.Now().Add(time.Duration(days) * 24 * time.Hour).UTC()
		conn.ExpiresAt = &t
	}
	if err := s.o.Core.Store().PutConnection(conn); err != nil {
		s.setFlash(r, flash{Title: "Not created", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
		return
	}
	s.o.Core.PublishIdentities()
	uri := nwc.ConnectionURI(id.NWCPubkey, clientSK, relayURL, id.Address())
	png, _ := qrcode.Encode(uri, qrcode.Medium, 256)
	s.setFlash(r, flash{
		Title:   "Connection created: " + label,
		Message: "Scan or paste this into the app now. It is shown once and never stored here.",
		Secret:  uri,
		QR:      template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png)),
	})
	http.Redirect(w, r, "/identities/"+id.ID, http.StatusSeeOther)
}

func (s *Server) connectionRevoke(w http.ResponseWriter, r *http.Request) {
	conn, err := s.o.Core.Store().GetConnection(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.o.Core.RevokeConnection(conn.ID); err == nil {
		s.setFlash(r, flash{Title: "Revoked", Message: "The app can no longer use this connection."})
	} else {
		s.setFlash(r, flash{Title: "Not revoked", Message: err.Error(), Error: true})
	}
	http.Redirect(w, r, "/identities/"+conn.IdentityID, http.StatusSeeOther)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	_, err := s.o.Core.NodeInfo(ctx)
	httpx.JSON(w, http.StatusOK, map[string]any{"ok": true, "node": err == nil})
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Server) settingsUpdate(w http.ResponseWriter, r *http.Request) {
	minutes, expiryErr := formWhole(r, "expiry_minutes", "invoice expiry (minutes)", minExpiryMinutes, maxExpiryMinutes)
	minSat, floorErr := formWhole(r, "fee_min_sat", "the minimum fee limit (sats)", 0, maxFeeFloorSats)
	pct, percentErr := strconv.ParseFloat(strings.TrimSpace(r.PostFormValue("fee_percent")), 64)
	if percentErr != nil || math.IsNaN(pct) || pct < 0 || pct > maxFeePercent {
		percentErr = fmt.Errorf("the fee limit must be between 0 and %g percent", maxFeePercent)
	}
	if err := cmp.Or(expiryErr, percentErr, floorErr); err != nil {
		s.setFlash(r, flash{Title: "Settings not saved", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	st := store.Settings{
		RouteHints:           r.FormValue("route_hints") == "on",
		SelfPay:              r.FormValue("self_pay") == "on",
		InvoiceExpirySeconds: minutes * 60,
		FeeLimitPPM:          int64(math.Round(pct * ppmPerPercent)),
		FeeLimitMinMsat:      minSat * amount.MsatsPerSat,
	}
	if err := s.o.Core.UpdateSettings(st); err != nil {
		s.setFlash(r, flash{Title: "Settings not saved", Message: err.Error(), Error: true})
	} else {
		s.setFlash(r, flash{Title: "Settings saved", Message: "New invoices and payments use them at once; no restart."})
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) sendingLowerCaps(w http.ResponseWriter, r *http.Request) {
	maxPay, payErr := formWhole(r, "max_pay_sat", "the per-payment cap (sats)", 0, amount.SupplySats)
	max24, dailyErr := formWhole(r, "max_24h_sat", "the 24-hour cap (sats)", 0, amount.SupplySats)
	if err := cmp.Or(payErr, dailyErr); err != nil {
		s.setFlash(r, flash{Title: "Caps not changed", Message: err.Error(), Error: true})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.o.Core.LowerCaps(ctx, maxPay*amount.MsatsPerSat, max24*amount.MsatsPerSat); err != nil {
		s.setFlash(r, flash{Title: "Caps not changed", Message: err.Error(), Error: true})
	} else {
		s.setFlash(r, flash{Title: "Caps lowered", Message: "The guard now enforces the new limits."})
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) sendingDisable(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.o.Core.DisableSending(ctx); err != nil {
		s.setFlash(r, flash{Title: "Not disabled", Message: err.Error(), Error: true})
	} else {
		s.setFlash(r, flash{Title: "Sending disabled", Message: "The guard pays nothing now. Payments already in flight run to their end. Re-enable sending with the Authorize Sending action in StartOS."})
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
