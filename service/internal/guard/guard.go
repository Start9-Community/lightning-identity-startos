// Package guard is the credential broker and the only payer. It is the only
// process that ever reads admin.macaroon; it bakes the narrow, short-lived
// credential the core runs on and renews it before it expires; it makes every
// payment itself, inside the caps the operator authorized, when core asks over
// a unix socket; and it answers status questions over the same socket. It
// listens on no TCP port.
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
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndgrpc"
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
	// Core decodes an invoice before it asks the guard to pay it, for its
	// own balance and budget checks. A pure function of its input.
	"/lnrpc.Lightning/DecodePayReq",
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
// credential". The renewal pass that asks runs on the guard's one loop:
// without a bound, a connection that opened and then said nothing would stop
// authorization polling and renewal (review of #2, 2026-11-29). A var so a
// test need not wait it out.
var credentialProbeTimeout = 15 * time.Second

// The LND root key the receive credential is baked under. LND signs every
// macaroon it issues by itself (admin, invoice, readonly) with root key 0,
// and the only way to revoke one of those is to regenerate them all. A
// macaroon baked under another id is revoked by deleting that id, which
// touches nothing else on the node. So the credential gets a key of its own,
// deleted when the guard starts, before it bakes: whatever this service
// issued in an earlier run stops working, and Rebake Credentials (a restart)
// is a revocation as well as a renewal.
//
// Versions before 0.2.0:0 also gave core a spend credential, under a second
// key. Nothing is baked under that one any more. The guard still deletes it
// at every start, so that a spend credential left from such a version is
// dead at LND whatever became of its file.
//
// The ids are the ASCII bytes of "LnIdRecv" and "LnIdSpnd" read as a
// big-endian number: fixed, so the guard needs no record of what it baked,
// and not a value another program would arrive at by counting from 1.
// `lncli listmacaroonids` shows them in decimal.
const (
	ReceiveRootKeyID      uint64 = 0x4c6e496452656376 // 5507420089548628854
	RetiredSpendRootKeyID uint64 = 0x4c6e496453706e64 // 5507420089566129764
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
	CredentialsDir   string // where recv.macaroon and status.json are written
	StateDir         string // guard-private state (latch, caps, authorizations)
	SocketPath       string
	AllowedUIDs      []uint32 // peers that may call the socket (core)
	IPRange          *net.IPNet
	Log              *slog.Logger
	// Exit replaces os.Exit, for tests.
	Exit func(code int)
	// LookupEvery is how often the guard asks LND what became of the
	// payments it holds reservations for, and LookupAfter how long after
	// LND was first seen to have nothing of a payment it must be seen so
	// again before that is believed. Zero means a minute each.
	LookupEvery time.Duration
	LookupAfter time.Duration

	// PayWait is how long a `pay` request waits for LND's verdict before it
	// is answered "in flight", and MaxPaymentsInFlight how many payments
	// the guard has unresolved at once, one more being refused, where the
	// operator has set neither with Configure Sending. Zero means
	// DefaultPayWait and DefaultPaymentsInFlight.
	PayWait             time.Duration
	MaxPaymentsInFlight int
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

	// The LND root key the receive credential is baked under, in decimal as
	// `lncli listmacaroonids` prints it.
	ReceiveRootKeyID string `json:"receive_root_key_id"`

	ReceiveBakedAt time.Time `json:"receive_baked_at,omitempty"`
	ReceiveExpires time.Time `json:"receive_expires,omitempty"`
	ReceiveCaveats []string  `json:"receive_caveats,omitempty"`
	ReceiveMethods []string  `json:"receive_methods"`

	// SendingEnabled reports applied policy, independent of LND and credential availability.
	SendingEnabled bool  `json:"sending_enabled"`
	MaxPaymentMsat int64 `json:"max_payment_msat"`
	Max24hMsat     int64 `json:"max_24h_msat"`
	// SendingConfigured: the operator has asked something of this guard at
	// some time, so sending off and caps of zero are what they chose and
	// not merely what a new guard starts with. The Configure Sending form
	// opens on what is in force only then, and on its defaults otherwise.
	SendingConfigured bool  `json:"sending_configured"`
	Spent24hMsat      int64 `json:"spent_24h_msat"`
	ReservedMsat      int64 `json:"reserved_msat"`
	// PaymentsInFlight are the payments the guard is making and has not
	// seen the end of: what ReservedMsat is made of.
	PaymentsInFlight []PaymentInFlight `json:"payments_in_flight,omitempty"`
	// The two limits in force (see Config.PayWait).
	PayWaitSeconds      int `json:"pay_wait_seconds"`
	MaxPaymentsInFlight int `json:"max_payments_in_flight"`
	// PaymentsSince is where the guard's record of the
	// payments it made begins.
	PaymentsSince time.Time `json:"payments_since"`
	// LastRelease is what became of the operator's last request to release
	// a payment's reservation (release.go).
	LastRelease *ReleaseOutcome `json:"last_release,omitempty"`
	// Unresolved are reservations counted as spent without a terminal verdict.
	Unresolved []PaymentInFlight `json:"payments_unresolved,omitempty"`
	// PaidAfterRelease is the last payment the node paid after the operator
	// had released it, if there has been one since the guard started.
	PaidAfterRelease *ReleaseOutcome `json:"paid_after_release,omitempty"`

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

	stateMu sync.Mutex
	state   State
	// payments are those the guard is making (pay.go), by payment hash:
	// each a reservation against the 24-hour window until LND says how it
	// ended.
	payments       map[string]*payment
	attemptLookups map[string]chan struct{}
	// quiet is, by payment hash, since when LND's record of a payment that
	// has not ended has stood as it stands, with no HTLC out (release.go).
	// It is this process's own observation and is not written down.
	quiet map[string]*quiet
	// paidAfterRelease is news of a released payment the node then paid,
	// for the status document.
	paidAfterRelease *ReleaseOutcome

	connMu sync.Mutex
	conn   *lndgrpc.Conn   // the guard's own connection, for paying
	life   context.Context // Run's context

	liqMu sync.Mutex
	liq   *Liquidity

	// keysRotated: the root keys of an earlier run have been deleted, so
	// this process may bake. Touched only by ensure (one goroutine).
	keysRotated bool
	// releaseWaiting is the id of a release request that is waiting for
	// LND to be reachable, so that the wait is logged once. Touched only by
	// applyRelease (the same goroutine).
	releaseWaiting string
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
	if cfg.PayWait <= 0 {
		cfg.PayWait = DefaultPayWait
	}
	if cfg.MaxPaymentsInFlight <= 0 {
		cfg.MaxPaymentsInFlight = DefaultPaymentsInFlight
	}
	for _, d := range []string{cfg.CredentialsDir, cfg.StateDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	g := &Guard{
		cfg: cfg, log: cfg.Log, kick: make(chan struct{}, 1),
		payments: map[string]*payment{}, attemptLookups: map[string]chan struct{}{}, quiet: map[string]*quiet{},
	}
	g.status.ReceiveMethods = ReceiveMethods
	g.status.ReceiveRootKeyID = strconv.FormatUint(ReceiveRootKeyID, 10)
	if err := g.loadState(); err != nil {
		return nil, err
	}
	// What was just read may have been an earlier version's, and is this
	// version's from here on; and a guard that has never run marks where
	// its record of payments begins. Both are written down now. If they
	// cannot be, the guard still runs: it refuses to pay for as long as it
	// cannot write, and a later start marks a later beginning, which errs
	// on the side of asking the operator.
	g.stateMu.Lock()
	if g.state.Since.IsZero() {
		g.state.Since = time.Now().UTC()
	}
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: cannot write state", "err", err)
	}
	g.stateMu.Unlock()
	g.refreshSpendStatus()
	return g, nil
}

