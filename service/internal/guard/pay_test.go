package guard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	mrand "math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndgrpc"
	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// fakeNode is LND as the paying guard sees it: it decodes an invoice, takes
// a SendPaymentV2 and answers on its stream, and shows its record of a
// payment to TrackPaymentV2. It writes the record before anything else can
// go wrong with a payment, and refuses a second payment of an invoice with
// AlreadyExists, as LND does.
type fakeNode struct {
	mu          sync.Mutex
	payments    map[string]*nodePayment
	down        bool
	recordDelay time.Duration
	broke       chan struct{} // closed to break every open stream, then replaced
	sends       int
	last        *routerrpc.SendPaymentRequest
	seq         uint64 // payment indexes and attempt ids, as LND numbers them
	// keepFirst: a new attempt at an invoice that failed keeps the first
	// record's index and creation time. LND gives it new ones; the guard
	// must not depend on that.
	keepFirst bool
	// afterRecord, when set, is called once the node has read a record to
	// answer a lookup with and before the answer is given: what the guard
	// is shown is then a moment old, as anything read from LND is.
	afterRecord func(hash string)
	// sendErr, when set, is what the next SendPaymentV2 is answered with
	// although the payment begins all the same: an error that is not LND's
	// handler's, whatever its code. With sendErrFirst the error comes at
	// once and the record only after recordDelay.
	sendErr      error
	sendErrFirst bool
}

type nodePayment struct {
	hash              string
	value, limit, fee int64
	status            lnrpc.Payment_PaymentStatus
	created           time.Time
	verdict           chan struct{}
	// htlc: an HTLC of this payment is out. True of a payment the recipient
	// holds; false of a record LND left in flight with nothing behind it.
	htlc bool
	// index is the record's number; attempt and attemptNs are the id and
	// time of the last HTLC sent under it (zero: none was).
	index, attempt uint64
	attemptNs      int64
}

// next is the next index or attempt id. The caller holds n.mu.
func (n *fakeNode) next() uint64 {
	n.seq++
	return n.seq
}

func newFakeNode() *fakeNode {
	return &fakeNode{payments: map[string]*nodePayment{}, broke: make(chan struct{})}
}

// mkInvoice makes an invoice the fake understands: "lnfake", the payment
// hash, "x", the amount in msat, and flags: h, the recipient holds the
// payment until told; q, it fails; r, LND refuses it before it begins; z,
// an AMP invoice; g, expired.
func mkInvoice(msat int64, flags string) (invoice, hash string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	hash = hex.EncodeToString(b[:])
	return "lnfake" + hash + "x" + strconv.FormatInt(msat, 10) + flags, hash
}

func parseInvoice(inv string) (hash string, msat int64, flags string, ok bool) {
	if !strings.HasPrefix(inv, "lnfake") || len(inv) < 6+64+2 || inv[70] != 'x' {
		return "", 0, "", false
	}
	rest := inv[71:]
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	msat, _ = strconv.ParseInt(rest[:i], 10, 64)
	return inv[6:70], msat, rest[i:], true
}

func (n *fakeNode) conn() *lndgrpc.Conn {
	return &lndgrpc.Conn{Lightning: fakeLightning{n: n}, Router: fakeRouter{n: n}}
}

type fakeLightning struct {
	lnrpc.LightningClient
	n *fakeNode
}

func (l fakeLightning) DecodePayReq(_ context.Context, in *lnrpc.PayReqString, _ ...grpc.CallOption) (*lnrpc.PayReq, error) {
	hash, msat, flags, ok := parseInvoice(in.GetPayReq())
	if !ok {
		return nil, status.Error(codes.Unknown, "invalid invoice")
	}
	pr := &lnrpc.PayReq{PaymentHash: hash, NumMsat: msat, Timestamp: time.Now().Unix(), Expiry: 3600}
	if strings.Contains(flags, "g") {
		pr.Timestamp -= 7200
	}
	if strings.Contains(flags, "z") {
		pr.Features = map[uint32]*lnrpc.Feature{30: {Name: "amp", IsRequired: true}}
	}
	return pr, nil
}

type fakeRouter struct {
	routerrpc.RouterClient
	n *fakeNode
}

type sendStream struct {
	grpc.ClientStream
	n    *fakeNode
	ctx  context.Context
	req  *routerrpc.SendPaymentRequest
	done bool
}

func (r fakeRouter) SendPaymentV2(ctx context.Context, in *routerrpc.SendPaymentRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[lnrpc.Payment], error) {
	return &sendStream{n: r.n, ctx: ctx, req: in}, nil
}

func (s *sendStream) Recv() (*lnrpc.Payment, error) {
	if s.done {
		return nil, io.EOF
	}
	s.done = true
	n := s.n
	n.mu.Lock()
	n.sends++
	n.last = s.req
	hash, msat, flags, ok := parseInvoice(s.req.GetPaymentRequest())
	switch {
	case n.down:
		n.mu.Unlock()
		return nil, status.Error(codes.Unavailable, "connection refused")
	case !ok:
		n.mu.Unlock()
		return nil, status.Error(codes.Unknown, "invalid invoice")
	case strings.Contains(flags, "r"):
		n.mu.Unlock()
		return nil, status.Error(codes.Unknown, "self-payments not allowed")
	}
	if old := n.payments[hash]; old != nil && old.status != lnrpc.Payment_FAILED {
		n.mu.Unlock()
		return nil, status.Error(codes.AlreadyExists, "payment is in transition or already paid")
	}
	delay, broke := n.recordDelay, n.broke
	sendErr, first := n.sendErr, n.sendErrFirst
	n.sendErr, n.sendErrFirst = nil, false
	n.mu.Unlock()
	if msat == 0 {
		msat = s.req.GetAmtMsat()
	}
	p := &nodePayment{hash: hash, value: msat, limit: s.req.GetFeeLimitMsat(), status: lnrpc.Payment_IN_FLIGHT, verdict: make(chan struct{}), htlc: true}
	begin := func() {
		time.Sleep(delay) // LND has the request; nothing the caller does stops it now
		n.mu.Lock()
		p.created = time.Now()
		p.index, p.attempt, p.attemptNs = n.next(), n.next(), time.Now().UnixNano()
		if old := n.payments[hash]; old != nil && n.keepFirst {
			p.index, p.created = old.index, old.created
		}
		n.payments[hash] = p
		n.mu.Unlock()
	}
	if sendErr != nil && first {
		go begin()
		return nil, sendErr
	}
	begin()
	if sendErr != nil {
		return nil, sendErr
	}
	if !strings.Contains(flags, "h") {
		n.settle(hash, !strings.Contains(flags, "q"))
	}
	select {
	case <-p.verdict:
		return n.record(hash), nil
	case <-broke:
		return nil, status.Error(codes.Unavailable, "transport is closing")
	case <-s.ctx.Done():
		return nil, status.FromContextError(s.ctx.Err()).Err()
	}
}

// settle ends a payment in flight, as paid or as failed.
func (n *fakeNode) settle(hash string, paid bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	p := n.payments[hash]
	if p == nil || p.status != lnrpc.Payment_IN_FLIGHT {
		return
	}
	p.status = lnrpc.Payment_FAILED
	if paid {
		p.status, p.fee = lnrpc.Payment_SUCCEEDED, min(p.limit, p.value/1000+1)
	}
	close(p.verdict)
}

func (n *fakeNode) record(hash string) *lnrpc.Payment {
	n.mu.Lock()
	defer n.mu.Unlock()
	p := n.payments[hash]
	if p == nil {
		return nil
	}
	out := &lnrpc.Payment{PaymentHash: p.hash, Status: p.status, ValueMsat: p.value, CreationTimeNs: p.created.UnixNano(), PaymentIndex: p.index}
	if p.attempt != 0 {
		// The last attempt is out if an HTLC is; one that came back failed.
		st := lnrpc.HTLCAttempt_FAILED
		switch {
		case p.status == lnrpc.Payment_SUCCEEDED:
			st = lnrpc.HTLCAttempt_SUCCEEDED
		case p.htlc && p.status != lnrpc.Payment_FAILED:
			st = lnrpc.HTLCAttempt_IN_FLIGHT
		}
		out.Htlcs = []*lnrpc.HTLCAttempt{{AttemptId: p.attempt, AttemptTimeNs: p.attemptNs, Status: st}}
	}
	switch p.status {
	case lnrpc.Payment_SUCCEEDED:
		out.FeeMsat, out.PaymentPreimage = p.fee, "preimage-of-"+p.hash[:8]
	case lnrpc.Payment_FAILED:
		out.FailureReason = lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE
	}
	return out
}

