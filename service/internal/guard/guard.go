// Package guard is the credential broker. It is the only process that ever
// reads admin.macaroon; it bakes the narrow, short-lived credentials the core
// runs on, renews them before they expire, registers the RPC middleware that
// caps spending inside LND's request path, and answers status questions over a
// unix socket. It listens on no TCP port.
package guard

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/macaroon"
)

// ReceiveMethods is the complete URI set the receive credential grants. It is
// what a Lightning Address, zap receipts, NWC's read-only methods and the
// health check need, and nothing else. URI-scoped on purpose: `invoices:write`
// would cover every invoice-mutating RPC. No ListInvoices/ListPayments and no
// ChannelBalance: histories and balances come from core's own per-identity
// ledger, so no NWC client can learn the node's.
var ReceiveMethods = []string{
	"/lnrpc.Lightning/GetInfo",
	"/lnrpc.Lightning/AddInvoice",
	"/lnrpc.Lightning/LookupInvoice",
	"/lnrpc.Lightning/SubscribeInvoices",
	// For self-pay: an internally settled invoice is cancelled on LND so it
	// cannot also be paid over Lightning. Cancel-only; it cannot settle or
	// create anything. (Added 2026-10-21; design §6.5.)
	"/invoicesrpc.Invoices/CancelInvoice",
}

// Credential lifetimes. Renewal runs well inside the validity window so a
// guard that misses one tick (LND locked, box asleep) still leaves a live
// credential behind.
const (
	Validity      = 24 * time.Hour
	RenewInterval = time.Hour
	RenewBefore   = 6 * time.Hour
)

// credentialProbeTimeout bounds the question "does LND still accept this
// credential". The spend credential can only be tried on a streaming call,
// which has no timeout of its own, and the renewal pass that asks runs on
// the guard's one loop: without a bound, a connection that opened and then
// said nothing would stop authorization polling, renewal and the deletion of
// a spend key that is owed (review of #2, 2026-11-29). A var so a test need
// not wait it out.
var credentialProbeTimeout = 15 * time.Second

// The LND root keys the two credentials are baked under. LND signs every
// macaroon it issues by itself (admin, invoice, readonly) with root key 0,
// and the only way to revoke one of those is to regenerate them all. A
// macaroon baked under another id is revoked by deleting that id, which
// touches nothing else on the node. So each credential gets a key of its own:
//
//   - both are deleted when the guard starts, before it bakes: whatever this
//     service issued in an earlier run stops working, and Rebake Credentials
//     (a restart) is a revocation as well as a renewal;
//   - the spend key is deleted again whenever sending is turned off, so a
//     copy of the spend credential is dead at LND itself, not only at the
//     guard's middleware.
//
// The ids are the ASCII bytes of "LnIdRecv" and "LnIdSpnd" read as a
// big-endian number: fixed, so the guard needs no record of what it baked,
// and not a value another program would arrive at by counting from 1.
// `lncli listmacaroonids` shows them in decimal.
const (
	ReceiveRootKeyID uint64 = 0x4c6e496452656376 // 5507420089548628854
	SpendRootKeyID   uint64 = 0x4c6e496453706e64 // 5507420089566129764
)

// AuthPoll is how often the guard looks for a new authorization file. A
// variable so tests can shorten it.
var AuthPoll = 5 * time.Second

// Config is everything the guard is told at start.
type Config struct {
	LNDRestURL     string
	LNDGRPCAddress string // host:port of LND's gRPC over the bridge
	LNDCAFile      string
	AdminMacaroon  string // path to admin.macaroon (read-only mount)
	// AdminMacaroonHex, when set, is used instead of AdminMacaroon: the
	// process read the file while it still could (as root, before dropping
	// privileges) and holds it in memory. In this mode a rotation of LND's
	// macaroons cannot be picked up by re-reading, so the guard exits and
	// is restarted by the runtime, which reads the new file.
	AdminMacaroonHex string
	CredentialsDir   string // where recv/spend.macaroon and status.json are written
	StateDir         string // guard-private state (latch, caps, authorizations)
	SocketPath       string
	AllowedUIDs      []uint32 // peers that may call the socket (core)
	IPRange          *net.IPNet
	Log              *slog.Logger
	// Exit replaces os.Exit, for tests.
	Exit func(code int)
	// LookupEvery is how often the guard asks LND what became of the
	// payments it holds reservations for, and LookupAfter how old a
	// reservation must be before it is asked about without a reason to
	// doubt it. Zero means a minute each.
	LookupEvery time.Duration
	LookupAfter time.Duration
}