// Run bakes, renews, pays and serves the socket until ctx ends.
func (g *Guard) Run(ctx context.Context) error {
	// Versions before 0.2.0:0 gave core a spend credential. Its file goes
	// at once, whether or not LND can be reached; its root key is deleted
	// at LND with the first renewal pass (rotateRootKeys), which is what
	// ends any copy of it.
	_ = os.Remove(filepath.Join(g.cfg.CredentialsDir, "spend.macaroon"))
	g.connMu.Lock()
	g.life = ctx
	g.connMu.Unlock()
	srv := &ipc.Server{
		Path:        g.cfg.SocketPath,
		AllowedUIDs: g.cfg.AllowedUIDs,
		Handler:     g.handle,
		Log:         g.log,
		// A `pay` is answered when LND gives its verdict or the wait is
		// up, whichever the operator has set it to.
		TimeoutFor: func(typ string) time.Duration {
			if typ == "pay" {
				return g.payWait() + 10*time.Second
			}
			return 0
		},
		IdleTimeout: 2 * (max(MaxPayWait, g.cfg.PayWait) + 10*time.Second),
		// Every payment in flight may have a caller waiting on it, on one
		// connection, with room left for the questions asked meanwhile.
		MaxInFlight: max(MaxPaymentsInFlight, g.cfg.MaxPaymentsInFlight) + 32,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe(ctx) }()
	if g.cfg.LNDGRPCAddress != "" {
		go g.runPayments(ctx)
	}
	if g.cfg.LNDGRPCAddress == "" {
		g.log.Warn("guard: no LND gRPC address; nothing can be paid")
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
			g.applyRelease(ctx)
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
	case "pay":
		var p PayRequest
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, errors.New("bad request")
		}
		return g.Pay(ctx, p), nil
	case "payment":
		var p struct {
			PaymentHash string `json:"payment_hash"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, errors.New("bad request")
		}
		return g.Payment(p.PaymentHash), nil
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
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	now := time.Now()
	enabled, maxP, max24, spent, reserved := g.state.SendingEnabled, g.state.MaxPaymentMsat, g.state.Max24hMsat, g.spentLocked(now), g.reservedLocked()
	wait, most, since := g.payWaitLocked(), g.maxPaymentsInFlightLocked(), g.recordSinceLocked(now)
	configured := enabled || maxP > 0 || max24 > 0 || len(g.state.Applied) > 0
	var inFlight []PaymentInFlight
	for _, p := range g.payments {
		inFlight = append(inFlight, PaymentInFlight{Hash: p.hash, Msat: p.msat, At: p.at, Released: p.released, Carried: p.carried && !p.released})
	}
	var unresolved []PaymentInFlight
	for h, o := range g.state.Outcomes {
		if o.Result.Status == PayUnresolved {
			unresolved = append(unresolved, PaymentInFlight{Hash: h, Msat: o.HeldMsat, At: o.At})
		}
	}
	news := g.paidAfterRelease
	g.paidAfterRelease = nil
	sort.Slice(unresolved, func(i, j int) bool { return unresolved[i].At.Before(unresolved[j].At) })
	sort.Slice(inFlight, func(i, j int) bool { return inFlight[i].At.Before(inFlight[j].At) })
	g.update(func(s *Status) {
		s.SendingEnabled, s.MaxPaymentMsat, s.Max24hMsat, s.Spent24hMsat, s.ReservedMsat = enabled, maxP, max24, spent, reserved
		s.SendingConfigured = configured
		s.PaymentsInFlight, s.Unresolved = inFlight, unresolved
		s.PayWaitSeconds, s.MaxPaymentsInFlight, s.PaymentsSince = int(wait/time.Second), most, since
		if news != nil {
			s.PaidAfterRelease = news
		}
	})
}

func (g *Guard) update(fn func(*Status)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(&g.status)
	g.status.UpdatedAt = time.Now().UTC()
	b, _ := json.MarshalIndent(g.status, "", "  ")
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
	// can fail for another reason.
	if !g.rotateRootKeys(ctx, cli) {
		g.retrySoon()
		return
	}

	st := g.snapshot()
	if st.ReceiveExpires.IsZero() || time.Until(st.ReceiveExpires) <= RenewBefore || !fileExists(g.receivePath()) || g.receiveRefused(ctx) {
		if err := g.bakeReceive(ctx, cli); err != nil {
			g.fail(fmt.Errorf("bake receive credential: %w", err))
			g.retrySoon()
			return
		}
	}
	{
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

// adminRejected is what the guard does when LND refuses admin.macaroon: the
// node rotated its root keys (its Revoke Macaroons action). With a file path
// the next read picks the new file up. With the macaroon held in memory,
// which is how the package runs it, only a restart can, so the guard exits
// and the runtime starts it again as root to read the new file.
//
// It is called from the renewal pass, which runs hourly and whenever it is
// woken. Left to the hour, nothing in the service could reach LND until then
// (found on a node, 2026-11-28), so two things wake it: core, when LND
// refuses the credential core holds (the same rotation killed it), and the
// guard's own calls for a payment, when LND refuses them (adminRefused).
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
	}{{"receive", ReceiveRootKeyID}, {"spend", RetiredSpendRootKeyID}} {
		existed, err := cli.DeleteMacaroonID(ctx, k.id)
		if err != nil {
			g.fail(fmt.Errorf("revoke the earlier %s credentials (delete LND root key %d): %w", k.name, k.id, err))
			return false
		}
		g.log.Info("guard: starting clean, LND root key for "+k.name+" credentials deleted", "root_key_id", k.id, "existed", existed)
	}
	g.keysRotated = true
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