type nodeTrackStream struct {
	grpc.ClientStream
	n    *fakeNode
	hash string
}

func (r fakeRouter) TrackPaymentV2(_ context.Context, in *routerrpc.TrackPaymentRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[lnrpc.Payment], error) {
	return nodeTrackStream{n: r.n, hash: hex.EncodeToString(in.GetPaymentHash())}, nil
}

func (t nodeTrackStream) Recv() (*lnrpc.Payment, error) {
	t.n.mu.Lock()
	down := t.n.down
	t.n.mu.Unlock()
	if down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	p := t.n.record(t.hash)
	t.n.mu.Lock()
	after := t.n.afterRecord
	t.n.mu.Unlock()
	if after != nil {
		after(t.hash)
	}
	if p != nil {
		return p, nil
	}
	return nil, status.Error(codes.NotFound, "payment isn't initiated")
}

func (n *fakeNode) sent() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sends
}

func (n *fakeNode) lastReq() *routerrpc.SendPaymentRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.last
}

// plant puts a payment in the node's records that the guard did not make.
func (n *fakeNode) plant(hash string, value int64, st lnrpc.Payment_PaymentStatus, created time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.payments[hash] = &nodePayment{hash: hash, value: value, status: st, created: created, verdict: make(chan struct{}), index: n.next()}
}

// unended are the payments the node has not finished with.
func (n *fakeNode) unended() (hashes []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for h, p := range n.payments {
		if p.status != lnrpc.Payment_SUCCEEDED && p.status != lnrpc.Payment_FAILED {
			hashes = append(hashes, h)
		}
	}
	sort.Strings(hashes)
	return hashes
}

// forget deletes the node's record of a payment, as an operator can.
func (n *fakeNode) forget(hash string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.payments, hash)
}

// attempt sends a new HTLC under a payment that has not ended: what LND
// does when it finds another route after the last one failed.
func (n *fakeNode) attempt(hash string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.payments[hash]; p != nil {
		p.htlc, p.attempt, p.attemptNs = true, n.next(), time.Now().UnixNano()
	}
}

// setStatus rewrites a record's state.
func (n *fakeNode) setStatus(hash string, st lnrpc.Payment_PaymentStatus) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.payments[hash]; p != nil {
		p.status = st
	}
}

// dropHTLC leaves a payment's record as it is and takes the HTLC from behind
// it: what a restart of LND at the wrong moment can do.
func (n *fakeNode) dropHTLC(hash string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.payments[hash]; p != nil {
		p.htlc = false
	}
}

func (n *fakeNode) setDown(down bool) {
	n.mu.Lock()
	n.down = down
	n.mu.Unlock()
}

// breakStreams is what a restart of LND, or a lost connection, does to the
// guard's open streams. Payments in flight stay in flight.
func (n *fakeNode) breakStreams() {
	n.mu.Lock()
	close(n.broke)
	n.broke = make(chan struct{})
	n.mu.Unlock()
}

// exposure is what the node has paid, or may yet pay, for payments in its
// records: value and fee of those made, value and fee limit of those in
// flight.
func (n *fakeNode) exposure() int64 { return n.exposureBut(nil) }

// exposureBut is exposure without the payments named.
func (n *fakeNode) exposureBut(not map[string]bool) (sum int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range n.payments {
		if not[p.hash] {
			continue
		}
		switch p.status {
		case lnrpc.Payment_SUCCEEDED:
			sum += p.value + p.fee
		case lnrpc.Payment_IN_FLIGHT:
			sum += p.value + p.limit
		}
	}
	return sum
}

// payGuard is a guard that pays through node, with sending authorized.
// kill stops it as a killed process stops: nothing of it writes again.
type payGuard struct {
	*Guard
	kill func()
}

func newPayGuard(t *testing.T, dir string, node *fakeNode, maxPayment, max24h int64, adjust func(*Config)) *payGuard {
	t.Helper()
	cfg := Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock"),
		LookupAfter: 300 * time.Millisecond, PayWait: 150 * time.Millisecond}
	if adjust != nil {
		adjust(&cfg)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.conn, g.life = node.conn(), ctx
	// A negative cap: the guard comes back with whatever it had written
	// down, as a restarted guard does.
	if maxPayment >= 0 {
		g.stateMu.Lock()
		g.state.SendingEnabled, g.state.MaxPaymentMsat, g.state.Max24hMsat = true, maxPayment, max24h
		if err := g.saveStateLocked(); err != nil {
			t.Fatal(err)
		}
		g.stateMu.Unlock()
	}
	t.Cleanup(cancel)
	return &payGuard{Guard: g, kill: func() {
		g.stateMu.Lock() // and never unlocked: a dead process writes nothing
		cancel()
	}}
}

// used is what the guard counts against the 24-hour cap: reserved, spent.
func (g *payGuard) used() (reserved, spent int64) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.reservedLocked(), g.spentLocked(time.Now())
}

func (g *payGuard) pay(inv string, amt, feeLimit int64) PayResult {
	return g.Pay(context.Background(), PayRequest{Invoice: inv, AmtMsat: amt, FeeLimitMsat: feeLimit})
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The guard builds the request to LND itself, from the invoice and two
// numbers, and books what LND says was paid.
func TestTheGuardPays(t *testing.T) {
	node := newFakeNode()
	// Every payment here ends at once; a long wait only keeps a slow
	// machine from being told "in flight" in between.
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, func(c *Config) { c.PayWait = 5 * time.Second })

	inv, hash := mkInvoice(40_000, "")
	res := g.pay(inv, 0, 400)
	if res.Status != PaySucceeded || res.PaymentHash != hash || res.Preimage == "" || res.ValueMsat != 40_000 || res.FeeMsat != 41 {
		t.Fatalf("a payment within the caps: %+v", res)
	}
	if r, s := g.used(); r != 0 || s != 40_041 {
		t.Fatalf("after it: reserved %d, spent %d; want 0 and 40041 (what was paid, not what was reserved)", r, s)
	}
	sent := node.lastReq()
	if sent.GetPaymentRequest() != inv || sent.GetFeeLimitMsat() != 400 || sent.GetTimeoutSeconds() != payTimeoutSeconds || !sent.GetNoInflightUpdates() || sent.GetAmtMsat() != 0 {
		t.Errorf("the request LND was sent: %v", sent)
	}
	if n := sent.ProtoReflect().GetUnknown(); len(n) != 0 || sent.GetAmp() || len(sent.GetDest()) != 0 || len(sent.GetRouteHints()) != 0 || sent.GetAllowSelfPayment() {
		t.Errorf("the request carries more than the guard's five fields: %v", sent)
	}
	// An invoice that names no amount is paid the amount asked for.
	inv, _ = mkInvoice(0, "")
	if res := g.pay(inv, 20_000, 200); res.Status != PaySucceeded || node.lastReq().GetAmtMsat() != 20_000 {
		t.Fatalf("an amountless invoice: %+v, sent amt_msat %d", res, node.lastReq().GetAmtMsat())
	}
	// The per-payment cap is on amount plus fee limit, and so is the window.
	inv, _ = mkInvoice(59_900, "")
	if res := g.pay(inv, 0, 200); res.Status != PayRefused || !strings.Contains(res.Reason, "per-payment cap") {
		t.Errorf("over the per-payment cap: %+v", res)
	}
	inv, _ = mkInvoice(39_900, "")
	if res := g.pay(inv, 0, 100); res.Status != PayRefused || !strings.Contains(res.Reason, "24-hour cap") {
		t.Errorf("over the 24-hour cap (60062 used of 100000): %+v", res)
	}
	if node.sent() != 2 {
		t.Errorf("LND was sent %d payments, want 2: a refused payment is not sent", node.sent())
	}
	if exp := node.exposure(); exp != 60_062 {
		t.Errorf("the node paid %d msat, want 60062", exp)
	}
}

