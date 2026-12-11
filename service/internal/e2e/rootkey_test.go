package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mac "gopkg.in/macaroon.v2"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guard"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
)

// LND signs its own macaroons (admin, invoice, readonly) with root key 0, and
// revoking one of those means regenerating them all. The guard bakes under
// two keys of its own instead, so that what this service holds can be revoked
// without touching anything else on the node. These tests are about that:
// which key each credential is under, and when the keys are deleted.

var (
	recvKey  = strconv.FormatUint(guard.ReceiveRootKeyID, 10)
	spendKey = strconv.FormatUint(guard.SpendRootKeyID, 10)
)

// keyOf reads a credential file and returns the root key it is under.
func keyOf(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m mac.Macaroon
	if err := m.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	return rootKeyID(&m)
}

func TestCredentialsHaveRootKeysOfTheirOwn(t *testing.T) {
	r := newSendingRig(t, 1_000_000, 10_000_000)
	credDir := filepath.Join(filepath.Dir(r.lnd.caFile), "credentials")
	if k := keyOf(t, filepath.Join(credDir, "recv.macaroon")); k != recvKey {
		t.Fatalf("the receive credential is under root key %s, want %s", k, recvKey)
	}
	if k := keyOf(t, filepath.Join(credDir, "spend.macaroon")); k != spendKey {
		t.Fatalf("the spend credential is under root key %s, want %s", k, spendKey)
	}
	if recvKey == spendKey || recvKey == "0" || spendKey == "0" {
		t.Fatalf("root keys %s and %s must differ from each other and from LND's own", recvKey, spendKey)
	}
	// The ids travel as JSON; one past 2^63 would not fit the int64 some
	// clients read a uint64 into.
	if guard.ReceiveRootKeyID>>63 != 0 || guard.SpendRootKeyID>>63 != 0 {
		t.Fatal("a root key id uses the top bit")
	}
	log := r.lnd.keys()
	// Both keys deleted first, and nothing ever baked under key 0.
	if len(log) < 4 || log[0] != "delete "+recvKey || log[1] != "delete "+spendKey {
		t.Fatalf("the guard did not start by deleting its root keys: %q", log)
	}
	for _, e := range log {
		if e == "bake 0" {
			t.Fatalf("a credential was baked under LND's default root key: %q", log)
		}
	}
	st, err := r.svc.GuardStatus(r.ctx)
	if err != nil || st["receive_root_key_id"] != recvKey || st["spend_root_key_id"] != spendKey {
		t.Fatalf("status does not name the root keys: %v %v", st, err)
	}
}

