package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip44"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guard"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// A payment hash is public: anyone who asks an identity's Lightning Address
// for an invoice has one. An invoice of this node's is settled in the ledger
// only when the invoice submitted is that invoice, never another one that
// merely carries its hash: such a copy can name any amount and any
// destination.
func TestSelfPayNeedsTheInvoiceItself(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	if _, err := r.svc.Adjust(r.alice, 50_000_000, "opening balance"); err != nil {
		t.Fatal(err)
	}
	bob, err := r.svc.NewIdentity(r.svc.Domains()[0], "bob", "Bob", "", false, 1000, 1_000_000_000, 100, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	bobConn := &store.Connection{ID: "c-bob", IdentityID: bob.ID, Label: "bob app", ClientPubkey: strings.Repeat("33", 32), Methods: nwc.AllMethods(), CreatedAt: time.Now()}
	if err := r.svc.Store().PutConnection(bobConn); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"amount": 1_000_000, "description": "an order"})
	var mi struct {
		Result struct {
			Invoice     string `json:"invoice"`
			PaymentHash string `json:"payment_hash"`
		} `json:"result"`
	}
	_ = json.Unmarshal(r.nwc.DispatchForTest(r.ctx, bob, bobConn, "make_invoice", raw), &mi)
	if mi.Result.Invoice == "" {
		t.Fatal("bob's invoice was not made")
	}
	hash := mi.Result.PaymentHash
	before, _ := r.svc.Balance(r.alice.ID)

	// Other invoices with bob's payment hash. None is bob's string, and the
	// last differs from it in nothing the ledger would count.
	for name, forged := range map[string]string{
		"a smaller amount":  "lnfakex1x" + hash,
		"a larger amount":   "lnfakex2000000x" + hash,
		"no amount, 1 msat": "lnfakex0x" + hash,
		"the same amount":   "lnfakex1000000x" + hash + "xfail",
	} {
		params := map[string]any{"invoice": forged}
		if strings.HasPrefix(forged, "lnfakex0x") {
			params["amount"] = 1
		}
		code, msg := r.call("pay_invoice", params)
		if code == "" {
			t.Errorf("%s: an invoice that only shares bob's payment hash was paid: %s", name, msg)
		}
	}
	inv, _ := r.svc.Store().GetInvoice(hash)
	if inv.State != store.InvoiceOpen {
		t.Errorf("bob's invoice is %s, want open", inv.State)
	}
	r.lnd.mu.Lock()
	canceled := r.lnd.invoices[hash].Canceled
	r.lnd.mu.Unlock()
	if canceled {
		t.Error("bob's invoice was cancelled on the node, so its real payer can no longer pay it")
	}
	if bb, _ := r.svc.Balance(bob.ID); bb.Received != 0 {
		t.Errorf("bob was credited %d msat", bb.Received)
	}
	if after, _ := r.svc.Balance(r.alice.ID); after.Available != before.Available {
		t.Errorf("alice's balance moved from %d to %d", before.Available, after.Available)
	}
	if _, err := r.svc.Store().GetPayment(hash); err == nil {
		t.Error("a payment was recorded for bob's hash")
	}

	// The invoice itself is still paid in the ledger, in any spelling.
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": "LIGHTNING:" + strings.ToUpper(mi.Result.Invoice)}); code != "" {
		t.Fatalf("bob's own invoice was refused: %s %s", code, msg)
	}
	if bb, _ := r.svc.Balance(bob.ID); bb.Received != 1_000_000 {
		t.Errorf("bob received %d msat for a 1000 sat invoice", bb.Received)
	}
}

