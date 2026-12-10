// Package core is the privileged-but-bounded process: it owns the identity
// table and keys, creates invoices with the receive credential the guard
// baked, publishes zap receipts and NWC traffic, and serves the admin UI on
// the LAN-only interface. It never sees admin.macaroon.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/httpx"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// Config is what core is told at start.
type Config struct {
	DataDir        string // /core
	CredentialsDir string // /credentials (read-only)
	IdentitiesDir  string // /identities (edge reads it read-only)
	GuardSocket    string
	EdgeSocket     string
	EdgeUIDs       []uint32
	LNDRestURL     string
	LNDCAFile      string
	// Domains is every domain the Public interface is reachable at, each as
	// the URL it is served at (https://domain) or as a bare name, which
	// means the same. An identity lives on exactly one; see Service.Domains.
	// No domain is special: there is no default and no primary.
	Domains []string
	// LegacyDomain is the one domain of an installation from before
	// identities had domains of their own (what Set Primary Domain chose).
	// It is used for one thing, once: identities that have no domain are
	// written down as being on it. It need not be served any more.
	LegacyDomain  string
	LocalRelayURL string // ws://127.0.0.1:8080/relay (same network namespace)
	DefaultRelays []string
	InvoiceExpiry time.Duration
	// InvoicePrivate adds route hints for private channels to every invoice
	// (LND's `private`). On by default: a node whose channels are all
	// unannounced is otherwise unpayable. Operator-configurable later (see
	// design §12, "Lightning settings").
	InvoicePrivate bool
	Log            *slog.Logger
}

// Service is the running core.
type Service struct {
	cfg    Config
	log    *slog.Logger
	store  *store.Store
	sealer *store.Sealer
	guard  *ipc.Client

	domains    []string          // every served domain, sorted by name
	domainBase map[string]string // domain -> where it is served (https://domain)

	// ReconcileEvery and StreamGrace as they were when the service was made.
	reconcileEvery, streamGrace time.Duration

	askMu   sync.Mutex
	askedAt time.Time // when the guard was last asked to check, see credentialRefused
	pub     *Publisher

	lndMu sync.Mutex

	sendingMu sync.Mutex
	sending   map[string]bool // payment hashes with a live PayInvoice

	lnd  *lnd.Client
	node *lnd.Info

	docMu sync.Mutex
	nwc   NWCNotifier // set by the NWC service to receive settle notifications

	// The settlement safety net (invoices.go).
	watchMu       sync.Mutex
	restartStream context.CancelFunc // ends the current invoice stream so it is reopened
	refreshEach   *httpx.Limiter     // per invoice
	refreshAll    *httpx.Limiter     // all invoices together
}

// NWCNotifier is what the NWC service exposes to core for settle events and
// configuration changes.
type NWCNotifier interface {
	InvoiceSettled(inv *store.Invoice)
	// PaymentSettled is called when a payment resolves after the wallet's
	// request was already answered ("still in flight").
	PaymentSettled(p *store.Payment)
	IdentitiesChanged()
}

// New opens the store and prepares the service.
func New(cfg Config) (*Service, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.InvoiceExpiry <= 0 {
		cfg.InvoiceExpiry = 15 * time.Minute
	}
	for _, d := range []string{cfg.DataDir, cfg.IdentitiesDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "core.db"))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	sealer, err := store.LoadOrCreateMasterKey(filepath.Join(cfg.DataDir, "master.key"))
	if err != nil {
		st.Close()
		return nil, err
	}
	s := &Service{
		cfg:    cfg,
		log:    cfg.Log,
		store:  st,
		sealer: sealer,
		guard:  &ipc.Client{Path: cfg.GuardSocket, Timeout: 5 * time.Second},
		pub:    NewPublisher(cfg.Log),

		refreshEach: httpx.NewLimiter(refreshEachPerMinute, 2),
		refreshAll:  httpx.NewLimiter(refreshPerMinute, 20),

		reconcileEvery: ReconcileEvery,
		streamGrace:    StreamGrace,
	}
	s.domains, s.domainBase = servedDomains(cfg)
	// A database from before identities had domains of their own: every
	// identity was on the service's one domain, so that is where each of
	// them is now written down to be, whether or not that domain is still
	// served (if it is not, they are stranded on it like any identity whose
	// domain has left, and the Admin UI says so). It does something once.
	if legacy := legacyDomain(cfg.LegacyDomain); legacy != "" {
		moved, skipped, err := st.AssignDomain(legacy)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("assign identities to %s: %w", legacy, err)
		}
		if moved > 0 {
			cfg.Log.Info("identities that had no domain of their own now belong to the domain this service had", "count", moved, "domain", legacy)
		}
		if skipped > 0 {
			cfg.Log.Warn("identities left without a domain: their names are taken on the domain this service had; choose a domain for them or delete them in the Admin UI", "count", skipped, "domain", legacy)
		}
	}
	if err := st.AssignInvoiceAddresses(); err != nil {
		st.Close()
		return nil, fmt.Errorf("assign invoice addresses: %w", err)
	}
	return s, nil
}

