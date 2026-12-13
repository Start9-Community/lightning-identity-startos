package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/guardapi"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// Core waits for the guard's answer to a payment as long as the guard says
// it will wait for LND's, and the operator may have changed that. A figure
// the status does not give, or one that makes no sense, is not waited on.
func TestCoreWaitsAsLongAsTheGuardSays(t *testing.T) {
	dir := t.TempDir()
	s := &Service{cfg: Config{CredentialsDir: dir}}
	publish := func(doc string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if s.SendingEnabled() || s.sendWait() != defaultSendWait {
		t.Fatalf("with no status: sending %v, wait %v", s.SendingEnabled(), s.sendWait())
	}
	for doc, want := range map[string]time.Duration{
		`{"sending_enabled":true,"pay_wait_seconds":200}`:    200 * time.Second,
		`{"sending_enabled":true,"pay_wait_seconds":5}`:      5 * time.Second,
		`{"sending_enabled":true}`:                           defaultSendWait, // a guard that does not say
		`{"sending_enabled":true,"pay_wait_seconds":0}`:      defaultSendWait,
		`{"sending_enabled":true,"pay_wait_seconds":-3}`:     defaultSendWait,
		`{"sending_enabled":true,"pay_wait_seconds":100000}`: defaultSendWait,
	} {
		publish(doc)
		if got := s.sendWait(); got != want || !s.SendingEnabled() {
			t.Errorf("%s: wait %v, want %v (sending %v)", doc, got, want, s.SendingEnabled())
		}
	}
	publish(`not json`)
	if s.SendingEnabled() || s.sendWait() != defaultSendWait {
		t.Fatalf("with a status that cannot be read: sending %v, wait %v", s.SendingEnabled(), s.sendWait())
	}
	// A test's own figure comes before the guard's.
	publish(`{"sending_enabled":true,"pay_wait_seconds":200}`)
	old := SendWait
	SendWait = 30 * time.Millisecond
	defer func() { SendWait = old }()
	if got := s.sendWait(); got != 30*time.Millisecond {
		t.Fatalf("with SendWait set: %v", got)
	}
}

// "The guard has no record of this payment" means it was never made only of
// a payment begun after the guard's record begins. When the guard does not
// say where that is, nothing is assumed.
func TestWhatTheGuardsRecordCovers(t *testing.T) {
	dir := t.TempDir()
	s := &Service{cfg: Config{CredentialsDir: dir}}
	since := time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)
	row := func(at time.Time) *store.Payment { return &store.Payment{PaymentHash: "h", CreatedAt: at} }
	if s.guardRemembers(row(since.Add(time.Hour)), nil) {
		t.Fatal("with no status, a payment was taken to be within the guard's record")
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"sending_enabled":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if s.guardRemembers(row(since.Add(time.Hour)), nil) {
		t.Fatal("with a status that does not say where the record begins, a payment was taken to be within it")
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"sending_enabled":true,"payments_since":"2031-01-02T03:04:05Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for at, want := range map[time.Time]bool{since.Add(-time.Second): false, since: false, since.Add(time.Second): true} {
		if got := s.guardRemembers(row(at), nil); got != want {
			t.Errorf("a payment begun at %v, record from %v: within it = %v, want %v", at, since, got, want)
		}
	}
}

// What core books for a payment is bounded by the row it was made for: the
// amount asked and the fee limit given. A result that says more is not taken
// at its word, whoever says it.
func TestWhatIsBookedIsBoundedByTheRow(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	for i, c := range []struct {
		value, fee         int64
		wantValue, wantFee int64
	}{
		{10_000, 40, 10_000, 40},        // as asked
		{0, 0, 10_000, 0},               // nothing said of the amount
		{9_000, 100, 9_000, 100},        // less than asked, and the fee limit to the msat
		{10_001, 101, 10_000, 100},      // a little more than either
		{5_000_000, 7_000, 10_000, 100}, // some other payment's figures
		{-1, -5, 10_000, 0},
	} {
		p := &store.Payment{PaymentHash: strings.Repeat("ab", 31) + "0" + string(rune('0'+i)), IdentityID: "id", AmountMsat: 10_000, FeeLimitMsat: 100, State: store.PaymentPending, CreatedAt: time.Now().UTC()}
		if err := s.Store().PutPayment(p); err != nil {
			t.Fatal(err)
		}
		if got := s.applyGuardVerdict(p, guardPayment{Status: guardapi.PaySucceeded, PaymentHash: p.PaymentHash, ValueMsat: c.value, FeeMsat: c.fee}); got != store.PaymentSettled {
			t.Fatalf("a payment that succeeded is %q", got)
		}
		got, err := s.Store().GetPayment(p.PaymentHash)
		if err != nil || got.AmountMsat != c.wantValue || got.FeeMsat != c.wantFee {
			t.Errorf("told the payment cost %d + %d msat, for a row of 10000 with a fee limit of 100: booked %d + %d (%v), want %d + %d", c.value, c.fee, got.AmountMsat, got.FeeMsat, err, c.wantValue, c.wantFee)
		}
	}
}

// "Unknown" comes with where the guard's record begins, and that is what
// decides: a payment begun before it stays pending for the operator, however
// the status the guard last published reads; one begun after it was never
// made.
func TestUnknownIsReadByTheRecordThatCameWithIt(t *testing.T) {
	dir := t.TempDir()
	s := domainsCore(t, dir, "", "https://pay.example")
	defer s.Close()
	old := UnknownAfter
	UnknownAfter = 0
	defer func() { UnknownAfter = old }()
	if err := os.MkdirAll(filepath.Join(dir, "cred"), 0o750); err != nil {
		t.Fatal(err)
	}
	// What was published says the record is a year long.
	stale := time.Now().Add(-365 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(dir, "cred", "status.json"), []byte(`{"sending_enabled":true,"payments_since":"`+stale+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	row := func(n string, age time.Duration) *store.Payment {
		p := &store.Payment{PaymentHash: strings.Repeat("cd", 31) + n, IdentityID: "id", AmountMsat: 10_000, FeeLimitMsat: 100, State: store.PaymentPending, CreatedAt: time.Now().Add(-age).UTC()}
		if err := s.Store().PutPayment(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	since := time.Now().Add(-29 * 24 * time.Hour).UTC()
	unknown := guardPayment{Status: guardapi.PayUnknown, RecordSince: &since}
	if got := s.applyGuardVerdict(row("01", 30*24*time.Hour), unknown); got != store.PaymentPending {
		t.Fatalf("a payment from before the guard's record, which the guard does not know: %q, want pending", got)
	}
	if got := s.applyGuardVerdict(row("02", 28*24*time.Hour), unknown); got != store.PaymentFailed {
		t.Fatalf("a payment from within the guard's record, which the guard does not know: %q, want failed", got)
	}
	// Without it, what was published is all there is.
	if got := s.applyGuardVerdict(row("03", 30*24*time.Hour), guardPayment{Status: guardapi.PayUnknown}); got != store.PaymentFailed {
		t.Fatalf("with nothing but the published record to go by: %q, want failed", got)
	}
}

// A payment the guard held and cannot account for stays pending, with its
// amount held, however old it is and wherever the guard's record begins: the
// guard has not said it was never made.
func TestAnUnresolvedPaymentStaysPending(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	old := UnknownAfter
	UnknownAfter = 0
	defer func() { UnknownAfter = old }()
	for i, age := range []time.Duration{time.Second, time.Hour, 40 * 24 * time.Hour} {
		p := &store.Payment{PaymentHash: strings.Repeat("ef", 31) + "0" + string(rune('0'+i)), IdentityID: "id", AmountMsat: 10_000, FeeLimitMsat: 100, State: store.PaymentPending, CreatedAt: time.Now().Add(-age).UTC()}
		if err := s.Store().PutPayment(p); err != nil {
			t.Fatal(err)
		}
		if got := s.applyGuardVerdict(p, guardPayment{Status: guardapi.PayUnresolved, PaymentHash: p.PaymentHash}); got != store.PaymentPending {
			t.Fatalf("a payment %v old that the guard cannot account for: %q, want pending", age, got)
		}
	}
}
