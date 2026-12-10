package guard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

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
	} {
		raw, _ := proto.Marshal(c.req)
		// No connection to LND is given: a request refused for its shape
		// never gets as far as asking LND to decode the invoice.
		fb := g.priceSendPayment(context.Background(), nil, 1, &lnrpc.RPCMessage{TypeName: "routerrpc.SendPaymentRequest", Serialized: raw})
		if !strings.HasPrefix(fb.GetError(), "guard:") || !strings.Contains(fb.GetError(), c.want) {
			t.Errorf("%s: %q, want a refusal naming %q", name, fb.GetError(), c.want)
		}
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if n := len(g.reservations); n != 0 {
		t.Errorf("%d reservation(s) made for refused requests", n)
	}
}
