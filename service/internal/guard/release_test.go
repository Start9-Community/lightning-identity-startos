package guard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
)

func hashOf(pair string) string { return strings.Repeat(pair, 32) }

// A version before 0.2.0:0 booked a payment as spent when it succeeded, and
// also when it had been in flight for fifteen minutes, whatever became of it
// afterwards. Core may be waiting to hear of either. After the update each
// is a payment the guard follows and can answer for: the same amount held
// against the window as before, until LND says how it ended.
//
// LND's record of the hash is taken for such a payment's only if it was
// made by the time the earlier version wrote the payment down. Where LND
// has no such record (none at all, or one of a later payment), the guard
// does not say how the payment ended: what was counted stays counted, as it
// was, and the guard answers "unresolved", which leaves it to the operator.
// All of this is done at the first start and never again. And the guard
// marks where its own record begins, once.
func TestWhatAnEarlierVersionBookedIsFollowed(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "guard")
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	paid, held, failed, gone, reserved, later, twice := hashOf("a1"), hashOf("b2"), hashOf("c3"), hashOf("d4"), hashOf("e5"), hashOf("f6"), hashOf("07")
	booked := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	entryAt := func(hash string, msat int64, at time.Time) string {
		return `{"at":"` + at.Format(time.RFC3339) + `","msat":` + strconv.FormatInt(msat, 10) + `,"payment_hash":"` + hash + `"}`
	}
	entry := func(hash string, msat int64) string { return entryAt(hash, msat, booked) }
	old := `{"sending_enabled":true,"max_payment_msat":60000,"max_24h_msat":500000,"nonce":"n",
		"ledger":[` + entry(paid, 10_100) + `,` + entry(held, 20_200) + `,` + entry(failed, 30_300) + `,` + entry(gone, 40_400) + `,` + entry(later, 50_500) + `,
		          ` + entry(twice, 6_000) + `,
		          {"at":"` + booked.Format(time.RFC3339) + `","msat":5000}],
		"reservations":[{"at":"` + booked.Format(time.RFC3339) + `","msat":7000,"hash":"` + reserved + `"},
		                {"at":"` + booked.Add(-time.Hour).Format(time.RFC3339) + `","msat":8000,"hash":"` + twice + `"}]}`
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	node := newFakeNode()
	// LND made each of these a moment after the old guard let it through,
	// so every record is older than the time the old guard booked it. And
	// what that guard held as a reservation is not always older than LND's
	// record either: it reserved again, later, for a payment it found LND
	// making that it had no reservation for.
	before := booked.Add(-20 * time.Minute)
	node.plant(paid, 10_000, lnrpc.Payment_SUCCEEDED, before)
	node.plant(held, 20_000, lnrpc.Payment_IN_FLIGHT, before)
	node.plant(failed, 30_000, lnrpc.Payment_FAILED, before)
	node.plant(reserved, 7_000, lnrpc.Payment_IN_FLIGHT, before)
	node.plant(twice, 8_000, lnrpc.Payment_IN_FLIGHT, before)
	// Of this hash LND has a record made after the old guard booked it:
	// some other payment of the same invoice, and a cheaper one.
	node.plant(later, 1_000, lnrpc.Payment_SUCCEEDED, booked.Add(2*carriedMargin))
	started := time.Now()
	g := newPayGuard(t, dir, node, 60_000, 500_000, nil)

	// The window counts what it counted: 157,500 booked, 15,000 reserved
	// and 5,000 with no hash before. Now the earlier entry of the hash that
	// had two is a spend, the later one is followed, and the rest is held.
	if r, s := g.used(); r != 164_500 || s != 13_000 {
		t.Fatalf("after the update: reserved %d, spent %d; want 164500, 13000", r, s)
	}
	for _, h := range []string{paid, held, failed, gone, reserved, later, twice} {
		if res := g.Payment(h); res.Status != PayInFlight {
			t.Fatalf("payment %s before LND is asked: %+v, want in flight", h[:4], res)
		}
	}
	g.resolvePayments(context.Background())
	if res := g.Payment(paid); res.Status != PaySucceeded || res.Preimage == "" || res.ValueMsat != 10_000 {
		t.Fatalf("the payment that had succeeded: %+v", res)
	}
	if res := g.Payment(failed); res.Status != PayFailed {
		t.Fatalf("the payment that had failed: %+v", res)
	}
	// A later payment of the same invoice says nothing about this one.
	if res := g.Payment(later); res.Status != PayUnresolved || res.Preimage != "" {
		t.Fatalf("the payment LND has only a later record of: %+v", res)
	}
	// No record: not believed from one look.
	if res := g.Payment(gone); res.Status != PayInFlight {
		t.Fatalf("the payment LND has no record of, after one look: %+v", res)
	}
	eventually(t, "the payment LND has no record of to be left to the operator", func() bool { return g.Payment(gone).Status == PayUnresolved })
	for _, h := range []string{held, reserved, twice} {
		if res := g.Payment(h); res.Status != PayInFlight {
			t.Fatalf("payment %s, in flight on the node: %+v", h[:4], res)
		}
	}
	// Paid: what it cost, from when it was first counted. Failed: given
	// back. No record of its own: as it was. In flight: still held.
	if r, s := g.used(); r != 20_200+7_000+6_000 || s != 13_000+10_000+40_400+50_500 {
		t.Fatalf("once LND was asked: reserved %d, spent %d; want 33200, 113900", r, s)
	}
	g.stateMu.Lock()
	for _, e := range g.state.Ledger {
		if !e.At.Equal(booked) && !(e.Hash == twice && e.At.Equal(booked.Add(-time.Hour))) {
			t.Errorf("ledger entry %q is counted from %v, not from when it was booked, %v", e.Hash, e.At, booked)
		}
	}
	since := g.state.Since
	g.stateMu.Unlock()
	if since.Before(started.Add(-time.Second)) || since.After(time.Now()) {
		t.Fatalf("the guard's record begins at %v; it was first started at %v", since, started)
	}

	// A second start changes none of it, and does not move the mark. What
	// was left in the ledger is a spend and stays one, whatever LND now
	// shows under its hash: here a failed payment, with a creation time as
	// old as the entry's own payment would have.
	node.plant(gone, 40_000, lnrpc.Payment_FAILED, before)
	g2 := newPayGuard(t, dir, node, 60_000, 500_000, nil)
	g2.resolvePayments(context.Background())
	time.Sleep(400 * time.Millisecond)
	g2.resolvePayments(context.Background())
	if r, s := g2.used(); r != 33_200 || s != 113_900 {
		t.Fatalf("after a second start: reserved %d, spent %d; want 33200, 113900", r, s)
	}
	for _, h := range []string{gone, later} {
		if res := g2.Payment(h); res.Status != PayUnresolved {
			t.Fatalf("payment %s after a second start: %+v, want unresolved", h[:4], res)
		}
	}
	g2.stateMu.Lock()
	again := g2.state.Since
	g2.stateMu.Unlock()
	if !again.Equal(since) {
		t.Fatalf("the mark moved from %v to %v", since, again)
	}
	raw, _ := os.ReadFile(filepath.Join(g2.cfg.CredentialsDir, "status.json"))
	var st Status
	if err := json.Unmarshal(raw, &st); err != nil || !st.PaymentsSince.Equal(since) {
		t.Fatalf("published: payments_since %v (%v), want %v", st.PaymentsSince, err, since)
	}
	// A payment from before the update that the node has not finished with
	// is not released at all, whatever its age and however long it has been
	// watched: the earlier version let the caller say how long the node
	// goes on trying.
	short(t, 0, 0, 0)
	r := &releaseRig{t: t, g: g2}
	for i := 0; i < 2; i++ {
		if out := r.release(held); out.Released || !strings.Contains(out.Result, "from before the update") {
			t.Fatalf("a release of a payment from before the update, with every wait at zero: %+v", out)
		}
	}
	if res, _ := g2.used(); res != 33_200 {
		t.Fatalf("after those requests: reserved %d, want 33200", res)
	}
	// The held one succeeds at last.
	node.settle(held, true)
	g2.resolvePayments(context.Background())
	if res := g2.Payment(held); res.Status != PaySucceeded {
		t.Fatalf("the held payment once the node settled it: %+v", res)
	}
	// The operator settles the two the guard would not: by the node's
	// record as it now is. Neither spend is undone or counted twice.
	if out := r.release(later); out.Released || !strings.Contains(out.Result, "succeeded") {
		t.Fatalf("the operator, of the one with a later record: %+v", out)
	}
	if out := r.release(gone); !out.Released {
		t.Fatalf("the operator, of the one with a failed record: %+v", out)
	}
	if a, b := g2.Payment(later), g2.Payment(gone); a.Status != PaySucceeded || a.Preimage != "" || b.Status != PayFailed {
		t.Fatalf("after the operator: %+v, %+v", a, b)
	}
	if _, s := g2.used(); s != 113_900+20_000 {
		t.Fatalf("after the operator: spent %d, want 133900", s)
	}
}