// What the guard refuses, it refuses before anything is reserved or sent.
func TestPayRefusesWithoutReservingOrSending(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, nil)
	withAmount, _ := mkInvoice(10_000, "")
	amountless, _ := mkInvoice(0, "")
	expired, _ := mkInvoice(10_000, "g")
	amp, _ := mkInvoice(10_000, "z")
	for name, c := range map[string]struct {
		req  PayRequest
		want string
	}{
		"not an invoice":           {PayRequest{Invoice: "hello"}, "not a lightning invoice"},
		"one LND cannot decode":    {PayRequest{Invoice: "lnbc1qqqqqqqqqq"}, "cannot decode"},
		"an expired invoice":       {PayRequest{Invoice: expired}, "expired"},
		"an AMP invoice":           {PayRequest{Invoice: amp}, "AMP"},
		"an amount it already has": {PayRequest{Invoice: withAmount, AmtMsat: 5}, "without one"},
		"no amount at all":         {PayRequest{Invoice: amountless}, "amount is unknown"},
		"a negative fee limit":     {PayRequest{Invoice: withAmount, FeeLimitMsat: -1}, "out of range"},
		"a fee limit that wraps":   {PayRequest{Invoice: withAmount, FeeLimitMsat: maxMsat}, "out of range"},
		"a negative amount":        {PayRequest{Invoice: amountless, AmtMsat: -5}, "out of range"},
	} {
		if res := g.Pay(context.Background(), c.req); res.Status != PayRefused || !strings.Contains(res.Reason, c.want) {
			t.Errorf("%s: %+v, want a refusal naming %q", name, res, c.want)
		}
	}
	if err := g.DisableSending(); err != nil {
		t.Fatal(err)
	}
	if res := g.pay(withAmount, 0, 10); res.Status != PayRefused || !strings.Contains(res.Reason, "disabled") {
		t.Errorf("with sending disabled: %+v", res)
	}
	if r, s := g.used(); r != 0 || s != 0 || node.sent() != 0 {
		t.Errorf("after refusals only: reserved %d, spent %d, %d sent to LND", r, s, node.sent())
	}
}

// A payment the recipient holds is answered "in flight" when the wait is up
// and goes on without its caller. It is one payment however often it is
// asked for, and it is answered for afterwards from the guard's own record.
func TestAHeldPaymentGoesOnWithoutItsCaller(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, nil)
	inv, hash := mkInvoice(30_000, "h")
	if res := g.pay(inv, 0, 300); res.Status != PayInFlight || res.PaymentHash != hash {
		t.Fatalf("a held payment: %+v", res)
	}
	if r, _ := g.used(); r != 30_300 {
		t.Fatalf("reserved %d, want 30300", r)
	}
	if res := g.pay(inv, 0, 300); res.Status != PayInFlight || node.sent() != 1 {
		t.Fatalf("asked for again: %+v, and LND was sent %d payments", res, node.sent())
	}
	if res := g.Payment(strings.ToUpper(hash)); res.Status != PayInFlight {
		t.Fatalf("asked after: %+v", res)
	}
	node.settle(hash, true)
	eventually(t, "the payment to be booked", func() bool { return g.Payment(hash).Status == PaySucceeded })
	if r, s := g.used(); r != 0 || s != 30_031 {
		t.Fatalf("once settled: reserved %d, spent %d; want 0 and 30031", r, s)
	}
	if res := g.pay(inv, 0, 300); res.Status != PaySucceeded || res.Preimage == "" || node.sent() != 1 {
		t.Fatalf("asked for once more: %+v, and LND was sent %d payments", res, node.sent())
	}
	// A payment that failed may be tried again, and is then a new one.
	inv, hash = mkInvoice(10_000, "hq")
	g.pay(inv, 0, 100)
	node.settle(hash, false)
	eventually(t, "the failure to be heard", func() bool { return g.Payment(hash).Status == PayFailed })
	if r, s := g.used(); r != 0 || s != 30_031 {
		t.Fatalf("after a failed payment: reserved %d, spent %d", r, s)
	}
	if res := g.pay(inv, 0, 100); res.Status != PayInFlight || node.sent() != 3 {
		t.Fatalf("the failed invoice tried again: %+v, %d sent", res, node.sent())
	}
}

// The guard answers only for payments it made. Core cannot use it to learn
// about any other payment of the node.
func TestPaymentAnswersOnlyForItsOwn(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, nil)
	_, other := mkInvoice(5_000, "")
	node.plant(other, 5_000, lnrpc.Payment_SUCCEEDED, time.Now())
	if res := g.Payment(other); res.Status != PayUnknown || res.Preimage != "" || res.ValueMsat != 0 {
		t.Fatalf("a payment the node made by other means: %+v", res)
	}
}

// LND refuses some payments before it begins them. One it has paid, or is
// paying, the guard refuses itself, from LND's record, without asking for
// it. Any other the guard hears of on its own call; it does not take the
// error at its word, and releases the payment when LND's record has shown
// nothing of it twice, LookupAfter apart.
func TestLNDRefusesBeforeItBegins(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, func(c *Config) { c.LookupAfter, c.PayWait = 200*time.Millisecond, 5*time.Second })
	for _, st := range []lnrpc.Payment_PaymentStatus{lnrpc.Payment_SUCCEEDED, lnrpc.Payment_IN_FLIGHT, lnrpc.Payment_INITIATED} {
		inv, hash := mkInvoice(10_000, "")
		node.plant(hash, 10_000, st, time.Now().Add(-time.Hour))
		if res := g.pay(inv, 0, 100); res.Status != PayRefused || !strings.Contains(res.Reason, "already paid") {
			t.Fatalf("an invoice the node has as %v by other means: %+v", st, res)
		}
	}
	if node.sent() != 0 {
		t.Fatalf("LND was asked to pay %d invoice(s) it has paid or is paying", node.sent())
	}
	// LND cannot be asked what it has: nothing is reserved or sent.
	node.setDown(true)
	inv, _ := mkInvoice(10_000, "")
	if res := g.pay(inv, 0, 100); res.Status != PayRefused || !strings.Contains(res.Reason, "cannot ask LND") {
		t.Fatalf("with LND's records out of reach: %+v", res)
	}
	node.setDown(false)
	if r, _ := g.used(); r != 0 || node.sent() != 0 {
		t.Fatalf("with LND's records out of reach: reserved %d, sent %d", r, node.sent())
	}

	inv, hash := mkInvoice(10_000, "r")
	started := time.Now()
	var res PayResult
	done := make(chan struct{})
	go func() { res = g.pay(inv, 0, 100); close(done) }()
	eventually(t, "LND to have refused", func() bool { return node.sent() == 1 })
	time.Sleep(50 * time.Millisecond)
	if r, _ := g.used(); r != 10_100 {
		t.Fatalf("on LND's error alone, before its record was seen twice: reserved %d, want 10100", r)
	}
	<-done
	if res.Status != PayRefused || !strings.Contains(res.Reason, "self-payments not allowed") {
		t.Fatalf("an invoice LND turns down: %+v", res)
	}
	if took := time.Since(started); took < 200*time.Millisecond {
		t.Fatalf("released after %v, before LookupAfter had passed between two looks", took)
	}
	if r, s := g.used(); r != 0 || s != 0 {
		t.Fatalf("after the refusals: reserved %d, spent %d", r, s)
	}
	if res := g.Payment(hash); res.Status != PayRefused {
		t.Fatalf("the refused payment afterwards: %+v", res)
	}
	// The same, of an invoice that failed before: LND still shows that
	// attempt's record, which is not this payment's. It is not read as
	// "this payment failed", at once and for the old attempt's reason.
	inv, hash = mkInvoice(10_000, "r")
	node.plant(hash, 10_000, lnrpc.Payment_FAILED, time.Now().Add(-time.Hour))
	started = time.Now()
	res = g.pay(inv, 0, 100)
	if res.Status != PayRefused || !strings.Contains(res.Reason, "self-payments not allowed") {
		t.Fatalf("an invoice LND turns down, with a failed attempt on record: %+v", res)
	}
	if took := time.Since(started); took < 200*time.Millisecond {
		t.Fatalf("settled after %v on the record of an earlier attempt", took)
	}
}

