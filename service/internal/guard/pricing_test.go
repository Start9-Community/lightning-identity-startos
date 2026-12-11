package guard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndgrpc"
	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// The guard files a reservation under the invoice's payment hash and asks
// LND about that hash later. A request that names its payment in any other
// way is refused before anything is decoded or reserved: AMP above all,
// which LND files under an id of its own.
func TestPaymentIsNamedByItsInvoiceAlone(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	g.state.SendingEnabled, g.state.MaxPaymentMsat, g.state.Max24hMsat = true, 60_000_000, 120_000_000
	g.stateMu.Unlock()
	hash := make([]byte, 32)
	for name, c := range map[string]struct {
		req  *routerrpc.SendPaymentRequest
		want string
	}{
		"amp":          {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", Amp: true}, "AMP"},
		"payment_hash": {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", PaymentHash: hash}, "invoice alone"},
		"dest":         {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", Dest: make([]byte, 33)}, "invoice alone"},
		"payment_addr": {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", PaymentAddr: hash}, "invoice alone"},
		"no invoice":   {&routerrpc.SendPaymentRequest{Dest: make([]byte, 33), PaymentHash: hash, AmtMsat: 1000}, "no keysend"},
		// Nothing but what core sends, whatever it is.
		"route_hints":   {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", RouteHints: []*lnrpc.RouteHint{{HopHints: []*lnrpc.HopHint{{NodeId: "02", ChanId: 1}}}}}, "route_hints"},
		"max_parts":     {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", MaxParts: 16}, "max_parts"},
		"amt":           {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", Amt: 5}, "amt"},
		"fee_limit_sat": {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", FeeLimitSat: 5}, "fee_limit_sat"},
		"cltv_limit":    {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1", CltvLimit: 40}, "cltv_limit"},
		"too large":     {&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1" + strings.Repeat("q", maxSendRequest)}, "larger than any"},
	} {
		raw, _ := proto.Marshal(c.req)
		// No connection to LND is given: a request refused for its shape
		// never gets as far as asking LND to decode the invoice.
		fb := g.priceSendPayment(context.Background(), nil, 1, &lnrpc.RPCMessage{TypeName: "routerrpc.SendPaymentRequest", Serialized: raw})
		if !strings.HasPrefix(fb.GetError(), "guard:") || !strings.Contains(fb.GetError(), c.want) {
			t.Errorf("%s: %q, want a refusal naming %q", name, fb.GetError(), c.want)
		}
	}
	// A field this build of the guard has never heard of (number 999).
	raw, _ := proto.Marshal(&routerrpc.SendPaymentRequest{PaymentRequest: "lnbc1"})
	raw = append(raw, 0xb8, 0x3e, 0x01)
	if fb := g.priceSendPayment(context.Background(), nil, 2, &lnrpc.RPCMessage{TypeName: "routerrpc.SendPaymentRequest", Serialized: raw}); !strings.Contains(fb.GetError(), "does not know") {
		t.Errorf("an unknown field: %q", fb.GetError())
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if n := len(g.reservations); n != 0 {
		t.Errorf("%d reservation(s) made for refused requests", n)
	}
}

// What LND says of a reservation that was carried over is believed at once
// only if it is "succeeded". Everything else it might say of a payment not
// yet in its records waits until the reservation is old enough.
func TestACarriedOverReservationIsMarked(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	own := &reservation{msat: 1, hash: "aa", unsure: true} // an error on its own stream
	g.reservations[1] = own
	moved := &reservation{msat: 2, hash: "bb"}
	g.holdLocked(moved)
	if own.held || !moved.held || !moved.unsure {
		t.Fatalf("held: own=%v moved=%v; unsure: moved=%v", own.held, moved.held, moved.unsure)
	}
}

// A reservation moved out of LND's range of request ids keeps its amount,
// is marked for asking LND about, and leaves its old number free.
func TestReservationsLeaveLNDsRangeOfIDs(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	g.reservations[1] = &reservation{msat: 40_000, hash: "aa"}
	g.reservations[2] = &reservation{msat: 15_000, hash: "bb"}
	if moved := g.holdAllLocked(); moved != 2 {
		t.Fatalf("moved %d reservations, want 2", moved)
	}
	if got := g.reservedLocked(); got != 55_000 {
		t.Fatalf("reserved %d after the move, want 55000", got)
	}
	for id, r := range g.reservations {
		if id < heldIDBase || !r.unsure {
			t.Errorf("reservation %d (%s): still in LND's range, or not marked unsure", id, r.hash)
		}
	}
	// A second move finds nothing to do and loses nothing.
	if moved := g.holdAllLocked(); moved != 0 || len(g.reservations) != 2 {
		t.Fatalf("a second move: moved %d, %d reservations", moved, len(g.reservations))
	}
}

// A reservation is settled only while it is still the one filed under the
// number its settler found it under. A lookup on LND takes time, and by the
// time it answers the reservation may have been moved and its number given
// to another payment, which the answer says nothing about.
func TestAStaleAnswerSettlesNothing(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	asked := &reservation{msat: 40_000, hash: "aa"}
	g.stateMu.Lock()
	g.reservations[7] = asked
	// While LND is being asked about it, the middleware registers again:
	// the reservation moves, and a new payment is given its number.
	g.holdAllLocked()
	other := &reservation{msat: 15_000, hash: "bb"}
	g.reservations[7] = other
	g.stateMu.Unlock()

	g.release(7, asked, "an answer about the payment that used to be here")
	g.commit(7, asked, 40_000, "aa")
	g.stateMu.Lock()
	if g.reservations[7] != other || g.reservedLocked() != 55_000 || len(g.state.Ledger) != 0 {
		t.Fatalf("a stale answer settled something: %d reserved, %d in the ledger", g.reservedLocked(), len(g.state.Ledger))
	}
	g.stateMu.Unlock()

	// The same calls for the reservation that is there do settle it.
	g.release(7, other, "failed")
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if _, still := g.reservations[7]; still || g.reservedLocked() != 40_000 {
		t.Fatalf("the reservation under the number was not released: %d reserved", g.reservedLocked())
	}
}

// After a registration that worked, the guard is back in two seconds
// however many times LND has restarted; only attempts that fail in a row
// wait longer each time.
func TestRetryDelay(t *testing.T) {
	d := retryDelay(0, false, 0)
	for i, want := range []time.Duration{2, 4, 8, 16, 32, 64, 64} {
		if d != want*time.Second {
			t.Fatalf("attempt %d in a row: %v, want %v", i+1, d, want*time.Second)
		}
		d = retryDelay(d, false, 0)
	}
	// After a registration that had lasted, the time without a middleware
	// is as short as the guard can make it.
	if got := retryDelay(64*time.Second, true, settledAfter); got != 0 {
		t.Fatalf("after a registration that lasted: %v, want no wait", got)
	}
	if got := retryDelay(0, false, 0); got != 2*time.Second {
		t.Fatalf("after that, a first attempt that fails: %v, want 2s", got)
	}
	// One that ended as soon as it began is not answered with a loop.
	d = retryDelay(0, true, time.Millisecond)
	for i, want := range []time.Duration{100, 200, 400, 800, 1600, 1600} {
		if d != want*time.Millisecond {
			t.Fatalf("registration %d in a row that did not last: %v, want %v", i+1, d, want*time.Millisecond)
		}
		d = retryDelay(d, true, settledAfter-time.Millisecond)
	}
	// Each run starts from its own beginning, whatever came before.
	if got := retryDelay(32*time.Second, true, time.Millisecond); got != 100*time.Millisecond {
		t.Fatalf("a short registration after failed attempts: %v, want 100ms", got)
	}
	if got := retryDelay(1600*time.Millisecond, false, 0); got != 2*time.Second {
		t.Fatalf("a failed attempt after short registrations: %v, want 2s", got)
	}
	if got := retryDelay(1600*time.Millisecond, true, time.Minute); got != 0 {
		t.Fatalf("a registration that lasted, after short ones: %v, want no wait", got)
	}
}

// trackStub answers TrackPaymentV2 as the test says LND would.
type trackStub struct {
	routerrpc.RouterClient
	p   *lnrpc.Payment
	err error
}

type trackStream struct {
	grpc.ClientStream
	s *trackStub
}

func (t trackStream) Recv() (*lnrpc.Payment, error) { return t.s.p, t.s.err }

func (s *trackStub) TrackPaymentV2(context.Context, *routerrpc.TrackPaymentRequest, ...grpc.CallOption) (routerrpc.Router_TrackPaymentV2Client, error) {
	return trackStream{s: s}, nil
}

// For a reservation that was carried over, and is younger than LookupAfter,
// LND's "succeeded" is believed at once and nothing else is: "not found",
// "failed" and a record older than the request are each what LND also says
// of a payment whose record is still on its way. Once the reservation is
// old enough, or if it was never carried over, each of the three releases.
func TestAYoungCarriedOverReservationTakesOnlySuccess(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	now := time.Now()
	old := now.Add(-time.Hour).UnixNano()
	answers := map[string]*trackStub{
		"not found":       {err: status.Error(codes.NotFound, "payment isn't initiated")},
		"failed":          {p: &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_FAILED, CreationTimeNs: now.UnixNano()}},
		"an older record": {p: &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_FAILED, CreationTimeNs: old}},
		"older, paid":     {p: &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_SUCCEEDED, CreationTimeNs: old}},
		"in flight":       {p: &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_IN_FLIGHT, CreationTimeNs: now.UnixNano()}},
		"succeeded":       {p: &lnrpc.Payment{PaymentHash: hash, Status: lnrpc.Payment_SUCCEEDED, CreationTimeNs: now.UnixNano(), ValueMsat: 900, FeeMsat: 1}},
	}
	const reserved, spent, released = "reserved", "spent", "released"
	for _, c := range []struct {
		name         string
		held         bool
		age          time.Duration
		want         map[string]string
		wantSpentAmt int64
	}{
		{"carried over, young", true, time.Second, map[string]string{"not found": reserved, "failed": reserved, "an older record": reserved, "older, paid": reserved, "in flight": reserved, "succeeded": spent}, 901},
		{"carried over, old enough", true, 2 * time.Minute, map[string]string{"not found": released, "failed": released, "an older record": released, "older, paid": released, "in flight": reserved, "succeeded": spent}, 901},
		{"its own error, young", false, time.Second, map[string]string{"not found": released, "failed": released, "an older record": released, "older, paid": released, "in flight": reserved, "succeeded": spent}, 901},
	} {
		for answer, stub := range answers {
			dir := t.TempDir()
			g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
			if err != nil {
				t.Fatal(err)
			}
			r := &reservation{msat: 1000, at: now.Add(-c.age), hash: hash, unsure: true}
			id := uint64(7)
			g.stateMu.Lock()
			if c.held {
				g.holdLocked(r)
				id = heldIDBase
			} else {
				g.reservations[id] = r
			}
			g.stateMu.Unlock()
			g.resolveUnsure(context.Background(), &lndgrpc.Conn{Router: stub}, id, r)
			g.stateMu.Lock()
			got := released
			if g.reservations[id] == r {
				got = reserved
			} else if n := len(g.state.Ledger); n == 1 {
				got = spent
				if g.state.Ledger[0].Msat != c.wantSpentAmt {
					t.Errorf("%s, LND says %s: %d msat booked, want %d", c.name, answer, g.state.Ledger[0].Msat, c.wantSpentAmt)
				}
			}
			g.stateMu.Unlock()
			if got != c.want[answer] {
				t.Errorf("%s, LND says %s: %s, want %s", c.name, answer, got, c.want[answer])
			}
		}
	}
}

// An update on a SendPaymentV2 stream under a request id the guard holds
// nothing for is, almost always, about a payment it knows by its hash. One it
// knows nothing of is a payment LND is making that the guard never priced:
// it is counted, by a reservation that LND's record then settles.
func TestAPaymentTheGuardNeverPricedIsCounted(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	update := func(requestID uint64, hash string, st lnrpc.Payment_PaymentStatus) {
		raw, _ := proto.Marshal(&lnrpc.Payment{PaymentHash: hash, Status: st, ValueMsat: 5000, FeeMsat: 7})
		g.settleFromResponse(context.Background(), nil, requestID, &lnrpc.RPCMessage{MethodFullUri: methodSendPayment, TypeName: "lnrpc.Payment", Serialized: raw})
	}
	count := func() (n int, msat int64) {
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		for _, r := range g.reservations {
			n, msat = n+1, msat+r.msat
		}
		return
	}
	carried, settled, unknown := strings.Repeat("aa", 32), strings.Repeat("bb", 32), strings.Repeat("cc", 32)
	g.stateMu.Lock()
	g.holdLocked(&reservation{msat: 1000, at: time.Now(), hash: carried})
	g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: time.Now(), Msat: 2000, Hash: settled})
	g.stateMu.Unlock()

	// Known by its hash: carried over, or settled already. Nothing new.
	update(3, strings.ToUpper(carried), lnrpc.Payment_IN_FLIGHT)
	update(4, settled, lnrpc.Payment_SUCCEEDED)
	// A payment that failed spent nothing.
	update(5, unknown, lnrpc.Payment_FAILED)
	if n, msat := count(); n != 1 || msat != 1000 {
		t.Fatalf("after updates about payments the guard knows: %d reservations, %d msat", n, msat)
	}
	// Unknown, and not failed: counted, once however often LND says so.
	update(6, unknown, lnrpc.Payment_IN_FLIGHT)
	update(6, unknown, lnrpc.Payment_SUCCEEDED)
	if n, msat := count(); n != 2 || msat != 6007 {
		t.Fatalf("after an update about a payment the guard never priced: %d reservations, %d msat, want 2 and 6007", n, msat)
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	for id, r := range g.reservations {
		if r.hash == unknown && (id < heldIDBase || !r.held || !r.unsure) {
			t.Errorf("the reservation made for it is filed under %d, held %v, unsure %v", id, r.held, r.unsure)
		}
	}
}
