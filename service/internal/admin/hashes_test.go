package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// An identity's page shows the payment hash of each invoice and payment,
// whole: it is what LUD-21 verify, a wallet's history and the logs all go
// by, and it used to be findable only in the log. It is cut short on screen
// by CSS, not in the page, so that copying it gives all of it.
func TestIdentityPageShowsPaymentHashes(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	loc, refused := a.create("alice", "")
	if loc == "" {
		t.Fatal(refused)
	}
	id, err := a.svc.Store().GetIdentityByAddress("alice", "pay.example")
	if err != nil {
		t.Fatal(err)
	}
	invHash, payHash := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	if err := a.svc.Store().PutInvoice(&store.Invoice{PaymentHash: invHash, IdentityID: id.ID, Source: store.SourceLNURL, AmountMsat: 21000, State: store.InvoiceSettled, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := a.svc.Store().PutPayment(&store.Payment{PaymentHash: payHash, IdentityID: id.ID, ConnectionID: "c", AmountMsat: 5000, State: store.PaymentSettled, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	page := a.page(loc)
	for what, hash := range map[string]string{"invoice": invHash, "payment": payHash} {
		cell := `<span class="mono hash" title="` + hash + `">` + hash + `</span>`
		if n := strings.Count(page, cell); n != 1 {
			t.Errorf("the %s's hash is on the page %d times, want once and whole (%s)", what, n, hash[:8])
		}
	}
	if n := strings.Count(page, "<th>Payment hash</th>"); n != 2 {
		t.Errorf("%d tables have a payment hash column, want the payments and the invoices", n)
	}
	// Whole in the page, short on screen, and selected in one go: all three
	// are the stylesheet's doing, and the page has no script to fall back on.
	for _, rule := range []string{".hash{", "text-overflow:ellipsis", "user-select:all"} {
		if !strings.Contains(page, rule) {
			t.Errorf("the page's stylesheet lacks %q", rule)
		}
	}
	// A preimage is the secret half; it is on no page.
	if strings.Contains(strings.ToLower(page), "preimage") {
		t.Error("the page mentions a preimage")
	}
}
