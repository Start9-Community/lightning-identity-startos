package store

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestIdentitiesAndNames(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := &Identity{ID: "a", Name: "Alice", Domain: "A.example", CreatedAt: time.Now()}
	if err := s.PutIdentity(a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetIdentityByAddress("ALICE", "a.EXAMPLE"); err != nil {
		t.Fatalf("address lookup is case-insensitive: %v", err)
	}
	b := &Identity{ID: "b", Name: "alice", Domain: "a.example"}
	if err := s.PutIdentity(b); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("expected ErrNameTaken, got %v", err)
	}
	// The same name on another domain is another identity, and neither
	// lookup finds the other.
	b.Domain = "b.example"
	if err := s.PutIdentity(b); err != nil {
		t.Fatalf("the same name on another domain: %v", err)
	}
	if got, err := s.GetIdentityByAddress("alice", "b.example"); err != nil || got.ID != "b" {
		t.Fatalf("alice@b.example = %v, %v", got, err)
	}
	if got, err := s.GetIdentityByAddress("alice", "a.example"); err != nil || got.ID != "a" {
		t.Fatalf("alice@a.example = %v, %v", got, err)
	}
	if _, err := s.GetIdentityByAddress("alice", "c.example"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("alice on a domain she is not on: %v", err)
	}
	// Moving b onto a's domain is refused while a has the name there...
	b.Domain = "a.example"
	if err := s.PutIdentity(b); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a move onto a taken address: %v", err)
	}
	b.Domain = "b.example"
	a.Name = "alicia"
	if err := s.PutIdentity(a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetIdentityByAddress("alice", "a.example"); !errors.Is(err, ErrNotFound) {
		t.Fatal("old name should be released")
	}
	// ...and allowed once the address is free, which frees the one it left.
	if err := s.PutIdentity(b); err != nil {
		t.Fatal(err)
	}
	b.Domain = "a.example"
	if err := s.PutIdentity(b); err != nil {
		t.Fatalf("a move onto a free address: %v", err)
	}
	if _, err := s.GetIdentityByAddress("alice", "b.example"); !errors.Is(err, ErrNotFound) {
		t.Fatal("the address an identity moved away from should be released")
	}
	// The list is grouped by domain, then by name.
	for _, x := range []*Identity{{ID: "z", Name: "zed", Domain: "a.example"}, {ID: "y", Name: "amy", Domain: "b.example"}} {
		if err := s.PutIdentity(x); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := s.ListIdentities()
	var order []string
	for _, x := range all {
		order = append(order, x.Address())
	}
	if got, want := strings.Join(order, " "), "alice@a.example alicia@a.example zed@a.example amy@b.example"; got != want {
		t.Fatalf("list order:\n got %s\nwant %s", got, want)
	}
	c := &Connection{ID: "c1", IdentityID: "a", ClientPubkey: "pk", Methods: []string{"get_info"}, CreatedAt: time.Now()}
	if err := s.PutConnection(c); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteIdentity("a"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetConnection("c1")
	if got.RevokedAt == nil {
		t.Fatal("deleting an identity must revoke its connections")
	}
}

func TestAssignInvoiceAddresses(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []*Identity{
		{ID: "legacy", Name: "alice", Domain: "old.example"},
		{ID: "unassigned", Name: "bob"},
	} {
		if err := s.PutIdentity(id); err != nil {
			t.Fatal(err)
		}
	}
	for _, inv := range []*Invoice{
		{PaymentHash: "legacy", IdentityID: "legacy"},
		{PaymentHash: "recorded", IdentityID: "legacy", Address: "alice@earlier.example"},
		{PaymentHash: "orphan", IdentityID: "deleted"},
		{PaymentHash: "unassigned", IdentityID: "unassigned"},
	} {
		if err := s.PutInvoice(inv); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AssignInvoiceAddresses(); err != nil {
		t.Fatal(err)
	}
	for hash, want := range map[string]string{
		"legacy": "alice@old.example", "recorded": "alice@earlier.example", "orphan": "", "unassigned": "",
	} {
		inv, err := s.GetInvoice(hash)
		if err != nil || inv.Address != want {
			t.Fatalf("invoice %s: %+v %v, want address %q", hash, inv, err, want)
		}
	}
	id, err := s.GetIdentity("legacy")
	if err != nil {
		t.Fatal(err)
	}
	id.Domain = "new.example"
	if err := s.PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	if err := s.AssignInvoiceAddresses(); err != nil {
		t.Fatal(err)
	}
	for hash, want := range map[string]string{"legacy": "alice@old.example", "recorded": "alice@earlier.example"} {
		inv, err := s.GetInvoice(hash)
		if err != nil || inv.Address != want {
			t.Fatalf("after a move and repeated assignment, invoice %s: %+v %v, want address %q", hash, inv, err, want)
		}
	}
}

func TestInvoicesOrderAndPending(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		inv := &Invoice{PaymentHash: string(rune('a' + i)), IdentityID: "x", CreatedAt: base.Add(time.Duration(i) * time.Minute), State: InvoiceOpen}
		if i%2 == 0 {
			inv.ZapRequest = "{}"
		}
		if err := s.PutInvoice(inv); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := s.ListInvoices("x", 0, 10)
	if len(list) != 5 || list[0].PaymentHash != "e" {
		t.Fatalf("expected newest first, got %+v", list)
	}
	page, _ := s.ListInvoices("x", 2, 2)
	if len(page) != 2 || page[0].PaymentHash != "c" {
		t.Fatalf("pagination wrong: %+v", page)
	}
	pend, _ := s.PendingZaps()
	if len(pend) != 3 {
		t.Fatalf("expected 3 pending zaps, got %d", len(pend))
	}
	inv, _ := s.GetInvoice("a")
	inv.State = InvoiceSettled
	inv.ReceiptID = "r"
	_ = s.PutInvoice(inv)
	pend, _ = s.PendingZaps()
	if len(pend) != 2 {
		t.Fatalf("receipted zap should leave pending set, got %d", len(pend))
	}
}

func TestSealerAndReseal(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "t.db"))
	defer s.Close()
	k1 := make([]byte, 32)
	k2 := make([]byte, 32)
	k2[0] = 1
	s1, _ := NewSealer(k1)
	s2, _ := NewSealer(k2)
	enc, _ := s1.Seal([]byte("secret"))
	_ = s.PutIdentity(&Identity{ID: "i", Name: "i", ZapSecretEnc: enc, NWCSecretEnc: enc})
	if err := s.Reseal(s1, s2); err != nil {
		t.Fatal(err)
	}
	id, _ := s.GetIdentity("i")
	if pt, err := s2.Open(id.ZapSecretEnc); err != nil || string(pt) != "secret" {
		t.Fatalf("reseal failed: %v", err)
	}
	if _, err := s1.Open(id.ZapSecretEnc); err == nil {
		t.Fatal("old key must not open resealed value")
	}
}

// Settled invoices credited less than they asked for are found whatever
// their age and however many others there are; one with no record of what
// was paid, one overpaid and one of another identity are not among them.
func TestInvoicesSettledShort(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := time.Now().Add(-90 * 24 * time.Hour)
	put := func(hash, ident string, amount, paid int64, state string, at time.Time) {
		t.Helper()
		if err := s.PutInvoice(&Invoice{PaymentHash: hash, IdentityID: ident, AmountMsat: amount, AmtPaidMsat: paid, State: state, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	put("short-old", "a", 21_000_000, 1, InvoiceSettled, old)
	for i := 0; i < 60; i++ {
		put(fmt.Sprintf("ok-%02d", i), "a", 1_000, 1_000, InvoiceSettled, old.Add(time.Duration(i+1)*time.Hour))
	}
	put("short-new", "a", 2_000, 1_999, InvoiceSettled, time.Now())
	put("over", "a", 5_000, 6_000, InvoiceSettled, time.Now())
	put("unrecorded", "a", 5_000, 0, InvoiceSettled, time.Now())
	put("open", "a", 5_000, 0, InvoiceOpen, time.Now())
	put("other", "b", 5_000, 1, InvoiceSettled, time.Now())
	got, err := s.InvoicesSettledShort("a", 100)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, inv := range got {
		found[inv.PaymentHash] = true
	}
	if len(got) != 2 || !found["short-old"] || !found["short-new"] {
		t.Fatalf("found %v, want short-old and short-new", found)
	}
	if got, _ := s.InvoicesSettledShort("b", 100); len(got) != 1 || got[0].PaymentHash != "other" {
		t.Fatalf("identity b: %v", got)
	}
}

// A row with an amount no payment can have must count as far too much,
// never as less than nothing: these sums are what a payment is checked
// against. They wrapped, and a pending row of that kind made an identity's
// balance read nine quintillion msat too high and a connection's spending
// that much below zero.
func TestBalanceSumsDoNotWrap(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	const huge, fee = int64(math.MaxInt64), int64(92233720368547758)
	for i, p := range []*Payment{
		{PaymentHash: "p1", AmountMsat: huge, FeeLimitMsat: fee, State: PaymentPending},
		{PaymentHash: "p2", AmountMsat: huge - 5, FeeLimitMsat: fee, State: PaymentPending},
		{PaymentHash: "p3", AmountMsat: huge, FeeMsat: fee, State: PaymentSettled},
	} {
		p.IdentityID, p.ConnectionID, p.CreatedAt = "a", "c", now.Add(time.Duration(i)*time.Second)
		if err := s.PutPayment(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutInvoice(&Invoice{PaymentHash: "i1", IdentityID: "a", AmountMsat: 10_000, AmtPaidMsat: 10_000, State: InvoiceSettled, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	b, err := s.IdentityBalance("a")
	if err != nil {
		t.Fatal(err)
	}
	if b.InFlight != huge || b.Sent != huge || b.Available >= 0 {
		t.Fatalf("balance %+v: in flight and sent should stop at the largest int64, and nothing be available", b)
	}
	if spent, err := s.ConnectionSpent("c", time.Time{}); err != nil || spent != huge {
		t.Fatalf("connection spent %d (%v), want it to stop at the largest int64", spent, err)
	}
}

// A balance that fits is the true balance, whatever its parts come to on the
// way. Adjustments an early version stored can pass the ends of int64 in
// either direction and cancel; a large credit can sit beside a large spend.
// Summed a step at a time and stopped at the ends, the first of these read
// as almost the largest number there is, and the second lost its credit.
func TestBalanceIsExactWhereItFits(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	const huge = int64(math.MaxInt64)
	for n, order := range [][]int64{{-huge, -huge, huge, huge}, {huge, huge, -huge, -huge}, {huge, -huge, -huge, huge}} {
		id := "adj" + strconv.Itoa(n)
		for i, v := range order {
			if err := s.PutAdjustment(&Adjustment{ID: id + strconv.Itoa(i), IdentityID: id, AmountMsat: v, CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		if b, err := s.IdentityBalance(id); err != nil || b.Adjusted != 0 || b.Available != 0 {
			t.Fatalf("adjustments %v come to nothing; balance %+v (%v)", order, b, err)
		}
	}
	// Received and spent the largest int64, and credited 1,000 msat.
	if err := s.PutInvoice(&Invoice{PaymentHash: "big", IdentityID: "b", AmountMsat: huge, AmtPaidMsat: huge, State: InvoiceSettled, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAdjustment(&Adjustment{ID: "credit", IdentityID: "b", AmountMsat: 1000, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPayment(&Payment{PaymentHash: "spent", IdentityID: "b", ConnectionID: "c", AmountMsat: huge - 10, FeeMsat: 10, State: PaymentSettled, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if b, err := s.IdentityBalance("b"); err != nil || b.Available != 1000 || b.Received != huge || b.Sent != huge {
		t.Fatalf("balance %+v (%v), want 1000 msat available", b, err)
	}
}

func TestIdentityBalance(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	// Two settled invoices (one overpaid), one still open, one for someone else.
	for _, inv := range []*Invoice{
		{PaymentHash: "i1", IdentityID: "a", AmountMsat: 10_000, AmtPaidMsat: 10_000, State: InvoiceSettled, CreatedAt: now},
		{PaymentHash: "i2", IdentityID: "a", AmountMsat: 5_000, AmtPaidMsat: 6_000, State: InvoiceSettled, CreatedAt: now.Add(time.Second)},
		{PaymentHash: "i3", IdentityID: "a", AmountMsat: 99_000, State: InvoiceOpen, CreatedAt: now.Add(2 * time.Second)},
		{PaymentHash: "i4", IdentityID: "b", AmountMsat: 50_000, AmtPaidMsat: 50_000, State: InvoiceSettled, CreatedAt: now},
	} {
		if err := s.PutInvoice(inv); err != nil {
			t.Fatal(err)
		}
	}
	// A settled, a pending and a failed payment.
	for _, p := range []*Payment{
		{PaymentHash: "p1", IdentityID: "a", ConnectionID: "c", AmountMsat: 3_000, FeeLimitMsat: 1_000, FeeMsat: 10, State: PaymentSettled, CreatedAt: now},
		{PaymentHash: "p2", IdentityID: "a", ConnectionID: "c", AmountMsat: 2_000, FeeLimitMsat: 1_000, State: PaymentPending, CreatedAt: now},
		{PaymentHash: "p3", IdentityID: "a", ConnectionID: "c", AmountMsat: 70_000, FeeLimitMsat: 1_000, State: PaymentFailed, CreatedAt: now},
	} {
		if err := s.PutPayment(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutAdjustment(&Adjustment{ID: "x1", IdentityID: "a", AmountMsat: 100_000, Note: "opening", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAdjustment(&Adjustment{ID: "x2", IdentityID: "a", AmountMsat: -40_000, CreatedAt: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAdjustment(&Adjustment{ID: "x3", IdentityID: "a", AmountMsat: 0, CreatedAt: now}); err == nil {
		t.Fatal("zero adjustment must be refused")
	}
	b, err := s.IdentityBalance("a")
	if err != nil {
		t.Fatal(err)
	}
	want := Balance{Received: 16_000, Sent: 3_010, InFlight: 3_000, Adjusted: 60_000, Available: 16_000 + 60_000 - 3_010 - 3_000}
	if b != want {
		t.Fatalf("balance: got %+v want %+v", b, want)
	}
	if ob, _ := s.IdentityBalance("b"); ob.Available != 50_000 {
		t.Fatalf("other identity: %+v", ob)
	}
	if nb, _ := s.IdentityBalance("nobody"); nb != (Balance{}) {
		t.Fatalf("unknown identity: %+v", nb)
	}
	adjs, _ := s.ListAdjustments("a", 0, 10)
	if len(adjs) != 2 || adjs[0].ID != "x2" {
		t.Fatalf("adjustments newest first: %+v", adjs)
	}
}

// A retried payment replaces its row. It must then be counted once: the
// first version of PutPayment left the failed attempt's index entry behind,
// and every balance and budget saw the settled retry twice.
func TestRetriedPaymentCountedOnce(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t0 := time.Now().Add(-time.Minute)
	if err := s.PutPayment(&Payment{PaymentHash: "h", IdentityID: "a", ConnectionID: "c", AmountMsat: 5_000, FeeLimitMsat: 1_000, State: PaymentFailed, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPayment(&Payment{PaymentHash: "h", IdentityID: "a", ConnectionID: "c", AmountMsat: 5_000, FeeLimitMsat: 1_000, FeeMsat: 7, State: PaymentSettled, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b, _ := s.IdentityBalance("a")
	if b.Sent != 5_007 {
		t.Fatalf("retried payment counted %d msat sent, want 5007", b.Sent)
	}
	if spent, _ := s.ConnectionSpent("c", time.Time{}); spent != 5_007 {
		t.Fatalf("connection spent %d, want 5007", spent)
	}
	if list, _ := s.ListPayments("a", 0, 10); len(list) != 1 {
		t.Fatalf("history shows %d rows for one payment", len(list))
	}
}

func TestUpdateInvoiceIsCompareAndSet(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutInvoice(&Invoice{PaymentHash: "i", IdentityID: "a", AmountMsat: 1_000, State: InvoiceOpen, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	settle := func(inv *Invoice) bool {
		if inv.State == InvoiceSettled {
			return false
		}
		inv.State, inv.AmtPaidMsat = InvoiceSettled, 1_000
		return true
	}
	cancel := func(inv *Invoice) bool {
		if inv.State != InvoiceOpen {
			return false
		}
		inv.State = InvoiceCanceled
		return true
	}
	// Settle, then a stale cancellation: the settlement stands.
	if _, err := s.UpdateInvoice("i", settle); err != nil {
		t.Fatal(err)
	}
	if inv, _ := s.UpdateInvoice("i", cancel); inv.State != InvoiceSettled {
		t.Fatalf("a cancellation overwrote a settlement: %s", inv.State)
	}
	if _, err := s.UpdateInvoice("missing", settle); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing invoice: %v", err)
	}
}

// A claimed request stays claimed across a reopen of the database (a restart
// of core), and its record goes once it is too old to be accepted anyway.
func TestClaimRequestSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	if first, err := st.ClaimRequest("aa", now.Add(2*time.Minute), now); err != nil || !first {
		t.Fatalf("first claim: %v %v", first, err)
	}
	if first, err := st.ClaimRequest("aa", now.Add(2*time.Minute), now); err != nil || first {
		t.Fatalf("second claim in the same process: %v %v", first, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if first, err := st.ClaimRequest("aa", now.Add(2*time.Minute), now.Add(time.Minute)); err != nil || first {
		t.Fatalf("claim after reopen: %v %v (a restart must not forget a handled request)", first, err)
	}
	if first, err := st.ClaimRequest("", now, now); err == nil || first {
		t.Fatal("an empty request id was claimed")
	}
	// Past `until` the record is dropped by the next claim, whatever it is for.
	if first, err := st.ClaimRequest("bb", now.Add(10*time.Minute), now.Add(3*time.Minute)); err != nil || !first {
		t.Fatalf("claim bb: %v %v", first, err)
	}
	n := 0
	_ = st.db.View(func(tx *bolt.Tx) error {
		n = tx.Bucket(bNWCRequests).Stats().KeyN
		return nil
	})
	if n != 1 {
		t.Fatalf("%d records kept, want 1 (the expired one should be gone)", n)
	}
}

// A revocation is never undone: not by a copy of the connection loaded
// before it, and not by noting that the connection was used.
func TestRevocationIsNeverUndone(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutConnection(&Connection{ID: "c", IdentityID: "i", ClientPubkey: strings.Repeat("ab", 32), Label: "app", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// What a request holds from when it began.
	stale, err := s.GetConnection("c")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	if c, err := s.RevokeConnection("c", at); err != nil || c.RevokedAt == nil {
		t.Fatalf("revoke: %+v, %v", c, err)
	}
	// Revoking again keeps the first time.
	if c, _ := s.RevokeConnection("c", at.Add(time.Hour)); !c.RevokedAt.Equal(at) {
		t.Errorf("a second revocation moved the time to %v", c.RevokedAt)
	}
	used := at.Add(time.Minute)
	if err := s.TouchConnection("c", used); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetConnection("c"); got.RevokedAt == nil || got.LastUsedAt == nil || !got.LastUsedAt.Equal(used) || got.Label != "app" {
		t.Fatalf("after noting its use: %+v", got)
	}
	// The stale copy, written whole.
	stale.LastUsedAt = &used
	if err := s.PutConnection(stale); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetConnection("c"); got.RevokedAt == nil || !got.RevokedAt.Equal(at) {
		t.Fatalf("a copy from before the revocation undid it: %+v", got)
	}
	if stale.RevokedAt == nil {
		t.Error("the caller's copy was not told of the revocation")
	}
	if err := s.TouchConnection("nope", used); !errors.Is(err, ErrNotFound) {
		t.Errorf("noting the use of a connection that does not exist: %v", err)
	}
}