// releaseRig asks for a payment to be released the way the StartOS action
// does, and returns what the guard published about it.
type releaseRig struct {
	t *testing.T
	g *payGuard
	n int
}

func (r *releaseRig) write(hash string, ttl time.Duration) string {
	r.t.Helper()
	r.n++
	id := "r" + strconv.Itoa(r.n)
	raw, _ := json.Marshal(Release{ID: id, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(ttl), PaymentHash: hash})
	if err := os.WriteFile(r.g.releasePath(), raw, 0o600); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *releaseRig) last() *ReleaseOutcome {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.g.cfg.CredentialsDir, "status.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	var st Status
	if err := json.Unmarshal(raw, &st); err != nil {
		r.t.Fatal(err)
	}
	return st.LastRelease
}

// release writes a request, has the guard look, and returns the outcome.
func (r *releaseRig) release(hash string) *ReleaseOutcome {
	r.t.Helper()
	r.write(hash, time.Hour)
	r.g.applyRelease(context.Background())
	out := r.last()
	if out == nil || out.PaymentHash != strings.ToLower(strings.TrimSpace(hash)) {
		r.t.Fatalf("no outcome published for %s: %+v", hash, out)
	}
	if _, err := os.Stat(r.g.releasePath()); err == nil {
		r.t.Fatalf("the request for %s was left in place", hash)
	}
	return out
}