// An error on the guard's call is not proof that LND did not begin the
// payment, whatever its code: it can come from somewhere between the two.
// The payment stays reserved while LND's record shows it, and is booked if
// it is paid. That holds when the record appears only after the error, and
// when LND answers "already exists" for a payment that is the guard's own.
func TestAnErrorIsNotTakenForARefusal(t *testing.T) {
	for name, code := range map[string]codes.Code{"unknown": codes.Unknown, "invalid argument": codes.InvalidArgument,
		"failed precondition": codes.FailedPrecondition, "already exists": codes.AlreadyExists} {
		for _, late := range []bool{false, true} {
			node := newFakeNode()
			g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, func(c *Config) { c.LookupAfter, c.PayWait = 300*time.Millisecond, 50*time.Millisecond })
			node.mu.Lock()
			node.sendErr, node.sendErrFirst = status.Error(code, "something in between"), late
			if late {
				node.recordDelay = 100 * time.Millisecond
			}
			node.mu.Unlock()
			inv, hash := mkInvoice(20_000, "h")
			if res := g.pay(inv, 0, 200); res.Status != PayInFlight {
				t.Fatalf("%s, late %v: %+v, want in flight", name, late, res)
			}
			eventually(t, "LND to have the payment", func() bool { return node.record(hash) != nil })
			time.Sleep(500 * time.Millisecond) // well past the second look
			g.resolvePayments(context.Background())
			if r, s := g.used(); r != 20_200 || s != 0 {
				t.Fatalf("%s, late %v: with the payment in flight on the node: reserved %d, spent %d; want 20200, 0", name, late, r, s)
			}
			node.settle(hash, true)
			g.resolvePayments(context.Background())
			if r, s := g.used(); r != 0 || s != 20_021 {
				t.Fatalf("%s, late %v: once paid: reserved %d, spent %d; want 0, 20021", name, late, r, s)
			}
			if res := g.Payment(hash); res.Status != PaySucceeded {
				t.Fatalf("%s, late %v: %+v", name, late, res)
			}
		}
	}
}

// When a payment's stream breaks, the payment may still be in flight. It
// stays reserved until LND's record says how it ended.
func TestABrokenStreamLeavesThePaymentReserved(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 200_000, nil)
	paid, paidHash := mkInvoice(30_000, "h")
	lost, lostHash := mkInvoice(20_000, "h")
	g.pay(paid, 0, 300)
	g.pay(lost, 0, 200)
	node.breakStreams()
	time.Sleep(400 * time.Millisecond) // past LookupAfter
	g.resolvePayments(context.Background())
	if r, s := g.used(); r != 50_500 || s != 0 {
		t.Fatalf("with both in flight and no stream: reserved %d, spent %d; want 50500 and 0", r, s)
	}
	node.settle(paidHash, true)
	node.settle(lostHash, false)
	// LND cannot be asked: nothing changes.
	node.mu.Lock()
	node.down = true
	node.mu.Unlock()
	g.resolvePayments(context.Background())
	if r, _ := g.used(); r != 50_500 {
		t.Fatalf("while LND cannot be asked: reserved %d, want 50500", r)
	}
	node.mu.Lock()
	node.down = false
	node.mu.Unlock()
	g.resolvePayments(context.Background())
	if r, s := g.used(); r != 0 || s != 30_031 {
		t.Fatalf("once LND has answered: reserved %d, spent %d; want 0 and 30031", r, s)
	}
	if a, b := g.Payment(paidHash), g.Payment(lostHash); a.Status != PaySucceeded || b.Status != PayFailed {
		t.Fatalf("the two payments: %+v, %+v", a, b)
	}
}

// A guard that stops and starts again has its reservations from disk, and
// follows each to its end. One whose payment LND has not written down yet
// is not taken for a payment that never began.
func TestARestartedGuardFollowsItsPayments(t *testing.T) {
	dir := t.TempDir()
	node := newFakeNode()
	g := newPayGuard(t, dir, node, 60_000, 200_000, nil)
	held, heldHash := mkInvoice(30_000, "h")
	g.pay(held, 0, 300)
	// A second payment reaches LND as the guard dies: LND takes its time
	// to write it down, and the guard is back before it has.
	node.mu.Lock()
	node.recordDelay = 250 * time.Millisecond
	node.mu.Unlock()
	late, lateHash := mkInvoice(20_000, "h")
	go g.pay(late, 0, 200)
	eventually(t, "the second payment to reach LND", func() bool { return node.sent() == 2 })
	g.kill()

	g = newPayGuard(t, dir, node, 60_000, 200_000, nil)
	if r, _ := g.used(); r != 50_500 {
		t.Fatalf("after the restart: reserved %d, want 50500", r)
	}
	if node.record(lateHash) != nil {
		t.Fatal("the test is out of step: LND has already recorded the second payment")
	}
	g.resolvePayments(context.Background()) // "not found" of the second, which is young
	if r, _ := g.used(); r != 50_500 {
		t.Fatalf("LND had not yet recorded a payment, and the guard let its reservation go: %d reserved", r)
	}
	eventually(t, "LND to record the second payment", func() bool { return node.record(lateHash) != nil })
	time.Sleep(350 * time.Millisecond) // both are past LookupAfter now
	g.resolvePayments(context.Background())
	if r, _ := g.used(); r != 50_500 {
		t.Fatalf("with both in flight: reserved %d, want 50500", r)
	}
	node.settle(heldHash, true)
	node.settle(lateHash, true)
	g.resolvePayments(context.Background())
	if r, s := g.used(); r != 0 || s != 30_031+20_021 {
		t.Fatalf("once both settled: reserved %d, spent %d", r, s)
	}
}

