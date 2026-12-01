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

// A payment the guard let through and has not seen resolve must survive a
// guard restart: forgetting it would free that much of the 24-hour window
// while the money is still in flight.
func TestReservationsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g.stateMu.Lock()
	g.state.SendingEnabled, g.state.MaxPaymentMsat, g.state.Max24hMsat = true, 60_000, 120_000
	g.reservations[7] = &reservation{msat: 40_000, at: time.Now().Add(-time.Minute), hash: "aa"}
	g.reservations[9] = &reservation{msat: 15_000, at: time.Now(), hash: "bb"}
	if err := g.saveStateLocked(); err != nil {
		t.Fatal(err)
	}
	g.stateMu.Unlock()

	g2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g2.stateMu.Lock()
	defer g2.stateMu.Unlock()
	if got := g2.reservedLocked(); got != 55_000 {
		t.Fatalf("reserved after restart = %d, want 55000", got)
	}
	for id, r := range g2.reservations {
		if id < restoredIDBase || !r.unsure {
			t.Fatalf("restored reservation %d: id must be out of LND's range and marked unsure: %+v", id, r)
		}
	}
	// Left alone past the TTL, they are committed as spent, never dropped.
	g2.expireReservationsLocked(time.Now().Add(reservationTTL + time.Minute))
	if got := g2.reservedLocked(); got != 0 {
		t.Fatalf("reserved after expiry = %d", got)
	}
	if got := g2.spentLocked(time.Now()); got != 55_000 {
		t.Fatalf("spent after expiry = %d, want 55000", got)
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
		g.setMiddleware(false)
		g.dropSpendCredential()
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
}

// The middleware's own check of a spend credential: the latch, then the
// nonce of the current authorization. Since the spend root key is deleted
// whenever sending is turned off, LND refuses a credential from an earlier
// period before the guard is asked; this check is what remains if that
// deletion has not happened yet, so it is tested here on its own.
func TestAuthorizedChecksLatchAndNonce(t *testing.T) {
	dir := t.TempDir()
	g, err := New(Config{CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(dir, "g.sock")})
	if err != nil {
		t.Fatal(err)
	}
	g.state.SendingEnabled, g.state.Nonce = true, "current"
	for cond, want := range map[string]string{
		"current": "",
		"earlier": "current sending authorization",
		"":        "current sending authorization",
	} {
		err := g.authorized(cond)
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("nonce %q: %v, want %q", cond, err, want)
		}
	}
	g.state.SendingEnabled = false
	if err := g.authorized("current"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("latch off: %v, want a refusal that says sending is disabled", err)
	}
	// Turning sending off, by either path, leaves a deletion owed.
	if g.spendRevokeOwed {
		t.Fatal("a deletion is owed before anything was turned off")
	}
	if err := g.DisableSending(); err != nil {
		t.Fatal(err)
	}
	if !g.spendRevokeOwed {
		t.Fatal("DisableSending left no deletion owed")
	}
}