// short sets the three waits of a release for a test, and puts them back.
func short(t *testing.T, after, long, quiet time.Duration) {
	a, l, q := ReleaseAfter, ReleaseAfterLong, ReleaseQuiet
	ReleaseAfter, ReleaseAfterLong, ReleaseQuiet = after, long, quiet
	t.Cleanup(func() { ReleaseAfter, ReleaseAfterLong, ReleaseQuiet = a, l, q })
}

// The operator may give up the reservation of a payment LND will never
// finish, and of no other. The guard decides by LND's record: a payment that
// succeeded is booked, one with an HTLC out is not released whoever asks,
// one that is merely young is not released yet, and one whose record shows
// no HTLC out is released only when the guard has watched it stay so, with
// no new attempt, for long enough. One look says nothing about the next
// moment.
func TestTheOperatorReleasesAPayment(t *testing.T) {
	short(t, 400*time.Millisecond, time.Hour, 600*time.Millisecond)
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, nil)
	r := &releaseRig{t: t, g: g}

	// A payment the recipient holds: its HTLC is out.
	inv, held := mkInvoice(20_000, "h")
	if res := g.pay(inv, 0, 200); res.Status != PayInFlight {
		t.Fatalf("held payment: %+v", res)
	}
	// One whose record LND left in flight with nothing behind it.
	inv, stuck := mkInvoice(30_000, "h")
	g.pay(inv, 0, 300)
	node.dropHTLC(stuck)
	// One that LND has paid, which the guard has not heard of yet.
	inv, paid := mkInvoice(10_000, "h")
	g.pay(inv, 0, 100)
	// One LND has not made a first attempt at.
	inv, waiting := mkInvoice(5_000, "h")
	g.pay(inv, 0, 50)
	node.dropHTLC(waiting)
	node.setStatus(waiting, lnrpc.Payment_INITIATED)
	node.breakStreams()
	eventually(t, "the guard to lose its streams", func() bool {
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		for _, p := range g.payments {
			if p.live {
				return false
			}
		}
		return true
	})
	node.settle(paid, true)
	const all = 20_200 + 30_300 + 10_100 + 5_050
	if res, _ := g.used(); res != all {
		t.Fatalf("four in flight: reserved %d", res)
	}

	// Young, with no HTLC out: not yet.
	if out := r.release(stuck); out.Released || !strings.Contains(out.Result, "only after") {
		t.Fatalf("a young payment: %+v", out)
	}
	time.Sleep(ReleaseAfter)
	// Old enough, and not yet watched for long enough with no HTLC out.
	if out := r.release(stuck); out.Released || !strings.Contains(out.Result, "Ask again after") {
		t.Fatalf("a payment the guard has looked at once: %+v", out)
	}
	// One LND has not begun to send must be much older.
	if out := r.release(waiting); out.Released || !strings.Contains(out.Result, "first attempt") || !strings.Contains(out.Result, "only after 1h") {
		t.Fatalf("a payment waiting for its first attempt: %+v", out)
	}
	// An HTLC out: never, however old.
	if out := r.release(held); out.Released || !strings.Contains(out.Result, "HTLC") {
		t.Fatalf("a payment with an HTLC out: %+v", out)
	}
	// Paid: booked, not released.
	if out := r.release(paid); out.Released || !strings.Contains(out.Result, "succeeded") {
		t.Fatalf("a payment that succeeded: %+v", out)
	}
	if res, spent := g.used(); res != all-10_100 || spent != 10_011 {
		t.Fatalf("after those: reserved %d, spent %d; want %d, 10011", res, spent, all-10_100)
	}
	if res := g.Payment(paid); res.Status != PaySucceeded || res.Preimage == "" {
		t.Fatalf("the paid one: %+v", res)
	}
	// LND sent another HTLC meanwhile, which came back: the same count of
	// HTLCs out as before, none, and not the same record. The watch begins
	// again.
	time.Sleep(ReleaseQuiet)
	node.attempt(stuck)
	node.dropHTLC(stuck)
	if out := r.release(stuck); out.Released || !strings.Contains(out.Result, "Ask again after") {
		t.Fatalf("a payment LND made a new attempt at while it was watched: %+v", out)
	}
	time.Sleep(ReleaseQuiet)
	// While LND cannot be asked nothing is done, and the request waits.
	node.setDown(true)
	id := r.write(stuck, time.Hour)
	g.applyRelease(context.Background())
	g.applyRelease(context.Background())
	if _, err := os.Stat(g.releasePath()); err != nil {
		t.Fatal("the request was dropped while LND could not be asked")
	}
	if res, _ := g.used(); res != all-10_100 {
		t.Fatalf("released without LND's record: reserved %d", res)
	}
	node.setDown(false)
	g.applyRelease(context.Background())
	if out := r.last(); !out.Released || out.PaymentHash != stuck || !strings.Contains(out.Result, "no HTLC out") {
		t.Fatalf("the stuck payment: %+v", out)
	}
	if res, spent := g.used(); res != 20_200+5_050 || spent != 10_011 {
		t.Fatalf("after the release: reserved %d, spent %d; want 25250, 10011", res, spent)
	}
	if res := g.Payment(stuck); res.Status != PayFailed || !strings.Contains(res.Reason, "released by the operator") {
		t.Fatalf("the released payment: %+v", res)
	}
	// It is still watched, holding nothing, and is not paid a second time.
	var st Status
	raw, _ := os.ReadFile(filepath.Join(g.cfg.CredentialsDir, "status.json"))
	_ = json.Unmarshal(raw, &st)
	watched := 0
	for _, p := range st.PaymentsInFlight {
		if p.Released {
			watched++
			if p.Hash != stuck || p.Msat != 0 {
				t.Fatalf("published as released: %+v", p)
			}
		}
	}
	if watched != 1 {
		t.Fatalf("published: %d released payment(s) watched, want 1: %+v", watched, st.PaymentsInFlight)
	}
	if out := r.release(stuck); out.Released || !strings.Contains(out.Result, "released before") {
		t.Fatalf("a second release of the same payment: %+v", out)
	}
	sent := node.sent()
	inv = "lnfake" + stuck + "x30000h"
	if res := g.pay(inv, 0, 300); res.Status != PayRefused || node.sent() != sent {
		t.Fatalf("a new payment of a released invoice the node has not finished with: %+v", res)
	}
	// The same request again changes nothing: its id has been used.
	raw, _ = json.Marshal(Release{ID: id, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), PaymentHash: held})
	_ = os.WriteFile(g.releasePath(), raw, 0o600)
	g.applyRelease(context.Background())
	if out := r.last(); out.PaymentHash != stuck {
		t.Fatalf("a replayed request was acted on: %+v", out)
	}
	if _, err := os.Stat(g.releasePath()); err == nil {
		t.Fatal("a replayed request was left in place")
	}
	// One that has expired, and one that names no payment.
	r.write(held, -time.Second)
	g.applyRelease(context.Background())
	if out := r.last(); out.PaymentHash != stuck {
		t.Fatalf("an expired request was acted on: %+v", out)
	}
	if out := r.release("not-a-hash"); out.Released || !strings.Contains(out.Result, "not a payment hash") {
		t.Fatalf("a request that names no payment: %+v", out)
	}
	if res, _ := g.used(); res != 20_200+5_050 {
		t.Fatalf("at the end: reserved %d, want the two still held, 25250", res)
	}
}