// A reservation LND has nothing of (no record, or only the record that was
// there before the guard asked) is settled when LND has shown that twice.
// What LND shows the first time is not enough, however old the reservation
// is, and a record that has changed since is the payment's own.
//
// How it is settled depends on what the guard heard. If LND answered the
// guard's call with an error, it refused, and the reservation is given back.
// If the guard heard nothing (its call broke, or it was restarted), the
// payment may never have reached LND, or LND may have made it and its record
// been deleted since. The guard cannot tell, so it does not give the
// reservation back: it stays counted as spent until it is a day old, the
// payment is published as unresolved, and the operator settles it.
func TestAReservationWithNoPaymentBehindIt(t *testing.T) {
	dir := t.TempDir()
	node := newFakeNode()
	g := newPayGuard(t, dir, node, 60_000, 200_000, nil)
	_, never := mkInvoice(10_000, "")
	_, stale := mkInvoice(10_000, "")
	_, paid := mkInvoice(10_000, "")
	_, retried := mkInvoice(10_000, "")
	_, turned := mkInvoice(10_000, "")
	long := time.Now().Add(-time.Hour)
	node.plant(stale, 10_000, lnrpc.Payment_FAILED, long)
	node.plant(retried, 10_000, lnrpc.Payment_FAILED, long)
	failedBefore := markOf(node.record(stale))
	retriedBefore := markOf(node.record(retried))
	// Something paid this one after the guard had looked and before LND
	// took the guard's call. It cannot be told from the guard's own.
	node.plant(paid, 10_000, lnrpc.Payment_SUCCEEDED, long)
	// And this one is the guard's own new attempt, of which LND kept the
	// first attempt's index and creation time: only the attempt is new.
	node.setStatus(retried, lnrpc.Payment_IN_FLIGHT)
	node.attempt(retried)
	g.stateMu.Lock()
	for h, before := range map[string]mark{never: {}, stale: failedBefore, paid: {}, retried: retriedBefore} {
		// Old reservations: age is not what decides.
		g.payments[h] = &payment{hash: h, msat: 10_100, at: long, before: before, done: make(chan struct{})}
	}
	// This one LND turned down on the guard's own call.
	g.payments[turned] = &payment{hash: turned, msat: 10_100, at: long, decisive: true, why: "no", done: make(chan struct{})}
	g.stateMu.Unlock()
	g.resolvePayments(context.Background())
	if r, s := g.used(); r != 40_400 || s != 10_000 {
		t.Fatalf("after one look: reserved %d, spent %d; want 40400 (never, stale, retried, turned), 10000 (paid)", r, s)
	}
	g.resolvePayments(context.Background())
	if r, _ := g.used(); r != 40_400 {
		t.Fatalf("after a second look at once: reserved %d, want 40400", r)
	}
	eventually(t, "the three with nothing behind them to be settled", func() bool { r, _ := g.used(); return r == 10_100 })
	if a, b, c, d, e := g.Payment(never), g.Payment(stale), g.Payment(paid), g.Payment(retried), g.Payment(turned); a.Status != PayUnresolved || b.Status != PayUnresolved ||
		c.Status != PaySucceeded || d.Status != PayInFlight || e.Status != PayRefused || e.Reason != "no" {
		t.Fatalf("the five: %+v, %+v, %+v, %+v, %+v", a, b, c, d, e)
	}
	// What LND refused is given back. What the guard cannot account for
	// stays counted, from when it was reserved, and is published.
	if _, s := g.used(); s != 10_000+2*10_100 {
		t.Fatalf("spent %d, want 30200: the payment made and the two unresolved", s)
	}
	st := g.snapshot()
	if len(st.Unresolved) != 2 || st.Unresolved[0].Msat != 10_100 || (st.Unresolved[0].Hash != never && st.Unresolved[0].Hash != stale) {
		t.Fatalf("published as unresolved: %+v", st.Unresolved)
	}
	g.stateMu.Lock()
	for _, e := range g.state.Ledger {
		if (e.Hash == never || e.Hash == stale) && (!e.Unresolved || !e.At.Equal(long)) {
			t.Errorf("ledger entry of an unresolved payment: %+v, want it marked and counted from %v", e, long)
		}
	}
	g.stateMu.Unlock()
	// A request to pay one of them again is a new payment: the invoice was
	// not paid as far as anyone can show.
	if res := g.pay("lnfake"+never+"x10000", 0, 100); res.Status != PaySucceeded {
		t.Fatalf("a new request for an unresolved payment's invoice: %+v", res)
	}
	// The operator settles the other, on the node having no record: the
	// answer changes, and what was counted stays counted.
	rig := &releaseRig{t: t, g: g}
	if out := rig.release(stale); !out.Released || !strings.Contains(out.Result, "stays counted") {
		t.Fatalf("the operator, of a payment with a failed record from before: %+v", out)
	}
	if res := g.Payment(stale); res.Status != PayFailed {
		t.Fatalf("after the operator: %+v", res)
	}
	if _, s := g.used(); s != 10_000+2*10_100+10_011 {
		t.Fatalf("after the operator and the new payment: spent %d, want 40211", s)
	}
	// A record seen in between undoes the first look.
	_, flicker := mkInvoice(10_000, "")
	g.stateMu.Lock()
	fp := &payment{hash: flicker, msat: 10_100, at: long, done: make(chan struct{})}
	g.payments[flicker] = fp
	g.stateMu.Unlock()
	g.resolvePayments(context.Background())
	node.plant(flicker, 10_000, lnrpc.Payment_IN_FLIGHT, time.Now())
	time.Sleep(400 * time.Millisecond)
	g.resolvePayments(context.Background())
	if res := g.Payment(flicker); res.Status != PayInFlight {
		t.Fatalf("a payment LND recorded between two looks: %+v", res)
	}
	node.forget(flicker)
	g.resolvePayments(context.Background())
	if res := g.Payment(flicker); res.Status != PayInFlight {
		t.Fatalf("absent again, seen once since the record: %+v", res)
	}
	eventually(t, "it to be settled after two looks", func() bool { return g.Payment(flicker).Status == PayUnresolved })
	// The operator settles it with the node still showing nothing: put down
	// as failed for whoever asked, and counted as before.
	_, before := g.used()
	if out := rig.release(flicker); !out.Released || !strings.Contains(out.Result, "no record") || !strings.Contains(out.Result, "stays counted") {
		t.Fatalf("the operator, of an unresolved payment the node has no record of: %+v", out)
	}
	if _, after := g.used(); after != before || g.Payment(flicker).Status != PayFailed {
		t.Fatalf("after the operator: spent %d (was %d), payment %+v", after, before, g.Payment(flicker))
	}
	if st := g.snapshot(); len(st.Unresolved) != 0 {
		t.Fatalf("still published as unresolved: %+v", st.Unresolved)
	}
}

// The two requests as core makes them, over the socket's handler.
func TestPayAndPaymentOverTheSocket(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 100_000, nil)
	inv, hash := mkInvoice(12_000, "")
	ask := func(typ, params string) PayResult {
		t.Helper()
		out, err := g.handle(context.Background(), ipc.Request{Type: typ, Params: json.RawMessage(params)})
		if err != nil {
			t.Fatalf("%s %s: %v", typ, params, err)
		}
		return out.(PayResult)
	}
	if res := ask("pay", `{"invoice":"`+inv+`","fee_limit_msat":120}`); res.Status != PaySucceeded || res.PaymentHash != hash {
		t.Fatalf("pay: %+v", res)
	}
	if res := ask("payment", `{"payment_hash":"`+hash+`"}`); res.Status != PaySucceeded || res.FeeMsat != 13 {
		t.Fatalf("payment: %+v", res)
	}
	// A field core has no business sending changes nothing: it is not read.
	inv, _ = mkInvoice(1_000, "")
	if res := ask("pay", `{"invoice":"`+inv+`","fee_limit_msat":10,"amp":true,"dest":"00","timeout_seconds":1}`); res.Status != PaySucceeded || node.lastReq().GetAmp() || node.lastReq().GetTimeoutSeconds() != payTimeoutSeconds {
		t.Fatalf("pay with fields of the caller's own: %+v, sent %v", res, node.lastReq())
	}
	if _, err := g.handle(context.Background(), ipc.Request{Type: "pay", Params: json.RawMessage(`[1]`)}); err == nil {
		t.Fatal("a pay request that is not an object was accepted")
	}
}

func TestPaymentsInFlightAreLimited(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 200_000, func(c *Config) { c.MaxPaymentsInFlight = 2 })
	for i := 0; i < 2; i++ {
		inv, _ := mkInvoice(1_000, "h")
		if res := g.pay(inv, 0, 10); res.Status != PayInFlight {
			t.Fatalf("payment %d: %+v", i+1, res)
		}
	}
	inv, _ := mkInvoice(1_000, "h")
	if res := g.pay(inv, 0, 10); res.Status != PayRefused || !strings.Contains(res.Reason, "in flight") {
		t.Fatalf("a third: %+v", res)
	}
}

