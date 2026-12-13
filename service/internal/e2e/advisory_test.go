package e2e

import (
	"encoding/json"
	"errors"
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

// window is what the guard counts against the 24-hour cap: reserved, spent.
func (r *sendingRig) window() (reserved, spent int64) {
	gs, _ := r.svc.GuardStatus(r.ctx)
	a, _ := gs["reserved_msat"].(float64)
	b, _ := gs["spent_24h_msat"].(float64)
	return int64(a), int64(b)
}

// The guard follows a payment by its invoice's payment hash, and LND files
// an AMP payment under an id of its own. An AMP invoice is refused by the
// guard before anything is reserved or sent.
func TestAnAMPInvoiceIsNotPaid(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	if _, err := r.svc.Adjust(r.alice, 50_000_000, "opening balance"); err != nil {
		t.Fatal(err)
	}
	amp := makeFakeInvoice(40_000_000, false) + "xamp"
	code, msg := r.call("pay_invoice", map[string]any{"invoice": amp})
	if code == "" || !strings.Contains(msg, "AMP") {
		t.Fatalf("an AMP invoice: %s %q, want the guard's refusal", code, msg)
	}
	if reserved, spent := r.window(); reserved != 0 || spent != 0 {
		t.Fatalf("after the refusal the guard counts reserved %d, spent %d", reserved, spent)
	}
	if bal, _ := r.svc.Balance(r.alice.ID); bal.Available != 50_000_000 || bal.InFlight != 0 {
		t.Fatalf("balance after the refusal: %+v", bal)
	}
	r.grpc.mu.Lock()
	sent := len(r.grpc.payments)
	r.grpc.mu.Unlock()
	if sent != 0 {
		t.Fatal("the node was sent a payment")
	}
}

// A payment to another identity on this node never leaves it, and it is
// still one of the connection's payments: the connection's per-payment limit
// and its budget hold it as they hold a payment over Lightning.
func TestASelfPaymentIsHeldToTheConnectionsLimits(t *testing.T) {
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
	invoice := func(msat int64) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"amount": msat})
		var mi struct {
			Result struct {
				Invoice string `json:"invoice"`
			} `json:"result"`
		}
		_ = json.Unmarshal(r.nwc.DispatchForTest(r.ctx, bob, bobConn, "make_invoice", raw), &mi)
		if mi.Result.Invoice == "" {
			t.Fatal("bob's invoice was not made")
		}
		return mi.Result.Invoice
	}
	r.conn.MaxPayMsat, r.conn.BudgetMsat = 500_000, 900_000
	if err := r.svc.Store().PutConnection(r.conn); err != nil {
		t.Fatal(err)
	}

	if code, msg := r.call("pay_invoice", map[string]any{"invoice": invoice(500_001)}); code != "QUOTA_EXCEEDED" || !strings.Contains(msg, "per-payment limit") {
		t.Fatalf("a self-payment over the per-payment limit: %q %s", code, msg)
	}
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": invoice(500_000)}); code != "" {
		t.Fatalf("a self-payment at the per-payment limit: %s %s", code, msg)
	}
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": invoice(400_001)}); code != "QUOTA_EXCEEDED" || !strings.Contains(msg, "would exceed this connection's budget (500000 of 900000 msat used)") {
		t.Fatalf("a self-payment one msat past the budget: %q %s", code, msg)
	}
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": invoice(400_000)}); code != "" {
		t.Fatalf("a self-payment that brings the connection exactly to its budget: %s %s", code, msg)
	}
	if bb, _ := r.svc.Balance(bob.ID); bb.Received != 900_000 {
		t.Errorf("bob received %d msat, want the two payments that were allowed", bb.Received)
	}
	if ab, _ := r.svc.Balance(r.alice.ID); ab.Available != 50_000_000-900_000 {
		t.Errorf("alice has %d msat available, want the opening balance less the two payments", ab.Available)
	}
}

// An operator's debit may take a balance below zero: that is how a credit
// made by mistake is taken back after part of it was spent. The ledger keeps
// the true figure. An app is told 0, never a negative number, because client
// libraries read the balance as unsigned and fail on a minus sign; it can
// send nothing; and what the identity receives next closes the gap first.
func TestABalanceBelowZeroReadsAsZeroToAnApp(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 500_000_000)
	if _, err := r.svc.Adjust(r.alice, 1_000_000, "credited by mistake"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Adjust(r.alice, -3_000_000, "taken back"); err != nil {
		t.Fatalf("a debit past the balance: %v", err)
	}
	if b, _ := r.svc.Balance(r.alice.ID); b.Available != -2_000_000 {
		t.Fatalf("the ledger has %d msat available, want -2000000", b.Available)
	}
	code, body := r.call("get_balance", map[string]any{})
	if code != "" || !strings.Contains(body, `"balance":0`) || strings.Contains(body, `"balance":-`) {
		t.Fatalf("get_balance below zero: %q %s", code, body)
	}
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": makeFakeInvoice(1_000, false)}); code != "INSUFFICIENT_BALANCE" {
		t.Fatalf("a payment from a balance below zero: %q %s", code, msg)
	}
	// The debit is in the app's history, so its user can see why.
	if _, body := r.call("list_transactions", map[string]any{}); !strings.Contains(body, "taken back") {
		t.Fatalf("the debit is not in the app's history: %s", body)
	}
	// A credit smaller than the gap leaves the app at 0; one that passes it
	// shows what is above zero.
	if _, err := r.svc.Adjust(r.alice, 1_500_000, ""); err != nil {
		t.Fatal(err)
	}
	if bal := r.result(t, "get_balance", map[string]any{}); bal["balance"] != float64(0) {
		t.Fatalf("with the gap partly closed, get_balance: %v", bal["balance"])
	}
	if _, err := r.svc.Adjust(r.alice, 800_000, ""); err != nil {
		t.Fatal(err)
	}
	if bal := r.result(t, "get_balance", map[string]any{}); bal["balance"] != float64(300_000) {
		t.Fatalf("with the gap closed, get_balance: %v", bal["balance"])
	}
}