// Core can hold a payment as pending that the guard has no record of: one
// from before its record begins. The same request settles it, by the node's
// record, so that the guard has an answer for core. The guard says how such
// a payment ended and what it cost; it does not hand out its preimage,
// since nothing shows that the payment was this service's. And one whose
// record has not ended must be a day old: an earlier version let the caller
// say how long LND may go on trying.
func TestTheOperatorSettlesAPaymentTheGuardNeverHeld(t *testing.T) {
	short(t, 0, 24*time.Hour, 0)
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, nil)
	r := &releaseRig{t: t, g: g}
	paid, failed, never, held, stuck, recent := hashOf("a1"), hashOf("b2"), hashOf("c3"), hashOf("d4"), hashOf("e5"), hashOf("f6")
	long := time.Now().Add(-48 * time.Hour)
	node.plant(paid, 10_000, lnrpc.Payment_SUCCEEDED, long)
	node.plant(failed, 20_000, lnrpc.Payment_FAILED, long)
	node.plant(held, 30_000, lnrpc.Payment_IN_FLIGHT, long)
	node.attempt(held)
	node.plant(stuck, 40_000, lnrpc.Payment_IN_FLIGHT, long)
	node.plant(recent, 50_000, lnrpc.Payment_IN_FLIGHT, time.Now().Add(-23*time.Hour))
	for _, h := range []string{paid, failed, never, held, stuck, recent} {
		if res := g.Payment(h); res.Status != PayUnknown {
			t.Fatalf("before anything: %+v", res)
		}
	}
	if out := r.release(paid); out.Released {
		t.Fatalf("paid: %+v", out)
	}
	if res := g.Payment(paid); res.Status != PaySucceeded || res.ValueMsat != 10_000 {
		t.Fatalf("paid: %+v", res)
	}
	if res := g.Payment(paid); res.Preimage != "" {
		t.Fatalf("the guard gave out the preimage of a payment it did not make: %+v", res)
	}
	// It left the node, so it counts, from now.
	if _, spent := g.used(); spent != 10_000 {
		t.Fatalf("spent %d, want 10000", spent)
	}
	// What the guard now knows of it answers a question about that
	// payment. It is not an answer to a new request to pay the invoice:
	// that is refused, as for any invoice the node has paid.
	if res := g.pay("lnfake"+paid+"x10000", 0, 100); res.Status != PayRefused || !strings.Contains(res.Reason, "already paid") || node.sent() != 0 {
		t.Fatalf("a request to pay an invoice the operator vouched for: %+v, %d sent", res, node.sent())
	}
	for _, h := range []string{failed, never, stuck} {
		if out := r.release(h); !out.Released {
			t.Fatalf("%s: %+v", h[:4], out)
		}
		if res := g.Payment(h); res.Status != PayFailed {
			t.Fatalf("%s: %+v", h[:4], res)
		}
	}
	// Each is the operator's word about a payment the guard did not make,
	// and is written down as that.
	g.stateMu.Lock()
	for _, h := range []string{failed, never, stuck} {
		if !g.state.Outcomes[h].Vouched {
			t.Errorf("%s: put down as failed, and not as vouched for by the operator", h[:4])
		}
	}
	g.stateMu.Unlock()
	if out := r.release(held); out.Released || !strings.Contains(out.Result, "HTLC") {
		t.Fatalf("held: %+v", out)
	}
	if out := r.release(recent); out.Released || !strings.Contains(out.Result, "only after 24h") {
		t.Fatalf("in flight for less than a day: %+v", out)
	}
	for _, h := range []string{held, recent} {
		if res := g.Payment(h); res.Status != PayUnknown {
			t.Fatalf("%s, after a refused release: %+v", h[:4], res)
		}
	}
	// Asked again of one already settled, the guard says so and changes
	// nothing.
	if out := r.release(failed); out.Released || !strings.Contains(out.Result, "already") {
		t.Fatalf("a second request: %+v", out)
	}
	if res, spent := g.used(); res != 0 || spent != 10_000 {
		t.Fatalf("at the end: reserved %d, spent %d", res, spent)
	}
	// The one released while its record had not ended is still watched. The
	// node pays it after all: it is counted, and the operator is told.
	node.attempt(stuck)
	node.settle(stuck, true)
	g.resolvePayments(context.Background())
	if _, spent := g.used(); spent != 10_000+40_000 {
		t.Fatalf("after the node paid a released payment: spent %d, want 50000", spent)
	}
	if res := g.Payment(stuck); res.Status != PaySucceeded || res.ValueMsat != 40_000 || res.Preimage != "" {
		t.Fatalf("late result for a payment the guard did not make: %+v", res)
	}
	// That is told apart from the outcome of the last request, which stays.
	if st := g.snapshot(); st.PaidAfterRelease == nil || st.PaidAfterRelease.PaymentHash != stuck || !strings.Contains(st.PaidAfterRelease.Result, "has paid a payment that was released") ||
		st.LastRelease == nil || st.LastRelease.PaymentHash != failed {
		t.Fatalf("the operator was not told: %+v; last release %+v", st.PaidAfterRelease, st.LastRelease)
	}
}

