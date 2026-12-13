package e2e

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// An app names the amount of a payment when the invoice has none, and an
// invoice can name any amount it likes. One near the top of int64 made the
// amount plus its fee limit wrap round to a negative total. The balance, the
// per-payment limit and the budget were all compared with that and all
// passed; a pending row was written; and while it was pending (until the
// guard refused it, a round trip later) the identity's balance read some nine
// quintillion msat too high and the connection's spending that much below
// zero, so a second payment was checked against nothing. It was sent, from an
// identity with no balance, on a connection whose limits forbade it: 1,000
// sats went out in the run that confirmed the report, and the identity was
// left 1,001 sats below zero.
//
// Such an amount is now refused before any sum is made and before anything
// is written. The test fails without that on its first check: the request
// used to get as far as the guard, and to leave a row behind.
func TestAnAmountNoPaymentCanHaveIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	r := newSendingRig(t, 60_000_000, 120_000_000)
	r.conn.BudgetMsat, r.conn.BudgetPeriod, r.conn.MaxPayMsat = 5_000_000, store.PeriodDaily, 2_000_000
	if err := r.svc.Store().PutConnection(r.conn); err != nil {
		t.Fatal(err)
	}
	untouched := func(when, hash string) {
		t.Helper()
		if p, err := r.svc.Store().GetPayment(hash); err == nil {
			t.Fatalf("%s: a payment row was written: %+v", when, p)
		}
		if bal, _ := r.svc.Balance(r.alice.ID); bal.Available != 0 || bal.InFlight != 0 || bal.Sent != 0 {
			t.Fatalf("%s: balance %+v, want nothing anywhere", when, bal)
		}
		if spent, _ := r.svc.Store().ConnectionSpent(r.conn.ID, time.Time{}); spent != 0 {
			t.Fatalf("%s: the connection has spent %d msat", when, spent)
		}
	}
	for name, amount := range map[string]int64{
		"the largest int64":             math.MaxInt64,
		"just under it":                 math.MaxInt64 - 5,
		"the first whose total wraps":   9_132_051_521_638_391_890,
		"one msat more than the supply": core.MaxLedgerMsat + 1,
	} {
		inv := makeFakeInvoice(0, false)
		hash := strings.Split(inv, "x")[2]
		code, msg := r.call("pay_invoice", map[string]any{"invoice": inv, "amount": amount})
		if code != nwc.ErrOther || !strings.Contains(msg, "out of range") || strings.Contains(msg, "guard:") {
			t.Fatalf("%s: got %s %q, want core to refuse it as out of range", name, code, msg)
		}
		untouched(name, hash)
	}
	// The same when it is the invoice that names the amount, whether or not
	// its total would have wrapped.
	var inv string
	for _, amount := range []int64{math.MaxInt64 - 5, core.MaxLedgerMsat + 1} {
		inv = makeFakeInvoice(amount, false)
		if code, msg := r.call("pay_invoice", map[string]any{"invoice": inv}); code != nwc.ErrOther || !strings.Contains(msg, "out of range") {
			t.Fatalf("an invoice for %d msat: %s %q", amount, code, msg)
		}
		untouched("an invoice for more than the supply", strings.Split(inv, "x")[2])
	}
	// The whole supply is an amount like any other: refused for want of a
	// balance, with a total that did not wrap.
	inv = makeFakeInvoice(0, false)
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": inv, "amount": int64(core.MaxLedgerMsat)}); code != nwc.ErrInsufficient {
		t.Fatalf("the whole supply from an empty identity: %s %q", code, msg)
	}
	untouched("the whole supply", strings.Split(inv, "x")[2])
	// And what the report was about: an ordinary payment right after, from
	// an identity that has nothing.
	if code, msg := r.call("pay_invoice", map[string]any{"invoice": makeFakeInvoice(1_000_000, false)}); code != nwc.ErrInsufficient {
		t.Fatalf("1,000 sats from an empty identity: %s %q", code, msg)
	}
}