// Close releases the store.
func (s *Service) Close() { s.store.Close() }

// Store exposes the store to the admin and NWC packages.
func (s *Service) Store() *store.Store { return s.store }

// Sealer exposes the sealer.
func (s *Service) Sealer() *store.Sealer { return s.sealer }

// Publisher exposes the relay publisher.
func (s *Service) Publisher() *Publisher { return s.pub }

// Config exposes the configuration.
func (s *Service) Config() Config { return s.cfg }

// SetNWC registers the NWC service for settle notifications.
func (s *Service) SetNWC(n NWCNotifier) { s.nwc = n }

// legacyDomain reads Config.LegacyDomain, which may be a URL (it is what
// Set Primary Domain stored) or a bare name. "" if it names no domain.
func legacyDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return identity.NormalizeHost(u.Hostname())
}

// servedDomains reads the configuration into the domains this service
// answers for and where each is served, sorted by name. Lowercase, each
// once, and only names that are DNS names.
func servedDomains(cfg Config) (order []string, base map[string]string) {
	base = map[string]string{}
	add := func(raw string) {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil {
			return
		}
		d := identity.NormalizeHost(u.Hostname())
		if d == "" || base[d] != "" {
			return
		}
		base[d] = u.Scheme + "://" + strings.ToLower(u.Host)
		order = append(order, d)
	}
	for _, d := range cfg.Domains {
		add(d)
	}
	sort.Strings(order)
	return order, base
}

// Domains is every domain this service answers for, sorted by name.
func (s *Service) Domains() []string { return append([]string(nil), s.domains...) }

// ServesDomain reports whether domain is one of Domains.
func (s *Service) ServesDomain(domain string) bool { return s.domainBase[domain] != "" }

// BaseURLOn is where a domain is served: what the service was told for a
// domain it answers for, and https://<domain> for any other.
func (s *Service) BaseURLOn(domain string) string {
	if b := s.domainBase[domain]; b != "" {
		return b
	}
	if domain == "" {
		return ""
	}
	return "https://" + domain
}

// RelayOn is the embedded relay's public URL on a domain. The relay is one
// relay; every served domain reaches it.
func (s *Service) RelayOn(domain string) string {
	if domain == "" {
		return ""
	}
	base := s.BaseURLOn(domain)
	if rest, ok := strings.CutPrefix(base, "http://"); ok {
		return "ws://" + rest + "/relay"
	}
	return "wss://" + strings.TrimPrefix(base, "https://") + "/relay"
}

// OwnRelay reports whether a relay URL is the embedded relay under one of
// its public names.
func (s *Service) OwnRelay(relayURL string) bool {
	r := strings.TrimRight(strings.TrimSpace(relayURL), "/")
	if r == "" {
		return false
	}
	for _, d := range s.domains {
		if strings.EqualFold(r, strings.TrimRight(s.RelayOn(d), "/")) {
			return true
		}
	}
	return false
}

// ---- LND ----