// The two limits are the operator's to set, with the caps and by the same
// ceremony. What is set is what is enforced and what is published; what is
// out of range is refused whole, caps and all; and an authorization that
// names neither goes back to the defaults.
func TestTheOperatorSetsTheLimits(t *testing.T) {
	node := newFakeNode()
	dir := t.TempDir()
	g := newPayGuard(t, dir, node, 60_000, 200_000, func(c *Config) { c.PayWait = 10 * time.Second })
	n := 0
	authorize := func(a Authorization) {
		t.Helper()
		n++
		a.ID, a.CreatedAt, a.ExpiresAt, a.Enabled = strconv.Itoa(n), time.Now(), time.Now().Add(time.Hour), true
		raw, _ := json.Marshal(a)
		if err := os.WriteFile(g.authPath(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		g.applyAuthorization()
	}
	published := func() (wait, most int, maxPayment int64) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(g.cfg.CredentialsDir, "status.json"))
		if err != nil {
			t.Fatal(err)
		}
		var st Status
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		return st.PayWaitSeconds, st.MaxPaymentsInFlight, st.MaxPaymentMsat
	}
	if wait, most, _ := published(); wait != 10 || most != DefaultPaymentsInFlight {
		t.Fatalf("before any authorization: wait %d s, %d in flight; want this guard's defaults, 10 and %d", wait, most, DefaultPaymentsInFlight)
	}

	authorize(Authorization{MaxPaymentMsat: 50_000, Max24hMsat: 200_000, PayWaitSeconds: int(MinPayWait / time.Second), MaxPaymentsInFlight: 1})
	if wait, most, maxPayment := published(); wait != 5 || most != 1 || maxPayment != 50_000 {
		t.Fatalf("published: wait %d s, %d in flight, cap %d; want 5, 1, 50000", wait, most, maxPayment)
	}
	if g.payWait() != 5*time.Second {
		t.Fatalf("the wait in force is %v, want 5s", g.payWait())
	}
	// Out of range, either way, is refused whole.
	for _, bad := range []Authorization{
		{PayWaitSeconds: int(MinPayWait/time.Second) - 1},
		{PayWaitSeconds: int(MaxPayWait/time.Second) + 1},
		{PayWaitSeconds: -1},
		{MaxPaymentsInFlight: MaxPaymentsInFlight + 1},
		{MaxPaymentsInFlight: -1},
	} {
		bad.MaxPaymentMsat, bad.Max24hMsat = 60_000, 200_000
		authorize(bad)
		if wait, most, maxPayment := published(); wait != 5 || most != 1 || maxPayment != 50_000 {
			t.Fatalf("after %+v: wait %d s, %d in flight, cap %d; an authorization out of range changed something", bad, wait, most, maxPayment)
		}
		if _, err := os.Stat(g.authPath()); err == nil {
			t.Fatalf("the refused authorization %+v was left in place", bad)
		}
	}
	// One in flight, and a second is refused.
	held, hash := mkInvoice(1_000, "h")
	g.stateMu.Lock()
	g.state.PayWaitSeconds = 1 // below what an authorization may say, to keep this short
	g.stateMu.Unlock()
	start := time.Now()
	if res := g.pay(held, 0, 10); res.Status != PayInFlight {
		t.Fatalf("a held payment: %+v", res)
	}
	if took := time.Since(start); took < 900*time.Millisecond || took > 5*time.Second {
		t.Fatalf("the caller was kept %v; the operator's wait is 1 s and this guard's default 10 s", took)
	}
	other, _ := mkInvoice(1_000, "")
	if res := g.pay(other, 0, 10); res.Status != PayRefused || !strings.Contains(res.Reason, "in flight") {
		t.Fatalf("a second payment with the limit at one: %+v", res)
	}
	// The limits outlast the process, and a payment in flight outlasts a
	// change to them.
	g2, err := New(g.cfg)
	if err != nil {
		t.Fatal(err)
	}
	g2.stateMu.Lock()
	wait, most := g2.payWaitLocked(), g2.maxPaymentsInFlightLocked()
	g2.stateMu.Unlock()
	if wait != time.Second || most != 1 {
		t.Fatalf("after a restart: wait %v, %d in flight; want 1s, 1", wait, most)
	}
	// An authorization that names neither goes back to the defaults.
	authorize(Authorization{MaxPaymentMsat: 60_000, Max24hMsat: 200_000})
	if wait, most, maxPayment := published(); wait != 10 || most != DefaultPaymentsInFlight || maxPayment != 60_000 {
		t.Fatalf("defaults: wait %d s, %d in flight, cap %d", wait, most, maxPayment)
	}
	if res := g.pay(other, 0, 10); res.Status != PaySucceeded {
		t.Fatalf("a second payment with the limit back at its default: %+v", res)
	}
	node.settle(hash, true)
	eventually(t, "the held payment to end", func() bool { r, _ := g.used(); return r == 0 })
}

// A request to pay is one message of at most ipc.MaxFrame, and the invoice
// is nearly all of it. The longest invoice core passes on is the longest LND
// reads, and a request for it fits; one byte more is refused before it is
// sent anywhere.
func TestTheLongestInvoiceFitsOneRequest(t *testing.T) {
	inv := "ln" + strings.Repeat("q", lnd.MaxBolt11-2)
	if _, err := lnd.NormalizeBolt11(inv); err != nil {
		t.Fatalf("an invoice of %d characters: %v", len(inv), err)
	}
	if _, err := lnd.NormalizeBolt11(inv + "q"); err == nil {
		t.Fatalf("an invoice of %d characters was accepted", len(inv)+1)
	}
	params, _ := json.Marshal(PayRequest{Invoice: inv, AmtMsat: maxMsat, FeeLimitMsat: maxMsat})
	raw, _ := json.Marshal(ipc.Request{ID: math.MaxUint64, Type: "pay", Params: params})
	if len(raw) > ipc.MaxFrame {
		t.Fatalf("a request to pay the longest invoice is %d bytes; a request may be %d", len(raw), ipc.MaxFrame)
	}
}

// Core asks over one connection, and every payment in flight may have a
// caller waiting on it there. The socket takes as many requests at once as
// the operator may allow payments, and a question asked meanwhile besides:
// at the socket's usual limit of 32 the connection was closed under them,
// and every caller left without an answer.
func TestTheSocketTakesAsManyCallersAsPayments(t *testing.T) {
	node := newFakeNode()
	sockDir, err := os.MkdirTemp("/tmp", "li")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	g := newPayGuard(t, t.TempDir(), node, 60_000, 10_000_000, func(c *Config) {
		c.SocketPath, c.PayWait = filepath.Join(sockDir, "g.sock"), 500*time.Millisecond
	})
	g.stateMu.Lock()
	g.state.MaxPaymentsInFlight = MaxPaymentsInFlight
	g.stateMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	c := &ipc.Client{Path: g.cfg.SocketPath, Timeout: 3 * time.Second}
	defer c.Close()
	eventually(t, "the socket", func() bool { return c.Call(ctx, "status", nil, nil) == nil })

	const callers = MaxPaymentsInFlight
	results := make(chan string, callers)
	for i := 0; i < callers; i++ {
		go func() {
			inv, _ := mkInvoice(1_000, "h")
			var res PayResult
			if err := c.CallWithin(ctx, 5*time.Second, "pay", PayRequest{Invoice: inv, FeeLimitMsat: 10}, &res); err != nil {
				results <- "no answer: " + err.Error()
				return
			}
			results <- res.Status
		}()
	}
	// A question asked while they all wait.
	eventually(t, "every payment to be in flight", func() bool { r, _ := g.used(); return r == callers*1_010 })
	var st Status
	if err := c.Call(ctx, "status", nil, &st); err != nil || len(st.PaymentsInFlight) != callers {
		t.Fatalf("status with %d callers waiting: %d in flight, %v", callers, len(st.PaymentsInFlight), err)
	}
	for i := 0; i < callers; i++ {
		if got := <-results; got != PayInFlight {
			t.Fatalf("caller %d: %s", i+1, got)
		}
	}
}

// Whatever is asked of the guard, in whatever order and several at once,
// while the operator lowers and raises the caps, turns sending off and on,
// changes how many payments may be in flight and releases payments, with the
// guard killed and restarted, LND's streams broken, its answers replaced by
// errors, its HTLCs failing and being sent again, and its records of new
// attempts kept under the first attempt's index and time:
//
//   - the node never has more out, or on its way out, than the guard counts,
//     but for what the operator released;
//   - what the guard counts never grows past the cap in force, by more than
//     the per-payment cap at a time, or at all while sending is off or as
//     many payments are in flight as may be;
//   - and when everything has ended, what the guard has booked is what the
//     node paid, to the msat, released payments included.
//
// Some seeds begin with the books of a version before 0.2.0:0.
func TestNothingAskedOfTheGuardExceedsTheCap(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a while")
	}
	short(t, 20*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond)
	const topPayment, top24h = 30_000, 1_500_000
	for seed := int64(1); seed <= 12; seed++ {
		t.Run("seed "+strconv.FormatInt(seed, 10), func(t *testing.T) {
			t.Parallel()
			nothingExceedsTheCap(t, seed, topPayment, top24h)
		})
	}
}