// A payment released by the operator, which LND then pays after all: the
// reservation is gone, and what left the node is counted all the same,
// whether this process was still on the payment's stream or had been
// restarted in between.
func TestAReleasedPaymentThatSucceedsIsStillCounted(t *testing.T) {
	short(t, 0, 0, 0)
	for _, restart := range []bool{false, true} {
		dir := t.TempDir()
		node := newFakeNode()
		one := func(c *Config) { c.MaxPaymentsInFlight = 1 }
		g := newPayGuard(t, dir, node, 60_000, 500_000, one)
		r := &releaseRig{t: t, g: g}
		inv, hash := mkInvoice(20_000, "h")
		g.pay(inv, 0, 200)
		node.dropHTLC(hash)
		if out := r.release(hash); !out.Released {
			t.Fatalf("release: %+v", out)
		}
		if res, spent := g.used(); res != 0 || spent != 0 {
			t.Fatalf("after the release: reserved %d, spent %d", res, spent)
		}
		// It holds nothing, and is not one of the payments in flight that
		// the limit counts: with a limit of one, another is taken on.
		quick, _ := mkInvoice(1_000, "")
		if res := g.pay(quick, 0, 10); res.Status != PaySucceeded {
			t.Fatalf("a payment while a released one is watched, with one allowed in flight: %+v", res)
		}
		if restart {
			g.kill()
			g = newPayGuard(t, dir, node, 60_000, 500_000, nil)
			if res := g.Payment(hash); res.Status != PayFailed {
				t.Fatalf("after a restart, the released payment: %+v", res)
			}
			// The node fails it: nothing to count, nothing left to watch.
			inv2, hash2 := mkInvoice(10_000, "h")
			g.pay(inv2, 0, 100)
			node.dropHTLC(hash2)
			if out := (&releaseRig{t: t, g: g, n: 10}).release(hash2); !out.Released {
				t.Fatalf("second release: %+v", out)
			}
			node.settle(hash2, false)
			eventually(t, "the failed one to be dropped", func() bool {
				g.resolvePayments(context.Background())
				g.stateMu.Lock()
				defer g.stateMu.Unlock()
				return g.payments[hash2] == nil
			})
			if res := g.Payment(hash2); res.Status != PayFailed || !strings.Contains(res.Reason, "released by the operator") {
				t.Fatalf("the released payment the node then failed: %+v", res)
			}
			// And one whose record is deleted from the node, which the
			// node does only to a payment it has finished with.
			inv3, hash3 := mkInvoice(10_000, "h")
			g.pay(inv3, 0, 100)
			node.dropHTLC(hash3)
			if out := (&releaseRig{t: t, g: g, n: 20}).release(hash3); !out.Released {
				t.Fatalf("third release: %+v", out)
			}
			node.forget(hash3)
			node.breakStreams()
			eventually(t, "the guard to lose the stream", func() bool {
				g.stateMu.Lock()
				defer g.stateMu.Unlock()
				return !g.payments[hash3].live
			})
			g.resolvePayments(context.Background())
			g.stateMu.Lock()
			still := g.payments[hash3] != nil
			g.stateMu.Unlock()
			if !still {
				t.Fatal("a released payment was dropped on one look that found no record")
			}
			eventually(t, "the one with no record to be dropped", func() bool {
				g.stateMu.Lock()
				defer g.stateMu.Unlock()
				return g.payments[hash3] == nil
			})
		}
		node.attempt(hash)
		node.settle(hash, true)
		eventually(t, "the payment to be booked", func() bool {
			g.resolvePayments(context.Background())
			_, spent := g.used()
			return spent == 1_002+20_021
		})
		if res := g.Payment(hash); res.Status != PaySucceeded {
			t.Fatalf("the payment: %+v", res)
		}
	}
}