// LND returns a client holding the current receive credential, reloading the
// macaroon file on every call so a renewal by the guard is picked up at once.
func (s *Service) LND() (*lnd.Client, error) {
	s.lndMu.Lock()
	defer s.lndMu.Unlock()
	path := filepath.Join(s.cfg.CredentialsDir, "recv.macaroon")
	if s.lnd == nil {
		c, err := lnd.New(s.cfg.LNDRestURL, s.cfg.LNDCAFile, "")
		if err != nil {
			return nil, err
		}
		c.OnRefused = s.credentialRefused
		s.lnd = c
	}
	if err := s.lnd.LoadMacaroon(path); err != nil {
		return nil, fmt.Errorf("receive credential not available yet: %w", err)
	}
	return s.lnd, nil
}

// NodeInfo returns the cached GetInfo, refreshing it when stale.
func (s *Service) NodeInfo(ctx context.Context) (*lnd.Info, error) {
	s.lndMu.Lock()
	cached := s.node
	s.lndMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	c, err := s.LND()
	if err != nil {
		return nil, err
	}
	info, err := c.GetInfo(ctx)
	if err != nil {
		return nil, err
	}
	s.lndMu.Lock()
	s.node = info
	s.lndMu.Unlock()
	return info, nil
}

func (s *Service) forgetNode() {
	s.lndMu.Lock()
	s.node = nil
	s.lndMu.Unlock()
}

