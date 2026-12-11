package guard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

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
	d := retryDelay(0, false)
	for i, want := range []time.Duration{2, 4, 8, 16, 32, 64, 64} {
		if d != want*time.Second {
			t.Fatalf("attempt %d in a row: %v, want %vs", i+1, d, want)
		}
		d = retryDelay(d, false)
	}
	if got := retryDelay(64*time.Second, true); got != 2*time.Second {
		t.Fatalf("after a registration that worked: %v, want 2s", got)
	}
}
