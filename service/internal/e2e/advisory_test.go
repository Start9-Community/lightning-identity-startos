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
	mac, err := os.ReadFile(filepath.Join(r.svc.Config().CredentialsDir, "spend.macaroon"))
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := os.ReadFile(r.lnd.caFile)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}

	amp := makeFakeInvoice(40_000_000, false) + "xamp"
	body, _ := json.Marshal(map[string]any{"payment_request": amp, "fee_limit_msat": "400000", "timeout_seconds": 60, "no_inflight_updates": true, "amp": true})
	// The caller gives up after a moment, as one with a deadline would; the
	// recipient goes on holding the payment.
	ctx, cancel := context.WithTimeout(r.ctx, 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", r.lnd.srv.URL+"/v2/router/send", bytes.NewReader(body))
	req.Header.Set("Grpc-Metadata-macaroon", hex.EncodeToString(mac))
	resp, err := client.Do(req)
	refused := false
	if err == nil {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		refused = strings.Contains(buf.String(), "guard:")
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