// Two things a release request does not do. It does not shorten the guard's
// own rule for a payment LND has no record of: that is believed when seen
// twice, by the guard, whoever asks in between. And the time a record is
// watched counts from when its last HTLC came back, not from when the guard
// first looked: while an HTLC was out LND was not idle, and it may send the
// next one a moment after the last has failed.
func TestAReleaseIsNotAShortcut(t *testing.T) {
	short(t, 0, 0, 300*time.Millisecond)
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, func(c *Config) { c.LookupAfter = time.Hour })
	r := &releaseRig{t: t, g: g}
	_, ghost := mkInvoice(10_000, "")
	g.stateMu.Lock()
	g.payments[ghost] = &payment{hash: ghost, msat: 10_100, at: time.Now().Add(-time.Hour), done: make(chan struct{})}
	g.stateMu.Unlock()
	if out := r.release(ghost); out.Released || !strings.Contains(out.Result, "no record") {
		t.Fatalf("a payment the guard holds and LND has no record of: %+v", out)
	}
	if res, _ := g.used(); res != 10_100 || g.Payment(ghost).Status != PayInFlight {
		t.Fatalf("after that request: reserved %d, payment %+v; want it held as before", res, g.Payment(ghost))
	}

	inv, hash := mkInvoice(20_000, "h")
	g.pay(inv, 0, 200)
	node.breakStreams()
	eventually(t, "the guard to lose the stream", func() bool {
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		return !g.payments[hash].live
	})
	g.resolvePayments(context.Background()) // the guard looks: an HTLC is out
	time.Sleep(ReleaseQuiet)
	node.dropHTLC(hash) // and only now comes back
	if out := r.release(hash); out.Released || !strings.Contains(out.Result, "Ask again after") {
		t.Fatalf("a payment whose HTLC has only just come back: %+v", out)
	}
	time.Sleep(ReleaseQuiet)
	if out := r.release(hash); !out.Released {
		t.Fatalf("the same payment once it has been watched: %+v", out)
	}
}