// A connection that has been revoked stays revoked, whatever was running
// for it at that moment. A request ends by noting when the connection was
// last used; that note must not carry the rest of the record back with it.
func TestRevokeHoldsWhileARequestIsInFlight(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	old := core.SendWait
	core.SendWait = 600 * time.Millisecond
	defer func() { core.SendWait = old }()
	if _, err := r.svc.Adjust(r.alice, 50_000_000, "opening balance"); err != nil {
		t.Fatal(err)
	}
	clientSK := nostr.GeneratePrivateKey()
	clientPK, _ := nostr.GetPublicKey(clientSK)
	conn := &store.Connection{ID: "c-revoked", IdentityID: r.alice.ID, Label: "cut off", ClientPubkey: clientPK, Methods: nwc.AllMethods(), Notify: true, CreatedAt: time.Now()}
	if err := r.svc.Store().PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	ck, _ := nip44.GenerateConversationKey(r.alice.NWCPubkey, clientSK)
	request := func(method string, params map[string]any) *nostr.Event {
		body, _ := json.Marshal(map[string]any{"method": method, "params": params})
		enc, _ := nip44.Encrypt(string(body), ck)
		ev := &nostr.Event{Kind: nwc.KindRequest, CreatedAt: nostr.Timestamp(time.Now().Unix()), Content: enc, Tags: nostr.Tags{{"p", r.alice.NWCPubkey}, {"encryption", "nip44_v2"}}}
		if err := ev.Sign(clientSK); err != nil {
			t.Fatal(err)
		}
		return ev
	}

	// A payment the recipient holds keeps its request running.
	hold := makeHoldInvoice(1_000_000)
	done := make(chan struct{})
	go func() {
		r.nwc.HandleForTest(r.ctx, request("pay_invoice", map[string]any{"invoice": hold}), "")
		close(done)
	}()
	waitFor(t, "the payment is in flight", 5*time.Second, func() bool {
		_, err := r.svc.Store().GetPayment(strings.Split(hold, "x")[2])
		return err == nil
	})
	// The owner revokes the connection while it runs.
	if err := r.svc.RevokeConnection(conn.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not end")
	}
	got, err := r.svc.Store().GetConnection(conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RevokedAt == nil {
		t.Fatal("the request that was in flight put the connection back as it was: it is active again")
	}
	if got.LastUsedAt == nil {
		t.Error("the request did not note when the connection was last used")
	}

	// And a request that was already running when the connection was
	// revoked does not start a payment afterwards.
	stale, _ := r.svc.Store().GetConnection(conn.ID)
	stale.RevokedAt = nil // the copy a request loaded before the revocation
	if _, err := r.svc.PayInvoice(r.ctx, r.alice, stale, makeFakeInvoice(2_000_000, false), 0, ""); !errors.Is(err, core.ErrConnectionEnded) {
		t.Errorf("a payment for a connection revoked in the meantime: %v", err)
	}
	// Nor a payment in the ledger, of one of this node's own invoices.
	own := r.result(t, "make_invoice", map[string]any{"amount": 3_000_000})
	if _, err := r.svc.PayInvoice(r.ctx, r.alice, stale, own["invoice"].(string), 0, ""); !errors.Is(err, core.ErrConnectionEnded) {
		t.Errorf("a self-payment for a connection revoked in the meantime: %v", err)
	}
	if inv, _ := r.svc.Store().GetInvoice(own["payment_hash"].(string)); inv.State != store.InvoiceOpen {
		t.Errorf("the invoice is %s, want open", inv.State)
	}
}

// Rotating an identity's wallet key revokes every connection, and none of
// them comes back through a request that was running at the time.
func TestRotatedConnectionsStayRevoked(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	stale, err := r.svc.Store().GetConnection(r.conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.RotateNWCKey(r.alice); err != nil {
		t.Fatal(err)
	}
	// Whatever writes a copy from before the rotation, the revocation stays.
	used := time.Now().UTC()
	stale.LastUsedAt = &used
	_ = r.svc.Store().PutConnection(stale)
	if got, _ := r.svc.Store().GetConnection(r.conn.ID); got.RevokedAt == nil {
		t.Fatal("a copy from before the rotation made the connection active again")
	}
}

// The guard reserves a payment under its invoice's payment hash and asks LND
// about that hash when the outcome is unknown. LND keeps an AMP payment
// under another id, so for one of those "LND knows nothing of this hash"
// would be true while the payment is in flight. Core never asks for AMP; a
// compromised core could, and the guard refuses it.
func TestGuardRefusesAMP(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 120_000_000)
	amp := makeFakeInvoice(40_000_000, false) + "xamp"
	// The caller gives up after a moment; the recipient goes on holding
	// the payment.
	reply := r.sendDirect(t, map[string]any{"payment_request": amp, "fee_limit_msat": "400000", "amp": true}, "", 500*time.Millisecond)
	refused := strings.Contains(reply, "guard:")
	// The flag is refused on an invoice that is not an AMP invoice too:
	// LND would ignore it there, and the guard does not rely on that.
	if reply := r.sendDirect(t, map[string]any{"payment_request": makeFakeInvoice(1_000_000, false), "fee_limit_msat": "10000", "amp": true}, "", 2*time.Second); !strings.Contains(reply, "guard: AMP") {
		t.Errorf("amp on an ordinary invoice: %q", reply)
	}
	if !refused {
		// It was let through. Then at least the window must still hold it.
		time.Sleep(time.Second)
		gs, _ := r.svc.GuardStatus(r.ctx)
		reserved, _ := gs["reserved_msat"].(float64)
		t.Fatalf("the guard let an AMP payment through; of its 40,400,000 msat in flight, %d msat are still reserved", int64(reserved))
	}
	gs, _ := r.svc.GuardStatus(r.ctx)
	if reserved, _ := gs["reserved_msat"].(float64); reserved != 0 {
		t.Errorf("a refused payment left %v msat reserved", reserved)
	}
	r.grpc.mu.Lock()
	n := len(r.grpc.payments)
	r.grpc.mu.Unlock()
	if n != 0 {
		t.Errorf("the node started %d payment(s)", n)
	}
}

// A payer may send more than an invoice asks. Once it is settled, the
// identity's apps are told what arrived, which is what its balance counts.
func TestSettledInvoiceReportsWhatWasPaid(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	inv := r.result(t, "make_invoice", map[string]any{"amount": 1_000_000})
	hash := inv["payment_hash"].(string)
	if got := r.result(t, "lookup_invoice", map[string]any{"payment_hash": hash}); got["amount"] != float64(1_000_000) || got["state"] != "pending" {
		t.Fatalf("an open invoice: %v", got)
	}
	r.lnd.mu.Lock()
	r.lnd.invoices[hash].PaidMsat = 1_500_000
	r.lnd.mu.Unlock()
	r.lnd.settleSilently(hash, 0)
	got := r.result(t, "lookup_invoice", map[string]any{"payment_hash": hash})
	if got["state"] != "settled" || got["amount"] != float64(1_500_000) {
		t.Fatalf("a 1000 sat invoice paid with 1500 sats is reported as %v msat, %v", got["amount"], got["state"])
	}
	if bal := r.result(t, "get_balance", map[string]any{}); bal["balance"] != float64(1_500_000) {
		t.Fatalf("balance %v, want what was paid", bal["balance"])
	}
}

// sendDirect calls SendPaymentV2 on the node with the spend credential, as a
// compromised core would: no ledger, no budgets, whatever fields it likes.
// grpcTimeout, when set, is the caller's own deadline; hangUpAfter is how
// long the caller waits before it simply goes away. It returns what the
// node answered, or "" if the caller left first.
func (r *sendingRig) sendDirect(t *testing.T, body map[string]any, grpcTimeout string, hangUpAfter time.Duration) string {
	t.Helper()
	mac, err := os.ReadFile(filepath.Join(r.svc.Config().CredentialsDir, "spend.macaroon"))
	if err != nil {
		t.Error(err) // not Fatal: some tests send from a second goroutine
		return ""
	}
	ca, _ := os.ReadFile(r.lnd.caFile)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer client.CloseIdleConnections()
	body["timeout_seconds"], body["no_inflight_updates"] = 60, true
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(r.ctx, hangUpAfter)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", r.lnd.srv.URL+"/v2/router/send", bytes.NewReader(raw))
	req.Header.Set("Grpc-Metadata-macaroon", hex.EncodeToString(mac))
	if grpcTimeout != "" {
		req.Header.Set("Grpc-Timeout", grpcTimeout)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return buf.String()
}

// window is what the guard counts against the 24-hour cap: reserved, spent.
func (r *sendingRig) window() (reserved, spent int64) {
	gs, _ := r.svc.GuardStatus(r.ctx)
	a, _ := gs["reserved_msat"].(float64)
	b, _ := gs["spent_24h_msat"].(float64)
	return int64(a), int64(b)
}

// LND numbers its requests from 1 each time it starts, and the guard files
// a reservation under the number of the request that made it. A payment
// still in flight when LND restarts must keep its place in the window when
// a later request is handed the same number.
func TestReservationOutlivesAReusedRequestID(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	held := func(msat int64) string {
		inv := makeHoldInvoice(msat)
		// The caller goes away at once; the recipient holds the payment.
		r.sendDirect(t, map[string]any{"payment_request": inv, "fee_limit_msat": "0"}, "", 300*time.Millisecond)
		return strings.Split(inv, "x")[2]
	}
	reuse := func(id uint64) { // the next request LND numbers gets this id
		r.grpc.mu.Lock()
		r.grpc.nextReq = id - 1
		r.grpc.mu.Unlock()
	}
	// A payment that failed, for later: request 1.
	failed := makeFakeInvoice(1_000_000, true)
	r.sendDirect(t, map[string]any{"payment_request": failed, "fee_limit_msat": "0"}, "", 5*time.Second)
	first := held(10_000_000) // request 2
	if reserved, _ := r.window(); reserved != 10_000_000 {
		t.Fatalf("reserved %d msat after the first payment", reserved)
	}

	// The number comes round again, on a question about another payment:
	// TrackPaymentV2 answers with the same kind of message a payment's own
	// stream carries. That the other payment failed says nothing about
	// the one reserved under this number.
	direct, err := lnd.New(r.lnd.srv.URL, r.lnd.caFile, filepath.Join(r.svc.Config().CredentialsDir, "spend.macaroon"))
	if err != nil {
		t.Fatal(err)
	}
	reuse(2)
	if p, err := direct.TrackPayment(r.ctx, strings.Split(failed, "x")[2]); err != nil || p.Status != "FAILED" {
		t.Fatalf("tracking the failed payment: %+v, %v", p, err)
	}
	if reserved, _ := r.window(); reserved != 10_000_000 {
		t.Fatalf("an answer about another payment released a reservation: %d msat reserved, want 10000000", reserved)
	}

	// And again, on a new payment, while the guard's registration lasts.
	reuse(2)
	second := held(20_000_000)
	if reserved, _ := r.window(); reserved != 30_000_000 {
		t.Fatalf("a request with a reused number replaced a reservation: %d msat reserved, want 30000000", reserved)
	}

	// LND restarts: the registration ends, the count begins again, and the
	// payments in flight stay in flight.
	registrations := r.grpc.registrationCount()
	r.grpc.restart()
	waitFor(t, "middleware registered again", 15*time.Second, func() bool {
		return r.grpc.registrationCount() > registrations && r.grpc.registered() == guard.MiddlewareName
	})
	third := held(5_000_000)
	time.Sleep(time.Second) // several rounds of asking LND
	if reserved, spent := r.window(); reserved != 35_000_000 || spent != 0 {
		t.Fatalf("after a restart of LND: reserved %d, spent %d msat, want all three payments (35000000) reserved", reserved, spent)
	}

	// Each ends as LND says: two paid, one failed.
	r.grpc.release(first, true)
	r.grpc.release(second, false)
	r.grpc.release(third, true)
	waitFor(t, "the window follows LND", 5*time.Second, func() bool {
		reserved, spent := r.window()
		return reserved == 0 && spent == 10_001_000+5_001_000
	})
}

// A caller's deadline is the one way LND reports an error to the middleware
// while a payment is in flight. It is not a verdict: the payment stays
// reserved until LND says how it ended.
func TestADeadlineLeavesThePaymentReserved(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	inv := makeHoldInvoice(40_000_000)
	r.sendDirect(t, map[string]any{"payment_request": inv, "fee_limit_msat": "400000"}, "200m", 5*time.Second)
	time.Sleep(time.Second)
	if reserved, spent := r.window(); reserved != 40_400_000 || spent != 0 {
		t.Fatalf("after the caller's deadline: reserved %d, spent %d msat, want 40400000 reserved", reserved, spent)
	}
	// It can be repeated up to the cap and no further.
	for i := 0; i < 20; i++ {
		r.sendDirect(t, map[string]any{"payment_request": makeHoldInvoice(40_000_000), "fee_limit_msat": "400000"}, "100m", 5*time.Second)
	}
	if reserved, spent := r.window(); reserved+spent > 500_000_000 || reserved < 480_000_000 {
		t.Fatalf("held payments with deadlines: reserved %d, spent %d msat of a 500000000 cap", reserved, spent)
	}
	r.grpc.release(strings.Split(inv, "x")[2], true)
	waitFor(t, "the settled payment is counted", 5*time.Second, func() bool {
		_, spent := r.window()
		return spent == 40_001_000
	})
}

// The guard asks LND about a reservation only once it is old enough for
// LND to have written its record of the payment. Asked sooner, LND would
// say it knows of none, which reads as "never started", and the
// reservation of a payment about to go out would be given back.
func TestAYoungReservationIsNotAskedAbout(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	r.grpc.mu.Lock()
	r.grpc.recordDelay = 200 * time.Millisecond // two rounds of asking; the guard waits 300 ms
	r.grpc.mu.Unlock()
	inv := makeHoldInvoice(40_000_000)
	r.sendDirect(t, map[string]any{"payment_request": inv, "fee_limit_msat": "400000"}, "", time.Second)
	time.Sleep(500 * time.Millisecond)
	if reserved, _ := r.window(); reserved != 40_400_000 {
		t.Fatalf("reserved %d msat for a payment in flight, want 40400000", reserved)
	}
}

// A caller can end the guard's registration with LND, and the guard asks
// about every reservation the moment it is back. A payment LND has accepted but not yet
// written down must not be released on LND's "I know of none": the payment
// goes out a moment later, and would never be counted.
func TestACarriedOverReservationWaitsForLNDsRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	// A reservation is trusted to be in LND's records once it is ten
	// seconds old; here LND takes two and a half to write this one down,
	// and the guard is back, asking, at once.
	r := newSendingRigWith(t, 60_000_000, 500_000_000, func(c *guard.Config) { c.LookupAfter = 10 * time.Second })
	r.grpc.mu.Lock()
	r.grpc.recordDelay = 2500 * time.Millisecond
	r.grpc.mu.Unlock()
	inv := makeHoldInvoice(40_000_000)
	hash := strings.Split(inv, "x")[2]
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		r.sendDirect(t, map[string]any{"payment_request": inv, "fee_limit_msat": "400000"}, "", 8*time.Second)
	}()
	defer func() { <-sent }()
	waitFor(t, "the guard reserves the payment", 3*time.Second, func() bool {
		reserved, _ := r.window()
		return reserved == 40_400_000
	})
	recorded := func() bool {
		r.grpc.mu.Lock()
		defer r.grpc.mu.Unlock()
		return r.grpc.payments[hash] != nil
	}

	registrations := r.grpc.registrationCount()
	r.grpc.dropMiddleware()
	waitFor(t, "middleware registered again", 15*time.Second, func() bool {
		return r.grpc.registrationCount() > registrations && r.grpc.registered() == guard.MiddlewareName
	})
	time.Sleep(500 * time.Millisecond) // the guard has asked, several times
	if recorded() {
		t.Fatal("the test is out of step: LND has already recorded the payment")
	}
	if reserved, _ := r.window(); reserved != 40_400_000 {
		t.Fatalf("LND had not yet recorded the payment, and the guard let its reservation go: %d msat reserved", reserved)
	}
	waitFor(t, "LND records the payment", 5*time.Second, recorded)
	time.Sleep(500 * time.Millisecond)
	if reserved, spent := r.window(); reserved != 40_400_000 || spent != 0 {
		t.Fatalf("with the payment in flight: reserved %d, spent %d msat", reserved, spent)
	}
	// That it succeeded is believed at any age.
	r.grpc.release(hash, true)
	waitFor(t, "the settled payment is counted", 5*time.Second, func() bool {
		reserved, spent := r.window()
		return reserved == 0 && spent == 40_001_000
	})
}