// startGuard runs a guard (receive only: no gRPC, so no middleware) over the
// given directories until the returned function is called.
func startGuard(t *testing.T, f *fakeLND, dir, sock string) (stop func()) {
	t.Helper()
	_, cidr, _ := net.ParseCIDR("127.0.0.0/8")
	g, err := guard.New(guard.Config{
		LNDRestURL: f.srv.URL, LNDCAFile: f.caFile, AdminMacaroon: filepath.Join(dir, "admin.macaroon"),
		CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: sock,
		AllowedUIDs: []uint32{uint32(os.Getuid())}, IPRange: cidr, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.Run(ctx); close(done) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("the guard did not stop")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(stop)
	return stop
}

// TestARestartRevokesWhatWasIssuedBefore: Rebake Credentials restarts the
// service, and that has to be enough to end every credential the service
// held, on a node where "Revoke Macaroons" would end everyone else's too.
func TestARestartRevokesWhatWasIssuedBefore(t *testing.T) {
	dir := t.TempDir()
	sockDir, _ := os.MkdirTemp("/tmp", "li")
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	f := newFakeLND(t, dir)
	f.adminMacaroonFile(t, dir)
	recvPath := filepath.Join(dir, "credentials", "recv.macaroon")
	bakes := func() int {
		n := 0
		for _, e := range f.keys() {
			if e == "bake "+recvKey {
				n++
			}
		}
		return n
	}
	works := func(path string) error {
		c, err := lnd.New(f.srv.URL, f.caFile, path)
		if err != nil {
			return err
		}
		_, err = c.GetInfo(context.Background())
		return err
	}

	stop := startGuard(t, f, dir, filepath.Join(sockDir, "g1.sock"))
	waitFor(t, "first receive credential", 10*time.Second, func() bool { return bakes() == 1 && works(recvPath) == nil })
	stop()
	// What a copy of the credential looks like: the file, kept elsewhere.
	kept := filepath.Join(dir, "kept.macaroon")
	raw, _ := os.ReadFile(recvPath)
	if err := os.WriteFile(kept, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := works(kept); err != nil {
		t.Fatalf("the copy should work while its root key exists: %v", err)
	}

	// A guard that cannot delete the old keys bakes nothing: a credential
	// baked now would sit under the old key, beside the copy, and the
	// operator would have been told that a restart revokes.
	f.mu.Lock()
	f.deleteErr = true
	f.mu.Unlock()
	stop = startGuard(t, f, dir, filepath.Join(sockDir, "g2.sock"))
	waitFor(t, "the failed revocation is reported", 10*time.Second, func() bool {
		var st struct {
			LastError string `json:"last_error"`
		}
		b, _ := os.ReadFile(filepath.Join(dir, "credentials", "status.json"))
		_ = json.Unmarshal(b, &st)
		return strings.Contains(st.LastError, "revoke the earlier receive credentials")
	})
	if n := bakes(); n != 1 {
		t.Fatalf("the guard baked (%d bakes) without having deleted the old root key", n)
	}
	stop()

	// The restart that works.
	f.mu.Lock()
	f.deleteErr = false
	f.mu.Unlock()
	startGuard(t, f, dir, filepath.Join(sockDir, "g3.sock"))
	waitFor(t, "second receive credential", 10*time.Second, func() bool { return bakes() == 2 && works(recvPath) == nil })
	err := works(kept)
	if err == nil || !lnd.IsPermissionDenied(err) {
		t.Fatalf("a credential from before the restart still works, or failed some other way: %v", err)
	}
	// In order: bake, delete (both keys), bake. Never two bakes under one key.
	var recv []string
	for _, e := range f.keys() {
		if strings.HasSuffix(e, " "+recvKey) {
			recv = append(recv, strings.Fields(e)[0])
		}
	}
	if got := strings.Join(recv, " "); got != "delete bake delete bake" {
		t.Fatalf("receive root key history: %q, want delete bake delete bake", got)
	}
	// LND's own root key is never named in any of it.
	for _, e := range f.keys() {
		if !strings.HasSuffix(e, " "+recvKey) && !strings.HasSuffix(e, " "+spendKey) {
			t.Fatalf("the guard touched a root key that is not its own: %q", e)
		}
	}
}

// TestTurningSendingOffByActionDeletesTheSpendKey: the Authorize Sending
// action can turn sending off as well as on, by the same file. That path
// must revoke at LND exactly as the Admin UI's button does (which
// TestSendingEndToEnd covers).
func TestTurningSendingOffByActionDeletesTheSpendKey(t *testing.T) {
	r := newSendingRig(t, 1_000_000, 10_000_000)
	dir := filepath.Dir(r.lnd.caFile)
	spendPath := filepath.Join(dir, "credentials", "spend.macaroon")
	kept := filepath.Join(dir, "kept.macaroon")
	raw, _ := os.ReadFile(spendPath)
	if err := os.WriteFile(kept, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("ab", 32)
	ask := func() error {
		c, err := lnd.New(r.lnd.srv.URL, r.lnd.caFile, kept)
		if err != nil {
			return err
		}
		_, err = c.TrackPayment(r.ctx, hash)
		return err
	}
	if err := ask(); err != lnd.ErrPaymentNotFound {
		t.Fatalf("the copy should be accepted while sending is on: %v", err)
	}
	deletions := func() int {
		n := 0
		for _, e := range r.lnd.keys() {
			if e == "delete "+spendKey {
				n++
			}
		}
		return n
	}
	before := deletions()
	off, _ := json.Marshal(guard.Authorization{ID: "turn-it-off", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Enabled: false})
	if err := os.WriteFile(filepath.Join(dir, "guard", "authorization.json"), off, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "spend root key deleted at LND", 5*time.Second, func() bool { return deletions() > before })
	if _, err := os.Stat(spendPath); err == nil {
		t.Fatal("the spend credential file is still there")
	}
	err := ask()
	if !lnd.IsPermissionDenied(err) || !strings.Contains(err.Error(), "cannot get macaroon") {
		t.Fatalf("LND should refuse the copy for want of its root key, got %v", err)
	}
	// The receive credential is under the other key and goes on working.
	c, err := r.svc.LND()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetInfo(r.ctx); err != nil {
		t.Fatalf("the receive credential stopped working when sending was turned off: %v", err)
	}
}

// TestARevokedCredentialFailsThePaymentCleanly: when LND refuses the spend
// credential because its root key is gone (sending was turned off as the
// request left core, or the operator deleted the key with lncli), nothing was
// started, and the payment has to be booked as failed. If the refusal were
// taken for an unknown outcome the row would stay pending and hold the
// identity's balance, with no credential left to ask LND how it ended.
func TestARevokedCredentialFailsThePaymentCleanly(t *testing.T) {
	r := newSendingRig(t, 1_000_000, 10_000_000)
	if _, err := r.svc.Adjust(r.alice, 1_000_000, "opening balance"); err != nil {
		t.Fatal(err)
	}
	// The key goes at LND after core has read the invoice with the
	// credential and before it pays with it: the one moment at which a
	// payment request can reach LND on a credential that has just died.
	r.lnd.mu.Lock()
	r.lnd.afterDecode = func() {
		r.lnd.mu.Lock()
		delete(r.lnd.rootKeys, spendKey)
		r.lnd.mu.Unlock()
	}
	r.lnd.mu.Unlock()
	code, msg := r.call("pay_invoice", map[string]any{"invoice": makeFakeInvoice(100_000, false)})
	if code == "" {
		t.Fatalf("a payment went through on a revoked credential: %s", msg)
	}
	pays, err := r.svc.Store().ListPayments(r.alice.ID, 0, 10)
	if err != nil || len(pays) != 1 {
		t.Fatalf("the payment was not attempted, so this test tested nothing: %v %d rows (%s: %s)", err, len(pays), code, msg)
	}
	pend, err := r.svc.Store().PendingPayments()
	if err != nil {
		t.Fatal(err)
	}
	if len(pend) != 0 {
		t.Fatalf("the refused payment is still pending and holds %d msat of the balance (%s: %s)", pend[0].AmountMsat, code, msg)
	}
	bal, err := r.svc.Balance(r.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bal.Available != 1_000_000 || bal.InFlight != 0 {
		t.Fatalf("balance after a refused payment: %d msat available, %d in flight; want all 1000000 available", bal.Available, bal.InFlight)
	}
}

// TestTheGuardLeavesAtOnceWhenItsMacaroonIsRevoked: LND's Revoke Macaroons
// regenerates every root key and restarts LND. The guard holds the admin
// macaroon in memory, so the only cure is to exit and be started again to
// read the new file. On a real node it did not: nothing made it look until
// its next hourly pass, and for that hour nothing in the service could reach
// LND. The broken middleware stream is the signal that arrives at once.
func TestTheGuardLeavesAtOnceWhenItsMacaroonIsRevoked(t *testing.T) {
	guard.ExitPause = 0
	dir := t.TempDir()
	sockDir, _ := os.MkdirTemp("/tmp", "li")
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	f := newFakeLND(t, dir)
	grpcFake := f.startGRPC(t, f.leaf)
	adminHex, err := guard.ReadMacaroonHex(f.adminMacaroonFile(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan int, 8)
	_, cidr, _ := net.ParseCIDR("127.0.0.0/8")
	g, err := guard.New(guard.Config{
		LNDRestURL: f.srv.URL, LNDGRPCAddress: grpcFake.addr, LNDCAFile: f.caFile, AdminMacaroonHex: adminHex,
		CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(sockDir, "g.sock"),
		AllowedUIDs: []uint32{uint32(os.Getuid())}, IPRange: cidr, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Exit: func(code int) {
			select {
			case exited <- code:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		time.Sleep(50 * time.Millisecond)
	})
	waitFor(t, "middleware registered", 10*time.Second, func() bool { return grpcFake.registered() == guard.MiddlewareName })
	waitFor(t, "receive credential", 10*time.Second, func() bool {
		st, err := os.Stat(filepath.Join(dir, "credentials", "recv.macaroon"))
		return err == nil && st.Size() > 0
	})
	// A restart of LND alone is not a reason to leave.
	registrations := grpcFake.registrationCount()
	grpcFake.dropMiddleware()
	waitFor(t, "middleware registered again after a plain restart", 10*time.Second, func() bool {
		return grpcFake.registrationCount() > registrations && grpcFake.registered() == guard.MiddlewareName
	})
	select {
	case code := <-exited:
		t.Fatalf("the guard exited (%d) though LND accepts its macaroon", code)
	default:
	}
	// The rotation: every root key new, LND restarted.
	f.mu.Lock()
	f.adminRevoked = true
	f.mu.Unlock()
	grpcFake.dropMiddleware()
	select {
	case code := <-exited:
		if code != 3 {
			t.Fatalf("exit code %d, want 3", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("LND refuses the guard's macaroon and the guard is still running, waiting for its hourly pass")
	}
}

// TestACredentialLNDStopsAcceptingIsBakedAgain: a credential can die long
// before it expires, with its file still in place. Here its root key is
// deleted behind the guard's back, as `lncli deletemacaroonid` would. Core is
// the one LND tells; core tells the guard; the guard asks LND itself and
// bakes another. Without that the service stayed down until the credential
// neared expiry, most of a day later, or until someone ran Rebake Credentials.
func TestACredentialLNDStopsAcceptingIsBakedAgain(t *testing.T) {
	core.GuardAskEvery = 0
	r := newSendingRig(t, 1_000_000, 10_000_000)
	if _, err := r.svc.Adjust(r.alice, 1_000_000, "opening balance"); err != nil {
		t.Fatal(err)
	}
	bakes := func(key string) int {
		n := 0
		for _, e := range r.lnd.keys() {
			if e == "bake "+key {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		name, key, method string
		params            func() any
	}{
		{"receive", recvKey, "make_invoice", func() any { return map[string]any{"amount": 21000, "description": "after the key went"} }},
		{"spend", spendKey, "pay_invoice", func() any { return map[string]any{"invoice": makeFakeInvoice(50_000, false)} }},
	} {
		if code, msg := r.call(c.method, c.params()); code != "" {
			t.Fatalf("%s before: %s %s", c.method, code, msg)
		}
		before := bakes(c.key)
		r.lnd.mu.Lock()
		delete(r.lnd.rootKeys, c.key)
		r.lnd.mu.Unlock()
		// The first call after is the one that finds out, and fails.
		if code, _ := r.call(c.method, c.params()); code == "" {
			t.Fatalf("%s worked on a credential whose root key is gone", c.method)
		}
		waitFor(t, "the "+c.name+" credential is baked again", 10*time.Second, func() bool {
			if bakes(c.key) == before {
				return false
			}
			code, _ := r.call(c.method, c.params())
			return code == ""
		})
		if pend, _ := r.svc.Store().PendingPayments(); len(pend) != 0 {
			t.Fatalf("a payment refused for the dead %s credential was left pending", c.name)
		}
	}
}