func nothingExceedsTheCap(t *testing.T, seed int64, topPayment, top24h int64) {
	rnd := mrand.New(mrand.NewSource(seed))
	dir := t.TempDir()
	node := newFakeNode()
	node.keepFirst = seed%2 == 0
	adjust := func(c *Config) {
		c.LookupAfter, c.PayWait, c.MaxPaymentsInFlight = 120*time.Millisecond, 5*time.Millisecond, 8
	}
	var invoices []string
	if seed%3 == 0 {
		// What 0.1.5:0 left: a payment it held a reservation for, and
		// one it had booked while it was in flight.
		a, b := hashOf("a1"), hashOf("b2")
		at := time.Now().Add(-time.Minute).UTC()
		old := `{"sending_enabled":true,"max_payment_msat":30000,"max_24h_msat":1500000,
			"ledger":[{"at":"` + at.Format(time.RFC3339Nano) + `","msat":30300,"payment_hash":"` + b + `"}],
			"reservations":[{"at":"` + at.Format(time.RFC3339Nano) + `","msat":20200,"hash":"` + a + `"}]}`
		if err := os.MkdirAll(filepath.Join(dir, "guard"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "guard", "state.json"), []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		node.plant(a, 20_000, lnrpc.Payment_IN_FLIGHT, at.Add(-time.Second))
		node.plant(b, 30_000, lnrpc.Payment_IN_FLIGHT, at.Add(-time.Second))
		node.attempt(a)
		node.attempt(b)
	}
	g := newPayGuard(t, dir, node, topPayment, top24h, adjust)
	// What is in force, as the test knows it.
	capPayment, cap24h, most, sending := int64(topPayment), int64(top24h), 8, true
	released := map[string]bool{}
	var forgotten int64
	auths := 0
	// counted is what the guard counts against the window, without
	// what it booked for payments the node paid after their release.
	counted := func() (sum int64, inFlight int) {
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		sum = g.reservedLocked() + g.spentLocked(time.Now())
		for _, e := range g.state.Ledger {
			if released[e.Hash] {
				sum -= e.Msat
			}
		}
		return sum, g.inFlightLocked()
	}
	last, _ := counted()
	check := func(step int, what string, pays int) {
		t.Helper()
		// The guard's count is read first: it only ever runs ahead of the node.
		now, inFlight := counted()
		if exp := node.exposureBut(released); exp > now || now > top24h {
			t.Fatalf("seed %d, step %d (%s): the node has %d msat out, the guard counts %d, the highest cap was %d", seed, step, what, exp, now, top24h)
		}
		if grew := now - last; grew > 0 {
			switch {
			case pays == 0:
				t.Fatalf("seed %d, step %d (%s): the guard's count grew by %d msat and nothing was asked of it", seed, step, what, grew)
			case !sending:
				t.Fatalf("seed %d, step %d (%s): the guard's count grew by %d msat with sending off", seed, step, what, grew)
			case now > cap24h:
				t.Fatalf("seed %d, step %d (%s): the guard's count grew to %d msat, past the cap in force, %d", seed, step, what, now, cap24h)
			case grew > int64(pays)*capPayment:
				t.Fatalf("seed %d, step %d (%s): the guard's count grew by %d msat for %d payment(s), with a per-payment cap of %d", seed, step, what, grew, pays, capPayment)
			case inFlight > most:
				t.Fatalf("seed %d, step %d (%s): %d payments in flight after one was taken on, with at most %d allowed", seed, step, what, inFlight, most)
			}
		}
		last = now
	}
	newPayment := func() (inv string, amt, fee int64, flags string) {
		flags = []string{"", "", "h", "h", "hq", "q", "r", "z", "g"}[rnd.Intn(9)]
		msat := int64(rnd.Intn(40_000))
		inv, _ = mkInvoice(msat, flags)
		invoices = append(invoices, inv)
		if msat == 0 || rnd.Intn(10) == 0 {
			amt = int64(rnd.Intn(30_000)) - 100
		}
		fee = int64(rnd.Intn(3_000)) - 50
		if rnd.Intn(12) == 0 { // amounts no payment can have
			amt = []int64{maxMsat, maxMsat + 1, math.MaxInt64, math.MinInt64, -1}[rnd.Intn(5)]
		}
		if rnd.Intn(12) == 0 {
			fee = []int64{maxMsat, maxMsat + 1, math.MaxInt64, math.MinInt64}[rnd.Intn(4)]
		}
		return inv, amt, fee, flags
	}
	var releases, paidAfter int
	for step := 0; step < 400; step++ {
		what, pays := "", 0
		if rnd.Intn(3) == 0 { // LND does not stay down for long
			node.setDown(false)
		}
		switch k := rnd.Intn(32); {
		case k < 8: // a new payment
			inv, amt, fee, flags := newPayment()
			node.mu.Lock()
			node.recordDelay = time.Duration(rnd.Intn(3)) * 10 * time.Millisecond
			if rnd.Intn(6) == 0 { // an error that is not a refusal
				node.sendErr = status.Error([]codes.Code{codes.Unknown, codes.InvalidArgument, codes.FailedPrecondition, codes.AlreadyExists}[rnd.Intn(4)], "something in between")
				node.sendErrFirst = rnd.Intn(2) == 0
			}
			node.mu.Unlock()
			res := g.pay(inv, amt, fee)
			what, pays = "pay "+flags+": "+res.Status, 1
		case k < 11: // several at once, two of them for the same invoice
			n := 2 + rnd.Intn(5)
			type ask struct {
				inv      string
				amt, fee int64
			}
			asks := make([]ask, n)
			for i := range asks {
				asks[i].inv, asks[i].amt, asks[i].fee, _ = newPayment()
			}
			asks[n-1] = asks[0]
			node.mu.Lock()
			node.recordDelay = 0
			node.mu.Unlock()
			var wg sync.WaitGroup
			for _, a := range asks {
				wg.Add(1)
				go func() { defer wg.Done(); g.pay(a.inv, a.amt, a.fee) }()
			}
			wg.Wait()
			what, pays = "pay "+strconv.Itoa(n)+" at once", n
		case k < 14 && len(invoices) > 0: // one asked for before
			res := g.pay(invoices[rnd.Intn(len(invoices))], 0, int64(rnd.Intn(3_000)))
			what, pays = "pay again: "+res.Status, 1
		case k < 17: // a payment the node has in flight ends
			if open := node.unended(); len(open) > 0 {
				h := open[rnd.Intn(len(open))]
				node.attempt(h)
				node.settle(h, rnd.Intn(3) > 0)
				what = "settle"
			}
		case k < 19: // an HTLC comes back, or another goes out
			open := node.unended()
			if len(open) == 0 {
				break
			}
			h := open[rnd.Intn(len(open))]
			if rnd.Intn(2) == 0 {
				node.dropHTLC(h)
				what = "an HTLC fails"
			} else if rec := node.record(h); rec != nil && rec.GetStatus() == lnrpc.Payment_IN_FLIGHT {
				node.attempt(h)
				what = "a new attempt"
			}
		case k < 20:
			node.breakStreams()
			what = "streams break"
		case k < 22: // the guard is killed and comes back as it was
			g.kill()
			g = newPayGuard(t, dir, node, -1, -1, adjust)
			what = "restart"
		case k < 23:
			node.setDown(true)
			what = "LND down"
		case k < 25:
			g.resolvePayments(context.Background())
			what = "lookup"
		case k < 26: // the caps go down, over the socket
			p, d := capPayment-rnd.Int63n(capPayment/4+1), cap24h-rnd.Int63n(cap24h/4+1)
			if rnd.Intn(8) == 0 {
				p, d = rnd.Int63n(capPayment+1), rnd.Int63n(cap24h+1)
			}
			if p > d {
				p = d
			}
			if err := g.LowerCaps(p, d); err != nil {
				t.Fatalf("seed %d, step %d: lowering the caps to %d, %d: %v", seed, step, p, d, err)
			}
			capPayment, cap24h = p, d
			what = "caps lowered"
		case k < 27: // sending goes off, over the socket
			if err := g.DisableSending(); err != nil {
				t.Fatal(err)
			}
			sending = false
			what = "sending off"
		case k < 29: // the operator authorizes: caps, the latch, the limit
			auths++
			a := Authorization{ID: "a" + strconv.Itoa(auths), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Enabled: rnd.Intn(8) > 0,
				MaxPaymentMsat: topPayment/2 + rnd.Int63n(topPayment/2+1), Max24hMsat: top24h/2 + rnd.Int63n(top24h/2+1), MaxPaymentsInFlight: 2 + rnd.Intn(7)}
			if rnd.Intn(6) == 0 {
				a.MaxPaymentMsat, a.Max24hMsat, a.MaxPaymentsInFlight = rnd.Int63n(topPayment+1), rnd.Int63n(top24h+1), 1
			}
			if a.MaxPaymentMsat > a.Max24hMsat {
				a.MaxPaymentMsat = a.Max24hMsat
			}
			raw, _ := json.Marshal(a)
			if err := os.WriteFile(g.authPath(), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			g.applyAuthorization()
			capPayment, cap24h, most, sending = a.MaxPaymentMsat, a.Max24hMsat, a.MaxPaymentsInFlight, a.Enabled
			what = "authorization"
		case k < 31 && len(invoices) > 0: // the operator asks for a release
			hash, _, _, _ := parseInvoice(invoices[rnd.Intn(len(invoices))])
			if open := node.unended(); len(open) > 0 && rnd.Intn(4) > 0 {
				// Most often of a payment the node has not finished
				// with, whose HTLC has come back; and twice, some
				// time apart, as the guard requires.
				hash = open[rnd.Intn(len(open))]
				if rnd.Intn(4) > 0 {
					node.dropHTLC(hash)
				}
			}
			for i := 0; i < 2; i++ {
				auths++
				raw, _ := json.Marshal(Release{ID: "r" + strconv.Itoa(auths), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), PaymentHash: hash})
				if err := os.WriteFile(g.releasePath(), raw, 0o600); err != nil {
					t.Fatal(err)
				}
				g.applyRelease(context.Background())
				_ = os.Remove(g.releasePath())
				if out := g.snapshot().LastRelease; out != nil && out.PaymentHash == hash && out.Released && strings.Contains(out.Result, "on your word") {
					released[hash] = true
					releases++
				}
				time.Sleep(time.Duration(rnd.Intn(60)) * time.Millisecond)
			}
			// The record of a payment the guard has booked is deleted
			// from the node: nothing changes.
			if o := g.Payment(hash); o.Status == PaySucceeded && rnd.Intn(2) == 0 {
				if rec := node.record(hash); rec != nil && rec.GetStatus() == lnrpc.Payment_SUCCEEDED {
					forgotten += rec.GetValueMsat() + rec.GetFeeMsat()
					node.forget(hash)
				}
			}
			what = "release"
		default:
			time.Sleep(time.Duration(rnd.Intn(80)) * time.Millisecond)
			what = "time passes"
		}
		check(step, what, pays)
	}
	// Let everything end, and the two counts agree to the msat.
	node.mu.Lock()
	node.down = false
	node.mu.Unlock()
	time.Sleep(100 * time.Millisecond) // LND has written down the last payment it was sent
	for _, h := range node.unended() {
		node.attempt(h)
		node.settle(h, true)
	}
	eventually(t, "every payment to be settled", func() bool {
		g.resolvePayments(context.Background())
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		return len(g.payments) == 0
	})
	g.stateMu.Lock()
	for _, e := range g.state.Ledger {
		if released[e.Hash] {
			paidAfter++
		}
	}
	g.stateMu.Unlock()
	// What the guard counts without knowing (a payment it lost sight of,
	// which the node has no record of) is apart from what it booked.
	var unresolved int64
	g.stateMu.Lock()
	for _, e := range g.state.Ledger {
		if e.Unresolved {
			unresolved += e.Msat
		}
	}
	g.stateMu.Unlock()
	t.Logf("seed %d: the node was sent %d payments and paid %d msat; the operator released %d, of which the node then paid %d; %d msat of records deleted; %d msat counted for payments the node has no record of", seed, node.sent(), node.exposure()+forgotten, releases, paidAfter, forgotten, unresolved)
	if _, s := g.used(); s-unresolved != node.exposure()+forgotten {
		t.Fatalf("seed %d: at the end the guard has booked %d msat and the node paid %d", seed, s-unresolved, node.exposure()+forgotten)
	}
}

// One hash has one payment under it. The lookup claim keeps two admissions
// apart; the reservation itself refuses a second all the same, and says that
// nothing new was reserved, so that no second call is made to LND.
func TestAHashIsReservedOnce(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, nil)
	hash := hashOf("ab")
	first, _, fresh := g.reservePayment(hash, 10_100, mark{})
	if first == nil || !fresh {
		t.Fatalf("the first reservation: %v, fresh %v", first, fresh)
	}
	again, res, fresh := g.reservePayment(hash, 10_100, mark{})
	if again != first || fresh || res.Status != "" {
		t.Fatalf("a second reservation of the same hash: %p (first %p), fresh %v, %+v", again, first, fresh, res)
	}
	if reserved, _ := g.used(); reserved != 10_100 {
		t.Fatalf("reserved %d msat for one payment of 10100", reserved)
	}
	// And one the operator released is refused, not reserved again.
	g.stateMu.Lock()
	first.released, first.was, first.msat = true, first.msat, 0
	g.stateMu.Unlock()
	if p, res, fresh := g.reservePayment(hash, 10_100, mark{}); p != nil || fresh || res.Status != PayRefused {
		t.Fatalf("a reservation over a released payment: %v, fresh %v, %+v", p, fresh, res)
	}
}