// Between the guard's accepting a payment and LND's writing its record,
// LND works through the rest of the request. The guard lets through only
// the fields core sends, so that nothing its caller chooses can stretch
// that interval.
func TestGuardLetsThroughOnlyWhatCoreSends(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	hop := map[string]any{"node_id": strings.Repeat("02", 33), "chan_id": "1"}
	manyHops := make([]any, 600)
	for i := range manyHops {
		manyHops[i] = hop
	}
	for name, c := range map[string]struct {
		extra map[string]any
		want  string
	}{
		"route hints":      {map[string]any{"route_hints": []any{map[string]any{"hop_hints": []any{hop}}}}, "route_hints"},
		"max_parts":        {map[string]any{"max_parts": 16}, "max_parts"},
		"amount in sats":   {map[string]any{"amt": "40000"}, "amt"},
		"fee limit, sats":  {map[string]any{"fee_limit_sat": "400"}, "fee_limit_sat"},
		"a custom record":  {map[string]any{"dest_custom_records": map[string]any{"65537": "AA=="}}, "dest_custom_records"},
		"a large request":  {map[string]any{"route_hints": []any{map[string]any{"hop_hints": manyHops}}}, "larger than any"},
		"self-payment":     {map[string]any{"allow_self_payment": true}, "allow_self_payment"},
		"an outgoing chan": {map[string]any{"outgoing_chan_ids": []any{"7"}}, "outgoing_chan_ids"},
	} {
		body := map[string]any{"payment_request": makeFakeInvoice(40_000_000, false), "fee_limit_msat": "400000"}
		for k, v := range c.extra {
			body[k] = v
		}
		if reply := r.sendDirect(t, body, "", 3*time.Second); !strings.Contains(reply, "guard:") || !strings.Contains(reply, c.want) {
			t.Errorf("%s: %q, want a refusal by the guard naming %q", name, reply, c.want)
		}
	}
	if reserved, spent := r.window(); reserved != 0 || spent != 0 {
		t.Errorf("refused requests left reserved %d, spent %d msat", reserved, spent)
	}
	// What core sends, and nothing else, goes through.
	if reply := r.sendDirect(t, map[string]any{"payment_request": makeFakeInvoice(40_000_000, false), "fee_limit_msat": "400000"}, "", 3*time.Second); !strings.Contains(reply, "SUCCEEDED") {
		t.Fatalf("a request with only the fields core sends: %q", reply)
	}
	// The amount, too, which core sends with an invoice that names none.
	if reply := r.sendDirect(t, map[string]any{"payment_request": makeFakeInvoice(0, false), "amt_msat": "20000000", "fee_limit_msat": "200000"}, "", 3*time.Second); !strings.Contains(reply, "SUCCEEDED") {
		t.Fatalf("an amountless invoice with its amount: %q", reply)
	}
}