// Status is what the guard reports about itself; the same document is written
// to credentials/status.json so health checks need no socket round trip.
type Status struct {
	UpdatedAt       time.Time `json:"updated_at"`
	LNDState        string    `json:"lnd_state"`
	LNDReachable    bool      `json:"lnd_reachable"`
	NodePubkey      string    `json:"node_pubkey,omitempty"`
	AdminMacaroonOK bool      `json:"admin_macaroon_ok"`
	LastError       string    `json:"last_error,omitempty"`
	LastErrorAt     time.Time `json:"last_error_at,omitempty"`

	// The LND root keys the credentials are baked under, in decimal as
	// `lncli listmacaroonids` prints them.
	ReceiveRootKeyID string `json:"receive_root_key_id"`
	SpendRootKeyID   string `json:"spend_root_key_id"`

	ReceiveBakedAt time.Time `json:"receive_baked_at,omitempty"`
	ReceiveExpires time.Time `json:"receive_expires,omitempty"`
	ReceiveCaveats []string  `json:"receive_caveats,omitempty"`
	ReceiveMethods []string  `json:"receive_methods"`

	// SendingEnabled reports applied policy, independent of LND and credential availability.
	SendingEnabled       bool      `json:"sending_enabled"`
	MiddlewareRegistered bool      `json:"middleware_registered"`
	MaxPaymentMsat       int64     `json:"max_payment_msat"`
	Max24hMsat           int64     `json:"max_24h_msat"`
	Spent24hMsat         int64     `json:"spent_24h_msat"`
	ReservedMsat         int64     `json:"reserved_msat"`
	SpendBakedAt         time.Time `json:"spend_baked_at,omitempty"`
	SpendExpires         time.Time `json:"spend_expires,omitempty"`
	SpendCaveats         []string  `json:"spend_caveats,omitempty"`
	SpendMethods         []string  `json:"spend_methods"`

	// Liquidity is filled in on a status request only; it is not part of
	// status.json. See liquidity.go.
	Liquidity *Liquidity `json:"liquidity,omitempty"`
}

// Guard is the running broker.
type Guard struct {
	cfg    Config
	log    *slog.Logger
	mu     sync.Mutex
	status Status
	kick   chan struct{}
	// registeredAt is when the middleware last registered (Unix ns).
	registeredAt atomic.Int64

	stateMu      sync.Mutex
	state        State
	reservations map[uint64]*reservation
	// held counts the reservations that have been moved out of LND's range
	// of request ids (heldIDBase), each to an id nothing else will use.
	held uint64
	// spendRevokeOwed: sending has been turned off since the spend root
	// key was last deleted at LND, so it must be deleted before anything
	// else is baked under it. Not persisted: a restart deletes both keys.
	spendRevokeOwed bool

	liqMu sync.Mutex
	liq   *Liquidity

	// keysRotated: the root keys of an earlier run have been deleted, so
	// this process may bake. Touched only by ensure (one goroutine). The
	// other half of the bookkeeping, state.go's spendRevokeOwed, is set
	// from other goroutines and lives under stateMu.
	keysRotated bool
}

// New validates the configuration and returns a Guard ready to Run.
func New(cfg Config) (*Guard, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.LookupEvery <= 0 {
		cfg.LookupEvery = time.Minute
	}
	if cfg.LookupAfter <= 0 {
		cfg.LookupAfter = time.Minute
	}
	for _, d := range []string{cfg.CredentialsDir, cfg.StateDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	g := &Guard{cfg: cfg, log: cfg.Log, kick: make(chan struct{}, 1), reservations: map[uint64]*reservation{}}
	g.status.ReceiveMethods = ReceiveMethods
	g.status.SpendMethods = SpendMethods
	g.status.ReceiveRootKeyID = strconv.FormatUint(ReceiveRootKeyID, 10)
	g.status.SpendRootKeyID = strconv.FormatUint(SpendRootKeyID, 10)
	if err := g.loadState(); err != nil {
		return nil, err
	}
	g.refreshSpendStatus()
	return g, nil
}

// Run bakes, renews, serves the middleware and the socket until ctx ends.
func (g *Guard) Run(ctx context.Context) error {
	srv := &ipc.Server{
		Path:        g.cfg.SocketPath,
		AllowedUIDs: g.cfg.AllowedUIDs,
		Handler:     g.handle,
		Log:         g.log,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe(ctx) }()
	if g.cfg.LNDGRPCAddress != "" {
		go g.runMiddleware(ctx)
	} else {
		g.log.Warn("guard: no LND gRPC address; the spend middleware cannot register, sending stays off")
	}

	ticker := time.NewTicker(RenewInterval)
	defer ticker.Stop()
	auth := time.NewTicker(AuthPoll)
	defer auth.Stop()
	g.applyAuthorization()
	g.ensure(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return fmt.Errorf("guard socket: %w", err)
		case <-ticker.C:
			g.ensure(ctx)
		case <-auth.C:
			g.applyAuthorization()
		case <-g.kick:
			g.ensure(ctx)
		}
	}
}