// A reservation that cannot be written down is refused, and leaves the books
// as they were: what the guard knew of an earlier attempt at the invoice is
// still what it answers, and what it had seen of the node's record of that
// attempt does not count for the next one.
func TestAReservationThatCannotBeWrittenChangesNothing(t *testing.T) {
	node := newFakeNode()
	dir := t.TempDir()
	g := newPayGuard(t, dir, node, 60_000, 500_000, nil)
	inv, hash := mkInvoice(10_000, "q")
	if res := g.pay(inv, 0, 100); res.Status != PayFailed {
		t.Fatalf("the first attempt: %+v", res)
	}
	// A new attempt is reserved, and the watch kept on the old record ends.
	held, hhash := mkInvoice(10_000, "h")
	g.stateMu.Lock()
	g.quiet[hhash] = &quiet{since: time.Now().Add(-time.Hour)}
	g.stateMu.Unlock()
	if res := g.pay(held, 0, 100); res.Status != PayInFlight {
		t.Fatalf("a held payment: %+v", res)
	}
	g.stateMu.Lock()
	watched := g.quiet[hhash] != nil
	g.stateMu.Unlock()
	if watched {
		t.Fatal("what was seen of an earlier record is still counted for a new attempt")
	}
	// Now the state cannot be written: its directory is a file.
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	g.cfg.StateDir = blocked
	g.stateMu.Unlock()
	if res := g.pay(inv, 0, 100); res.Status != PayRefused || !strings.Contains(res.Reason, "cannot record") {
		t.Fatalf("a payment whose reservation cannot be written: %+v", res)
	}
	if res := g.Payment(hash); res.Status != PayFailed {
		t.Fatalf("what the guard says of the earlier attempt afterwards: %+v", res)
	}
	if reserved, _ := g.used(); reserved != 10_100 {
		t.Fatalf("reserved %d msat, want only the held payment's 10100", reserved)
	}
	if node.sent() != 2 {
		t.Fatalf("the node was sent %d payments, want the first two only", node.sent())
	}
}