// GuardStatus asks the guard how it is doing.
func (s *Service) GuardStatus(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := s.guard.Call(ctx, "status", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RequestRebake asks the guard to bake fresh credentials now.
func (s *Service) RequestRebake(ctx context.Context) error {
	return s.guard.Call(ctx, "rebake", nil, nil)
}

// GuardAskEvery is the least time between two requests to the guard made
// because LND refused a credential. A var so tests can shorten it.
var GuardAskEvery = 30 * time.Second

// credentialRefused is called when LND refuses one of core's credentials. A
// credential can stop working long before it expires: its root key deleted
// by hand, or every key regenerated by LND's Revoke Macaroons. The guard
// does not learn that by itself until its next hourly pass, and core is the
// one that has just been told, so core says so. The guard then checks what
// LND accepts and bakes again (or, if its own macaroon is the one refused,
// restarts to read the new one). It is a request to look, nothing more: it
// carries no claim the guard has to believe.
func (s *Service) credentialRefused(err error) {
	s.askMu.Lock()
	if time.Since(s.askedAt) < GuardAskEvery {
		s.askMu.Unlock()
		return
	}
	s.askedAt = time.Now()
	s.askMu.Unlock()
	s.log.Warn("LND refused a credential; asking the guard to check", "err", err)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.RequestRebake(ctx); err != nil {
			s.log.Warn("the guard could not be asked", "err", err)
		}
	}()
}

// ---- identities ----

// checkDomain is the rule for the domain an identity is put on: it has to be
// one this service answers for, or the address would resolve nowhere.
func (s *Service) checkDomain(domain string) error {
	if domain == "" {
		if len(s.domains) == 0 {
			return errors.New("this service has no public domain yet; add one to the Public interface in StartOS first")
		}
		return errors.New("choose the domain this identity is on")
	}
	if !s.ServesDomain(domain) {
		return fmt.Errorf("%s is not a domain of this service; add it to the Public interface in StartOS first", domain)
	}
	return nil
}

// NewIdentity creates an identity on one of the served domains, with fresh
// service keys. The domain is always named: there is no default, because an
// identity put on the wrong one has the wrong address. The same name on
// another domain is a different identity.
func (s *Service) NewIdentity(domain, name, displayName, userPubkey string, nip05 bool, minMsat, maxMsat int64, comment int, relays []string, nwcRelay string) (*store.Identity, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if err := s.checkDomain(domain); err != nil {
		return nil, err
	}
	if err := lnurl.CheckBounds(minMsat, maxMsat); err != nil {
		return nil, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if !identity.ValidName(name) {
		return nil, errors.New("name may contain only a-z, 0-9, dot, underscore and dash (or be `_`)")
	}
	if userPubkey != "" && !nostr.IsValidPublicKey(userPubkey) {
		return nil, errors.New("Nostr pubkey must be 64 hex characters (use the hex form, not npub)")
	}
	nwcRelay = strings.TrimSpace(nwcRelay)
	if nwcRelay != "" && len(cleanRelays([]string{nwcRelay})) != 1 {
		return nil, errors.New("the NWC relay must be a ws:// or wss:// URL")
	}
	zapSK := nostr.GeneratePrivateKey()
	zapPK, _ := nostr.GetPublicKey(zapSK)
	nwcSK := nostr.GeneratePrivateKey()
	nwcPK, _ := nostr.GetPublicKey(nwcSK)
	zapEnc, err := s.sealer.Seal([]byte(zapSK))
	if err != nil {
		return nil, err
	}
	nwcEnc, err := s.sealer.Seal([]byte(nwcSK))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	id := &store.Identity{
		ID:              newID(),
		Name:            name,
		Domain:          domain,
		DisplayName:     strings.TrimSpace(displayName),
		UserPubkey:      strings.ToLower(userPubkey),
		NIP05Enabled:    nip05 && userPubkey != "",
		ZapPubkey:       zapPK,
		ZapSecretEnc:    zapEnc,
		NWCPubkey:       nwcPK,
		NWCSecretEnc:    nwcEnc,
		MinSendableMsat: minMsat,
		MaxSendableMsat: maxMsat,
		CommentAllowed:  comment,
		Relays:          cleanRelays(relays),
		NWCRelay:        nwcRelay,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.PutIdentity(id); err != nil {
		return nil, err
	}
	s.PublishIdentities()
	return id, nil
}

// UpdateIdentity stores an edited identity and republishes the document. An
// identity may be moved to another served domain, which changes its address;
// it may also stay on a domain the service no longer answers for, since that
// is where it was put and moving it is the operator's decision. Unchanged
// legacy payment bounds do not block unrelated updates such as key rotation.
func (s *Service) UpdateIdentity(id *store.Identity) error {
	id.Domain = strings.ToLower(strings.TrimSpace(id.Domain))
	old, err := s.store.GetIdentity(id.ID)
	if err != nil || old.Domain != id.Domain {
		if err := s.checkDomain(id.Domain); err != nil {
			return err
		}
	}
	if err != nil || old.MinSendableMsat != id.MinSendableMsat || old.MaxSendableMsat != id.MaxSendableMsat {
		if err := lnurl.CheckBounds(id.MinSendableMsat, id.MaxSendableMsat); err != nil {
			return err
		}
	}
	if id.UserPubkey != "" && !nostr.IsValidPublicKey(id.UserPubkey) {
		return errors.New("Nostr pubkey must be 64 hex characters")
	}
	if id.UserPubkey == "" {
		id.NIP05Enabled = false
	}
	id.Relays = cleanRelays(id.Relays)
	if id.NWCRelay != "" {
		if r := cleanRelays([]string{id.NWCRelay}); len(r) == 1 {
			id.NWCRelay = r[0]
		} else {
			return errors.New("the NWC relay must be a ws:// or wss:// URL")
		}
	}
	id.UpdatedAt = time.Now().UTC()
	if err := s.store.PutIdentity(id); err != nil {
		return err
	}
	s.PublishIdentities()
	return nil
}

// DeleteIdentity removes an identity (its connections are revoked).
func (s *Service) DeleteIdentity(id string) error {
	if err := s.store.DeleteIdentity(id); err != nil {
		return err
	}
	s.PublishIdentities()
	return nil
}

// RotateZapKey replaces an identity's zap-signing key.
func (s *Service) RotateZapKey(id *store.Identity) error {
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	enc, err := s.sealer.Seal([]byte(sk))
	if err != nil {
		return err
	}
	id.ZapSecretEnc, id.ZapPubkey = enc, pk
	return s.UpdateIdentity(id)
}

// RevokeConnection ends a connection for good and tells edge, so that the
// relay stops taking the app's requests.
func (s *Service) RevokeConnection(id string) error {
	if _, err := s.store.RevokeConnection(id, time.Now().UTC()); err != nil {
		return err
	}
	s.PublishIdentities()
	return nil
}

// RotateNWCKey replaces an identity's wallet-service key and revokes every
// connection, since each URI named the old key.
func (s *Service) RotateNWCKey(id *store.Identity) error {
	sk := nostr.GeneratePrivateKey()
	pk, _ := nostr.GetPublicKey(sk)
	enc, err := s.sealer.Seal([]byte(sk))
	if err != nil {
		return err
	}
	conns, err := s.store.ListConnections(id.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, c := range conns {
		if c.RevokedAt == nil {
			if _, err := s.store.RevokeConnection(c.ID, now); err != nil {
				return err
			}
		}
	}
	id.NWCSecretEnc, id.NWCPubkey = enc, pk
	if err := s.UpdateIdentity(id); err != nil {
		return err
	}
	if s.nwc != nil {
		s.nwc.IdentitiesChanged()
	}
	return nil
}

// ZapSecret unseals an identity's zap key.
func (s *Service) ZapSecret(id *store.Identity) (string, error) {
	b, err := s.sealer.Open(id.ZapSecretEnc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// NWCSecret unseals an identity's wallet-service key.
func (s *Service) NWCSecret(id *store.Identity) (string, error) {
	b, err := s.sealer.Open(id.NWCSecretEnc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// NWCRelayFor is the public relay URL an identity's NWC runs on: its own
// override, else the embedded relay under the identity's own domain, so that
// a connection string names one domain and keeps working whatever other
// domains come and go. Empty only while the identity has no domain.
func (s *Service) NWCRelayFor(id *store.Identity) string {
	if id.NWCRelay != "" {
		return id.NWCRelay
	}
	return s.RelayOn(id.Domain)
}

// NWCOnOwnRelay reports whether an identity's NWC runs on the embedded
// relay: it has no relay of its own, or the one it names is this one.
func (s *Service) NWCOnOwnRelay(id *store.Identity) bool {
	return id.NWCRelay == "" || s.OwnRelay(id.NWCRelay)
}

// NWCDialRelaysFor is what core itself dials for an identity's NWC: the
// override if set, else the embedded relay over loopback plus any operator
// defaults.
func (s *Service) NWCDialRelaysFor(id *store.Identity) []string {
	if id.NWCRelay != "" {
		return s.DialRelays([]string{id.NWCRelay})
	}
	var out []string
	if s.cfg.LocalRelayURL != "" {
		out = append(out, s.cfg.LocalRelayURL)
	}
	return append(out, s.cfg.DefaultRelays...)
}

// MaxZapRelays bounds how many relays one zap request can make core dial.
const MaxZapRelays = 16

// relayHostPort is the host:port a relay URL is dialled at, or "".
func relayHostPort(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "wss", "https":
			port = "443"
		case "ws", "http":
			port = "80"
		default:
			return ""
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// TrustedDial reports whether hostport is a relay the operator configured:
// the embedded relay, the operator defaults, an identity's receipt relays or
// its NWC relay. Those may live on this box or this LAN. Every other
// destination — in practice, relays named by strangers in zap requests —
// must be a public address (httpx.RestrictOutbound enforces it).
func (s *Service) TrustedDial(hostport string) bool {
	hostport = strings.ToLower(hostport)
	match := func(relay string) bool { hp := relayHostPort(relay); return hp != "" && hp == hostport }
	if match(s.cfg.LocalRelayURL) {
		return true
	}
	for _, r := range s.cfg.DefaultRelays {
		if match(r) {
			return true
		}
	}
	ids, err := s.store.ListIdentities()
	if err != nil {
		return false
	}
	for _, id := range ids {
		if match(id.NWCRelay) {
			return true
		}
		for _, r := range id.Relays {
			if match(r) {
				return true
			}
		}
	}
	return false
}

// untrustedRelays cleans relay URLs that came from outside (a zap request):
// ws/wss only, a real host, no credentials, deduplicated, and no more than
// MaxZapRelays of them.
func untrustedRelays(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range in {
		u, err := url.Parse(strings.TrimSpace(r))
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Hostname() == "" || u.User != nil {
			continue
		}
		u.Fragment = ""
		clean := u.String()
		if seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
		if len(out) >= MaxZapRelays {
			break
		}
	}
	return out
}

// DialRelays maps the embedded relay's public URL to its loopback URL and
// dedupes: core must never dial its own relay by name (it would go out
// through the OS proxy and back in, and count as a second relay).
func (s *Service) DialRelays(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range in {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if s.cfg.LocalRelayURL != "" && s.OwnRelay(r) {
			r = s.cfg.LocalRelayURL
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// RelaysFor is the receipt relay set for an identity: its own extras, the
// operator defaults and the embedded relay (public URL).
func (s *Service) RelaysFor(id *store.Identity) []string {
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	for _, r := range id.Relays {
		add(r)
	}
	for _, r := range s.cfg.DefaultRelays {
		add(r)
	}
	// The embedded relay, under the identity's own domain while that is
	// served; it is dialled over loopback (DialRelays). A domain that has
	// left this service is not a name for the relay any more and must never
	// be dialled as if it were. (The caller adds the loopback relay itself,
	// so a receipt for an identity on such a domain is still kept here.)
	if id.Domain != "" && s.ServesDomain(id.Domain) {
		add(s.RelayOn(id.Domain))
	}
	return out
}

// PublishIdentities rewrites the edge document from the store.
func (s *Service) PublishIdentities() {
	s.docMu.Lock()
	defer s.docMu.Unlock()
	ids, err := s.store.ListIdentities()
	if err != nil {
		s.log.Error("list identities", "err", err)
		return
	}
	doc := &identity.Doc{
		Domains: s.Domains(),
	}
	if doc.Domains == nil {
		doc.Domains = []string{}
	}
	now := time.Now()
	for _, id := range ids {
		if id.Disabled {
			continue
		}
		doc.Identities = append(doc.Identities, identity.Entry{
			Name:           id.Name,
			Domain:         id.Domain,
			BaseURL:        s.BaseURLOn(id.Domain),
			DisplayName:    id.DisplayName,
			ZapPubkey:      id.ZapPubkey,
			NWCPubkey:      id.NWCPubkey,
			UserPubkey:     id.UserPubkey,
			NIP05:          id.NIP05Enabled,
			MinMsat:        id.MinSendableMsat,
			MaxMsat:        id.MaxSendableMsat,
			CommentAllowed: id.CommentAllowed,
			Relays:         id.Relays,
		})
		conns, err := s.store.ListConnections(id.ID)
		if err != nil {
			continue
		}
		for _, c := range conns {
			if c.Active(now) {
				doc.NWCClients = append(doc.NWCClients, identity.NWCClient{ClientPubkey: c.ClientPubkey, ServicePubkey: id.NWCPubkey, Identity: id.Address()})
			}
		}
	}
	if doc.Identities == nil {
		doc.Identities = []identity.Entry{}
	}
	if doc.NWCClients == nil {
		doc.NWCClients = []identity.NWCClient{}
	}
	if err := identity.Write(s.cfg.IdentitiesDir, doc); err != nil {
		s.log.Error("write identities document", "err", err)
	}
	if s.nwc != nil {
		s.nwc.IdentitiesChanged()
	}
}

func cleanRelays(in []string) []string {
	var out []string
	for _, r := range in {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if !strings.HasPrefix(r, "wss://") && !strings.HasPrefix(r, "ws://") {
			continue
		}
		out = append(out, r)
	}
	return out
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func statFile(p string) (int64, error) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// LowerCaps asks the guard to tighten the spending caps (never raise).
func (s *Service) LowerCaps(ctx context.Context, maxPaymentMsat, max24hMsat int64) (map[string]any, error) {
	var out map[string]any
	err := s.guard.Call(ctx, "lower_caps", map[string]int64{"max_payment_msat": maxPaymentMsat, "max_24h_msat": max24hMsat}, &out)
	return out, err
}

// DisableSending asks the guard to drop the latch and the spend credential.
func (s *Service) DisableSending(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := s.guard.Call(ctx, "disable_sending", nil, &out)
	return out, err
}