// LND hands the middleware every request whole, and takes requests far larger
// than a gRPC client receives unless told to. A request the guard could not
// receive would end its stream with LND, and with it the registration, at the
// caller's will. The guard receives it, refuses it by its rules, and stays.
func TestAnOversizedRequestDoesNotEndTheRegistration(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	before := r.grpc.registrationCount()
	// 51 MiB of bytes, as JSON carries them.
	big := strings.Repeat("A", 4*(51<<20)/3)
	reply := r.sendDirect(t, map[string]any{"payment_request": makeFakeInvoice(1_000_000, false), "fee_limit_msat": "10000", "dest": big}, "", 60*time.Second)
	if !strings.Contains(reply, "guard:") || !strings.Contains(reply, "larger than any") {
		if len(reply) > 300 {
			reply = reply[:300]
		}
		t.Errorf("a 51 MiB request: %q, want the guard's refusal for its size", reply)
	}
	time.Sleep(300 * time.Millisecond)
	if got := r.grpc.registrationCount(); got != before || r.grpc.registered() != guard.MiddlewareName {
		t.Fatalf("the middleware registered %d time(s) more, and is now %q: the request ended the registration", got-before, r.grpc.registered())
	}
	if reply := r.sendDirect(t, map[string]any{"payment_request": makeFakeInvoice(1_000_000, false), "fee_limit_msat": "10000"}, "", 3*time.Second); !strings.Contains(reply, "SUCCEEDED") {
		t.Fatalf("a payment after it: %q", reply)
	}
}
