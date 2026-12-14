package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// What a version before 0.2.0:0 held for payments in flight, under the
// numbers LND gave their requests, comes back as payments the guard follows
// by their hashes: forgetting one would free that much of the 24-hour window
// while the money is still out.
func TestReservationsOfAnEarlierVersionBecomePayments(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")}
	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	a, b := strings.Repeat("aa", 32), strings.Repeat("bb", 32)
	old := `{"sending_enabled":true,"max_payment_msat":60000,"max_24h_msat":120000,"nonce":"n",
		"ledger":[{"at":"` + time.Now().UTC().Format(time.RFC3339) + `","msat":5000,"payment_hash":"cc"}],
		"reservations":[{"at":"` + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) + `","msat":40000,"hash":"` + a + `"},
		                {"at":"` + time.Now().UTC().Format(time.RFC3339) + `","msat":15000,"hash":"` + strings.ToUpper(b) + `"},
		                {"at":"` + time.Now().UTC().Format(time.RFC3339) + `","msat":3000,"hash":"` + b + `"},
		                {"at":"` + time.Now().UTC().Format(time.RFC3339) + `","msat":2000,"hash":""}]}`
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "state.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	// Of two entries for one hash one is followed and the other counts as
	// spent, as does one with no hash, which LND could never be asked
	// about: 65,000 counted before, 65,000 after.
	if got, spent := g.reservedLocked(), g.spentLocked(time.Now()); got != 55_000 || spent != 10_000 || !g.state.SendingEnabled {
		t.Fatalf("after the upgrade: reserved %d, spent %d, sending %v; want 55000, 10000, on", got, spent, g.state.SendingEnabled)
	}
	for _, h := range []string{a, b} {
		if p := g.payments[h]; p == nil || p.live {
			t.Fatalf("payment %s: %+v, want one that LND will be asked about", h[:4], p)
		}
	}
	if err := g.saveStateLocked(); err != nil {
		t.Fatal(err)
	}
	g.stateMu.Unlock()
	raw, _ := os.ReadFile(filepath.Join(cfg.StateDir, "state.json"))
	if strings.Contains(string(raw), `"reservations"`) || strings.Contains(string(raw), `"nonce"`) || !strings.Contains(string(raw), `"payments"`) {
		t.Fatalf("the state as written back: %s", raw)
	}
	// And again from what was written.
	g2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g2.stateMu.Lock()
	defer g2.stateMu.Unlock()
	if got, spent := g2.reservedLocked(), g2.spentLocked(time.Now()); got != 55_000 || spent != 10_000 {
		t.Fatalf("after a second start: reserved %d, spent %d; want 55000, 10000", got, spent)
	}
	if g2.state.Layout != stateLayout {
		t.Fatalf("the books are marked as layout %d, want %d", g2.state.Layout, stateLayout)
	}
}