func TestReleaseRequiresARecordOfTheHeldAttempt(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		carried bool
		at      time.Time
		status  lnrpc.Payment_PaymentStatus
	}{
		{"previous failed attempt", false, now.Add(-time.Hour), lnrpc.Payment_FAILED},
		{"different attempt after upgrade", true, now, lnrpc.Payment_SUCCEEDED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newFakeNode()
			g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, nil)
			hash := hashOf("ab")
			node.plant(hash, 10_000, tc.status, tc.at)
			p := &payment{hash: hash, msat: 10_100, at: now.Add(-30 * time.Minute), carried: tc.carried, done: make(chan struct{})}
			if !tc.carried {
				p.before = markOf(node.record(hash))
			}
			g.stateMu.Lock()
			g.payments[hash] = p
			g.stateMu.Unlock()

			if out := (&releaseRig{t: t, g: g}).release(hash); out.Released || !strings.Contains(out.Result, "no record of this payment attempt") {
				t.Fatalf("release without a record of the held attempt: %+v", out)
			}
			if reserved, spent := g.used(); reserved != 10_100 || spent != 0 || g.Payment(hash).Status != PayInFlight {
				t.Fatalf("release changed the reservation: %d reserved, %d spent, result %+v", reserved, spent, g.Payment(hash))
			}
		})
	}
}