func (g *Guard) handle(ctx context.Context, req ipc.Request) (any, error) {
	switch req.Type {
	case "status":
		st := g.snapshot()
		st.Liquidity = g.liquidity(ctx, st)
		return st, nil
	case "rebake":
		select {
		case g.kick <- struct{}{}:
		default:
		}
		return map[string]bool{"queued": true}, nil
	case "lower_caps":
		var p struct {
			MaxPaymentMsat int64 `json:"max_payment_msat"`
			Max24hMsat     int64 `json:"max_24h_msat"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, errors.New("bad request")
		}
		if err := g.LowerCaps(p.MaxPaymentMsat, p.Max24hMsat); err != nil {
			return nil, err
		}
		g.refreshSpendStatus()
		return g.snapshot(), nil
	case "disable_sending":
		if err := g.DisableSending(); err != nil {
			return nil, err
		}
		return g.snapshot(), nil
	default:
		return nil, fmt.Errorf("unknown request %q", req.Type)
	}
}

func (g *Guard) snapshot() Status {
	g.refreshSpendStatus()
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.status
}

// refreshSpendStatus copies the policy numbers into the status document.
func (g *Guard) refreshSpendStatus() {
	now := time.Now()
	g.stateMu.Lock()
	enabled, maxP, max24, spent, reserved := g.state.SendingEnabled, g.state.MaxPaymentMsat, g.state.Max24hMsat, g.spentLocked(now), g.reservedLocked()
	g.stateMu.Unlock()
	g.update(func(s *Status) {
		s.SendingEnabled, s.MaxPaymentMsat, s.Max24hMsat, s.Spent24hMsat, s.ReservedMsat = enabled, maxP, max24, spent, reserved
	})
}

func (g *Guard) update(fn func(*Status)) {
	g.mu.Lock()
	fn(&g.status)
	g.status.UpdatedAt = time.Now().UTC()
	snap := g.status
	g.mu.Unlock()
	b, _ := json.MarshalIndent(snap, "", "  ")
	_ = writeAtomic(filepath.Join(g.cfg.CredentialsDir, "status.json"), b, 0o644)
}

func (g *Guard) fail(err error) {
	g.log.Warn("guard", "err", err)
	g.update(func(s *Status) {
		s.LastError = err.Error()
		s.LastErrorAt = time.Now().UTC()
	})
}

// ensure makes sure the credentials the policy calls for exist and are far
// from expiry, baking fresh ones otherwise. It retries quickly while LND is
// still locked.
func (g *Guard) ensure(ctx context.Context) {
	adminHex, err := g.adminMacaroon()
	if err != nil {
		g.update(func(s *Status) { s.AdminMacaroonOK = false })
		g.fail(fmt.Errorf("admin macaroon: %w", err))
		g.retrySoon()
		return
	}
	g.update(func(s *Status) { s.AdminMacaroonOK = true })

	cli, err := lnd.New(g.cfg.LNDRestURL, g.cfg.LNDCAFile, "")
	if err != nil {
		g.fail(err)
		g.retrySoon()
		return
	}
	state, err := cli.GetState(ctx)
	if err != nil {
		g.update(func(s *Status) { s.LNDReachable = false; s.LNDState = "" })
		g.fail(fmt.Errorf("lnd state: %w", err))
		g.retrySoon()
		return
	}
	g.update(func(s *Status) { s.LNDReachable = true; s.LNDState = state })
	if state != "RPC_ACTIVE" && state != "SERVER_ACTIVE" {
		g.log.Info("guard: waiting for LND", "state", state)
		g.retrySoon()
		return
	}
	cli.SetMacaroonHex(adminHex)
	if info, err := cli.GetInfo(ctx); err == nil {
		g.update(func(s *Status) { s.NodePubkey = info.IdentityPubkey })
	} else if lnd.IsPermissionDenied(err) {
		g.adminRejected(ctx, err)
		g.retrySoon()
		return
	}

	// Revocation comes before anything is baked, and before anything that
	// can fail for another reason: the keys of an earlier run first, then
	// the spend key if sending has been turned off since.
	if !g.rotateRootKeys(ctx, cli) {
		g.retrySoon()
		return
	}
	spendKeyClean := g.revokeSpendKeyIfOwed(ctx, cli)

	st := g.snapshot()
	if st.ReceiveExpires.IsZero() || time.Until(st.ReceiveExpires) <= RenewBefore || !fileExists(g.receivePath()) || g.receiveRefused(ctx) {
		if err := g.bakeReceive(ctx, cli); err != nil {
			g.fail(fmt.Errorf("bake receive credential: %w", err))
			g.retrySoon()
			return
		}
	}
	if !spendKeyClean {
		// Sending was turned off and the spend key is still there. Nothing
		// is baked under it until it has been deleted, even if sending has
		// been turned on again since.
		g.retrySoon()
		return
	}
	if g.ensureSpend(ctx, cli, st) {
		// A pass that got this far found nothing wrong, so whatever an
		// earlier pass reported is over. Without this a failure that
		// cleared by itself (LND restarting, one refused deletion) stayed
		// on the dashboard until the next receive credential was baked,
		// which can be most of a day.
		g.mu.Lock()
		stale := g.status.LastError != ""
		g.mu.Unlock()
		if stale {
			g.update(func(s *Status) { s.LastError = "" })
		}
	}
}

// ensureSpend bakes or drops the spend credential according to the latch.
// It exists only while sending is on AND the middleware is registered: a
// credential whose caveat nobody serves is dead on arrival, but baking it
// anyway would make "sending on, middleware down" look like a bake failure.
// It reports whether the pass ended without a failure.
func (g *Guard) ensureSpend(ctx context.Context, cli *lnd.Client, st Status) bool {
	g.stateMu.Lock()
	enabled, nonce := g.state.SendingEnabled, g.state.Nonce
	g.stateMu.Unlock()
	if !enabled {
		if fileExists(g.spendPath()) {
			g.dropSpendCredential()
		}
		return true
	}
	if !st.MiddlewareRegistered {
		g.log.Info("guard: sending is enabled but the middleware is not registered yet; spend credential waits")
		return true
	}
	fresh := !st.SpendExpires.IsZero() && time.Until(st.SpendExpires) > RenewBefore && fileExists(g.spendPath())
	sameNonce := false
	for _, c := range st.SpendCaveats {
		if c == macaroon.CustomCaveat(MiddlewareName, nonce) {
			sameNonce = true
		}
	}
	if fresh && sameNonce && !g.spendRefused(ctx) {
		return true
	}
	if err := g.bakeSpend(ctx, cli, nonce); err != nil {
		g.fail(fmt.Errorf("bake spend credential: %w", err))
		g.retrySoon()
		return false
	}
	return true
}

// adminRejected is what the guard does when LND refuses admin.macaroon: the
// node rotated its root keys (its Revoke Macaroons action). With a file path
// the next read picks the new file up. With the macaroon held in memory,
// which is how the package runs it, only a restart can, so the guard exits
// and the runtime starts it again as root to read the new file.
//
// It is called from the two places that use the admin macaroon: the renewal
// pass, and the middleware registration. The second matters because it is
// the one that notices at once: LND restarts when it rotates, the middleware
// stream breaks, and the guard is refused when it registers again a few
// seconds later. The renewal pass alone would have found out at its next
// hourly tick, and until then nothing in the service could reach LND (found
// on a node, 2026-11-28).
func (g *Guard) adminRejected(ctx context.Context, err error) {
	g.fail(fmt.Errorf("admin macaroon rejected (rotated?): %w", err))
	if g.cfg.AdminMacaroonHex == "" {
		return
	}
	g.log.Error("guard: admin macaroon rejected and held in memory; exiting so the runtime restarts the guard to reload it", "in", ExitPause.String())
	// LND writes the new macaroon out for its dependents a moment after it
	// starts refusing the old one. Leaving at once would only read the old
	// file again.
	sleep(ctx, ExitPause)
	if ctx.Err() == nil {
		g.exit(3)
	}
}

// receiveRefused reports whether LND refuses the receive credential on disk.
// Nothing but LND can say: the file is there and far from expiry, and its
// root key may still have been deleted with lncli, or regenerated along with
// every other. Any other failure (LND restarting, a timeout) is not a
// refusal and leaves the credential alone.
func (g *Guard) receiveRefused(ctx context.Context) bool {
	probe, err := lnd.New(g.cfg.LNDRestURL, g.cfg.LNDCAFile, g.receivePath())
	if err != nil {
		return false
	}
	if _, err := probe.GetInfo(ctx); lnd.IsPermissionDenied(err) {
		g.log.Warn("guard: LND refuses the receive credential; baking another", "err", err)
		return true
	}
	return false
}

// spendRefused is the same question for the spend credential, asked with the
// one harmless call it allows: looking up a payment that does not exist. It
// is only asked while the middleware is registered, since without it LND
// refuses the credential for that reason alone.
func (g *Guard) spendRefused(ctx context.Context) bool {
	probe, err := lnd.New(g.cfg.LNDRestURL, g.cfg.LNDCAFile, g.spendPath())
	if err != nil {
		return false
	}
	// No answer in time is not a refusal: the credential is left alone.
	ctx, cancel := context.WithTimeout(ctx, credentialProbeTimeout)
	defer cancel()
	if _, err := probe.TrackPayment(ctx, strings.Repeat("00", 32)); lnd.IsPermissionDenied(err) && !strings.Contains(err.Error(), "guard:") {
		g.log.Warn("guard: LND refuses the spend credential; baking another", "err", err)
		return true
	}
	return false
}

// rotateRootKeys deletes both root keys, once per run of the guard, so that
// every credential baked by an earlier run is dead before this one bakes its
// own. Nothing is baked until it has succeeded: baking first would put the
// new credentials under the old keys, and the old credentials would go on
// working beside them. It reports whether the guard may go on.
func (g *Guard) rotateRootKeys(ctx context.Context, cli *lnd.Client) bool {
	if g.keysRotated {
		return true
	}
	for _, k := range []struct {
		name string
		id   uint64
	}{{"receive", ReceiveRootKeyID}, {"spend", SpendRootKeyID}} {
		existed, err := cli.DeleteMacaroonID(ctx, k.id)
		if err != nil {
			g.fail(fmt.Errorf("revoke the earlier %s credentials (delete LND root key %d): %w", k.name, k.id, err))
			return false
		}
		g.log.Info("guard: starting clean, LND root key for "+k.name+" credentials deleted", "root_key_id", k.id, "existed", existed)
	}
	g.stateMu.Lock()
	g.spendRevokeOwed = false // just done
	g.stateMu.Unlock()
	g.keysRotated = true
	return true
}

// revokeSpendKeyIfOwed deletes the spend root key if sending has been turned
// off since the key was last deleted. The latch already refuses every spend
// at the middleware, and the credential file is already gone; this makes LND
// itself refuse any copy of the credential, and it is the part that holds if
// the middleware ever does not. It reports whether the key is clean: false
// means the deletion is still owed and nothing may be baked under the key.
func (g *Guard) revokeSpendKeyIfOwed(ctx context.Context, cli *lnd.Client) bool {
	// Taken before the call, not cleared after it: if sending is turned
	// off again while LND is answering, that one is owed separately.
	g.stateMu.Lock()
	owed := g.spendRevokeOwed
	g.spendRevokeOwed = false
	g.stateMu.Unlock()
	if !owed {
		return true
	}
	existed, err := cli.DeleteMacaroonID(ctx, SpendRootKeyID)
	if err != nil {
		g.stateMu.Lock()
		g.spendRevokeOwed = true
		g.stateMu.Unlock()
		g.fail(fmt.Errorf("revoke the spend credential (delete LND root key %d): %w", SpendRootKeyID, err))
		return false
	}
	// Whatever is on disk was baked under the key that is gone. If sending
	// has been turned on again in the meantime, this is what makes the
	// guard bake a new one rather than keep a file LND no longer accepts.
	g.dropSpendCredential()
	g.log.Info("guard: sending was turned off; spend root key deleted", "root_key_id", SpendRootKeyID, "existed", existed)
	return true
}

func (g *Guard) retrySoon() {
	go func() {
		time.Sleep(15 * time.Second)
		select {
		case g.kick <- struct{}{}:
		default:
		}
	}()
}

func (g *Guard) receivePath() string { return filepath.Join(g.cfg.CredentialsDir, "recv.macaroon") }
func (g *Guard) spendPath() string   { return filepath.Join(g.cfg.CredentialsDir, "spend.macaroon") }

func (g *Guard) baseCaveats(expires time.Time) []string {
	caveats := []string{macaroon.TimeBeforeCaveat(expires)}
	if g.cfg.IPRange != nil {
		caveats = append(caveats, macaroon.IPRangeCaveat(g.cfg.IPRange))
	}
	return caveats
}

func (g *Guard) bakeReceive(ctx context.Context, cli *lnd.Client) error {
	baked, err := cli.BakeMacaroon(ctx, ReceiveRootKeyID, lnd.URIPermissions(ReceiveMethods...))
	if err != nil {
		return err
	}
	expires := time.Now().Add(Validity)
	caveats := g.baseCaveats(expires)
	hardened, err := macaroon.AddCaveats(baked, caveats...)
	if err != nil {
		return err
	}
	// Prove the credential works before publishing it: a wrong iprange fails
	// closed and would otherwise read like a bake failure on the core side.
	probe, err := lnd.New(g.cfg.LNDRestURL, g.cfg.LNDCAFile, "")
	if err != nil {
		return err
	}
	probe.SetMacaroonHex(hardened)
	if _, err := probe.GetInfo(ctx); err != nil {
		return fmt.Errorf("baked credential rejected by LND (caveats %v): %w", caveats, err)
	}
	raw, _ := hex.DecodeString(hardened)
	if err := writeAtomic(g.receivePath(), raw, 0o644); err != nil {
		return err
	}
	g.log.Info("guard: receive credential baked", "expires", expires.UTC().Format(time.RFC3339), "caveats", caveats)
	g.update(func(s *Status) {
		s.ReceiveBakedAt = time.Now().UTC()
		s.ReceiveExpires = expires.UTC()
		s.ReceiveCaveats = caveats
		s.LastError = ""
	})
	return nil
}

func (g *Guard) bakeSpend(ctx context.Context, cli *lnd.Client, nonce string) error {
	if nonce == "" {
		return errors.New("no sending nonce; authorize sending first")
	}
	baked, err := cli.BakeMacaroon(ctx, SpendRootKeyID, lnd.URIPermissions(SpendMethods...))
	if err != nil {
		return err
	}
	expires := time.Now().Add(Validity)
	caveats := append(g.baseCaveats(expires), macaroon.CustomCaveat(MiddlewareName, nonce))
	hardened, err := macaroon.AddCaveats(baked, caveats...)
	if err != nil {
		return err
	}
	raw, _ := hex.DecodeString(hardened)
	if err := writeAtomic(g.spendPath(), raw, 0o644); err != nil {
		return err
	}
	g.log.Info("guard: spend credential baked", "expires", expires.UTC().Format(time.RFC3339), "caveats", caveats)
	g.update(func(s *Status) {
		s.SpendBakedAt = time.Now().UTC()
		s.SpendExpires = expires.UTC()
		s.SpendCaveats = caveats
	})
	return nil
}

// adminMacaroon returns the admin macaroon as hex, from memory or disk.
func (g *Guard) adminMacaroon() (string, error) {
	if g.cfg.AdminMacaroonHex != "" {
		return g.cfg.AdminMacaroonHex, nil
	}
	return readMacaroonHex(g.cfg.AdminMacaroon)
}

// ReadMacaroonHex reads a macaroon file as hex. Exported for the command,
// which reads admin.macaroon before dropping privileges.
func ReadMacaroonHex(path string) (string, error) { return readMacaroonHex(path) }

// ExitPause is how long the guard waits between deciding to exit over a
// rejected admin macaroon and exiting. A var so tests need not wait.
var ExitPause = 5 * time.Second

// exit leaves the process, or tells the test that it would have.
func (g *Guard) exit(code int) {
	if g.cfg.Exit != nil {
		g.cfg.Exit(code)
		return
	}
	os.Exit(code)
}

func readMacaroonHex(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(raw) < 32 {
		return "", errors.New("file too small to be a macaroon")
	}
	return hex.EncodeToString(raw), nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Size() > 0
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