func TestPublishedSendingPolicy(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertPublished := func(g *Guard, enabled bool) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(g.cfg.CredentialsDir, "status.json"))
		if err != nil {
			t.Fatal(err)
		}
		var st Status
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		if st.SendingEnabled != enabled {
			t.Fatalf("published sending policy = %v, want %v", st.SendingEnabled, enabled)
		}
	}
	assertPublished(g, false)
	// Nothing has been asked of this guard: sending off and caps of zero are
	// where it starts, not what anyone chose.
	if g.snapshot().SendingConfigured {
		t.Fatal("a new guard says its sending policy was set by the operator")
	}
	// A cap above zero, or sending on, says it was, with or without a
	// request on record.
	for _, set := range []func(on bool){
		func(on bool) { g.state.SendingEnabled = on },
		func(on bool) { g.state.MaxPaymentMsat = map[bool]int64{true: 1}[on] },
		func(on bool) { g.state.Max24hMsat = map[bool]int64{true: 1}[on] },
	} {
		g.stateMu.Lock()
		set(true)
		g.stateMu.Unlock()
		configured := g.snapshot().SendingConfigured
		g.stateMu.Lock()
		set(false)
		g.stateMu.Unlock()
		if !configured || g.snapshot().SendingConfigured {
			t.Fatalf("a guard with one figure of its policy set: configured %v, and %v once it was unset", configured, g.snapshot().SendingConfigured)
		}
	}
	for i, enabled := range []bool{true, false, true} {
		a := Authorization{ID: strconv.Itoa(i), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Enabled: enabled, MaxPaymentMsat: 60_000, Max24hMsat: 120_000}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(g.authPath(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		g.applyAuthorization()
		assertPublished(g, enabled)
		assertPublished(g, enabled)
		g, err = New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		assertPublished(g, enabled)
	}
	if err := g.DisableSending(); err != nil {
		t.Fatal(err)
	}
	assertPublished(g, false)
	// Off, and with both caps lowered to nothing, it reads as a new guard
	// does in every figure, and is still told apart from one.
	if err := g.LowerCaps(0, 0); err != nil {
		t.Fatal(err)
	}
	if st := g.snapshot(); !st.SendingConfigured || st.SendingEnabled || st.MaxPaymentMsat != 0 || st.Max24hMsat != 0 {
		t.Fatalf("after the operator turned sending off and lowered both caps to zero: %+v", st)
	}
	if g, err = New(cfg); err != nil {
		t.Fatal(err)
	} else if !g.snapshot().SendingConfigured {
		t.Fatal("after a restart the guard no longer says its policy was set by the operator")
	}
}

// The guard remembers how the payments it made ended for thirty days, and no
// more than maxOutcomes of them. What it lets go of it says so about: every
// "unknown" comes with where its record begins, which is never earlier than
// the last thing it forgot, and a day short of how far back it remembers. A
// payment that succeeded is the last to go.
func TestWhatTheGuardForgetsItSaysSo(t *testing.T) {
	old := maxOutcomes
	maxOutcomes = 4
	defer func() { maxOutcomes = old }()
	node := newFakeNode()
	g := newPayGuard(t, t.TempDir(), node, 60_000, 500_000, nil)
	now := time.Now().UTC()
	h := func(i int) string { return hashOf("0" + strconv.Itoa(i)) }
	put := func(i int, status string, age time.Duration) {
		t.Helper()
		g.stateMu.Lock()
		defer g.stateMu.Unlock()
		g.setOutcomeLocked(h(i), Outcome{At: now.Add(-age), Result: PayResult{Status: status, PaymentHash: h(i)}})
		if err := g.saveStateLocked(); err != nil {
			t.Fatal(err)
		}
	}
	// A guard that first ran long ago vouches for 29 days, not for more.
	g.stateMu.Lock()
	g.state.Since = now.Add(-90 * 24 * time.Hour)
	g.stateMu.Unlock()
	res := g.Payment(h(9))
	if res.Status != PayUnknown || res.RecordSince == nil {
		t.Fatalf("a payment the guard never made: %+v", res)
	}
	if d := now.Sub(*res.RecordSince); d < 29*24*time.Hour-time.Minute || d > 29*24*time.Hour+time.Minute {
		t.Fatalf("the guard vouches for the last %v, want 29 days", d)
	}
	// One that first ran yesterday vouches from then.
	g.stateMu.Lock()
	g.state.Since = now.Add(-24 * time.Hour)
	g.stateMu.Unlock()
	if res := g.Payment(h(9)); !res.RecordSince.Equal(now.Add(-24 * time.Hour)) {
		t.Fatalf("record since %v, want the guard's first start, %v", res.RecordSince, now.Add(-24*time.Hour))
	}
	put(1, PaySucceeded, 5*time.Hour)
	put(2, PayFailed, 4*time.Hour)
	put(3, PaySucceeded, 3*time.Hour)
	put(4, PayFailed, 2*time.Hour)
	for i := 1; i <= 4; i++ {
		if res := g.Payment(h(i)); res.Status == PayUnknown {
			t.Fatalf("payment %d, with four remembered: %+v", i, res)
		}
	}
	// A fifth: the oldest that did not succeed goes, though one that
	// succeeded is older.
	put(5, PayFailed, time.Hour)
	if a, b := g.Payment(h(1)), g.Payment(h(2)); a.Status != PaySucceeded || b.Status != PayUnknown {
		t.Fatalf("after a fifth: the old success %+v, the old failure %+v", a, b)
	}
	if res := g.Payment(h(2)); !res.RecordSince.Equal(now.Add(-4 * time.Hour)) {
		t.Fatalf("record since %v, want the time of what was forgotten, %v", res.RecordSince, now.Add(-4*time.Hour))
	}
	// With only successes left to drop, the oldest of them goes.
	put(6, PaySucceeded, 50*time.Minute)
	put(7, PaySucceeded, 40*time.Minute)
	put(8, PaySucceeded, 30*time.Minute)
	if a, b := g.Payment(h(1)), g.Payment(h(3)); a.Status != PayUnknown || b.Status != PaySucceeded {
		t.Fatalf("with five successes: the oldest %+v, the next %+v", a, b)
	}
	g.stateMu.Lock()
	kept := len(g.state.Outcomes)
	g.stateMu.Unlock()
	if kept != 4 {
		t.Fatalf("%d outcomes kept, want 4", kept)
	}
	// It is in the published status, and survives a restart.
	raw, _ := os.ReadFile(filepath.Join(g.cfg.StateDir, "state.json"))
	var st State
	if err := json.Unmarshal(raw, &st); err != nil || !st.Forgot.Equal(now.Add(-time.Hour)) {
		t.Fatalf("written down: forgot up to %v (%v), want %v", st.Forgot, err, now.Add(-time.Hour))
	}
	if got := g.snapshot().PaymentsSince; !got.Equal(now.Add(-time.Hour)) {
		t.Fatalf("published: payments_since %v, want %v", got, now.Add(-time.Hour))
	}
	// And one older than thirty days is gone whatever it was. The record
	// then begins no earlier than it, whatever the clock says later.
	g.stateMu.Lock()
	g.state.Forgot = time.Time{}
	g.stateMu.Unlock()
	put(3, PaySucceeded, 31*24*time.Hour)
	if res := g.Payment(h(3)); res.Status != PayUnknown {
		t.Fatalf("a payment that ended 31 days ago: %+v", res)
	}
	g.stateMu.Lock()
	forgot := g.state.Forgot
	g.stateMu.Unlock()
	if !forgot.Equal(now.Add(-31 * 24 * time.Hour)) {
		t.Fatalf("after letting go of an outcome for its age, the record begins no earlier than %v; want %v", forgot, now.Add(-31*24*time.Hour))
	}
}