func TestReleaseWaitsForAdmissionLookup(t *testing.T) {
	g := newPayGuard(t, t.TempDir(), newFakeNode(), 60_000, 500_000, nil)
	hash := hashOf("ab")
	r := &releaseRig{t: t, g: g}
	r.write(hash, time.Hour)
	func() {
		release, _ := g.claimAttemptLookup(hash)
		defer release()
		g.applyRelease(context.Background())
		if _, err := os.Stat(g.releasePath()); err != nil {
			t.Fatalf("release did not wait for admission: %v", err)
		}
		if res := g.Payment(hash); res.Status != PayUnknown {
			t.Fatalf("release committed while admission was pending: %+v", res)
		}
	}()
	g.applyRelease(context.Background())
	if out := r.last(); out == nil || !out.Released {
		t.Fatalf("queued release was not applied: %+v", out)
	}
}

// What the guard reads from LND is a moment old when it decides. If the
// payment under the hash is no longer the one it asked about, the record
// read says nothing of what is there now: nothing is decided, the request
// stays, and the next look decides on what it finds.
func TestAReleaseDecidesNothingOnAStaleRead(t *testing.T) {
	short(t, 0, 0, 0)
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, func(c *Config) { c.LookupAfter = time.Hour })
	r := &releaseRig{t: t, g: g}
	inv, hash := mkInvoice(20_000, "h")
	g.pay(inv, 0, 200)
	node.breakStreams()
	eventually(t, "the guard to lose the stream", func() bool {
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		return !g.payments[hash].live
	})
	node.dropHTLC(hash) // in flight with nothing out: what a release is for
	g.stateMu.Lock()
	p := g.payments[hash]
	g.stateMu.Unlock()

	// While the guard is being answered, the payment ends: paid.
	var once sync.Once
	node.mu.Lock()
	node.afterRecord = func(string) {
		once.Do(func() {
			g.endPayment(p, PayResult{Status: PaySucceeded, PaymentHash: hash, Preimage: "00", ValueMsat: 20_000, FeeMsat: 100})
		})
	}
	node.mu.Unlock()
	r.write(hash, time.Hour)
	g.applyRelease(context.Background())
	if _, err := os.Stat(g.releasePath()); err != nil {
		t.Fatalf("the request was consumed on a record read for a payment that has since ended: %v", err)
	}
	if res := g.Payment(hash); res.Status != PaySucceeded || res.ValueMsat != 20_000 {
		t.Fatalf("a payment that succeeded while a release was being decided: %+v", res)
	}
	if reserved, spent := g.used(); reserved != 0 || spent != 20_100 {
		t.Fatalf("reserved %d, spent %d; want 0 and 20100", reserved, spent)
	}
	g.stateMu.Lock()
	watched := g.payments[hash] != nil
	g.stateMu.Unlock()
	if watched {
		t.Fatal("a payment that has ended was put back as one released and watched")
	}
	// The next look finds it settled, and says so.
	g.applyRelease(context.Background())
	if out := r.last(); out == nil || out.Released || !strings.Contains(out.Result, "already has this payment as succeeded") {
		t.Fatalf("the request on the next look: %+v", out)
	}
}

// A record of the attempt the guard holds is something of that payment: an
// earlier look that found nothing no longer counts towards the two that say
// LND has nothing of it, whoever's look it was.
func TestARecordSeenForAReleaseEndsAnAbsence(t *testing.T) {
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, func(c *Config) { c.LookupAfter = time.Hour })
	hash := hashOf("ab")
	node.plant(hash, 10_000, lnrpc.Payment_IN_FLIGHT, time.Now())
	p := &payment{hash: hash, msat: 10_100, at: time.Now(), absentAt: time.Now().Add(-2 * time.Hour), done: make(chan struct{})}
	g.stateMu.Lock()
	g.payments[hash] = p
	g.stateMu.Unlock()
	if out := (&releaseRig{t: t, g: g}).release(hash); out.Released {
		t.Fatalf("a payment a minute old: %+v", out)
	}
	g.stateMu.Lock()
	absent := !p.absentAt.IsZero()
	g.stateMu.Unlock()
	if absent {
		t.Fatal("the guard still counts a look that found nothing, after seeing the payment's record")
	}
}
