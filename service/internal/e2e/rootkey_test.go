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
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guardapi"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
)

// LND signs its own macaroons (admin, invoice, readonly) with root key 0, and
// revoking one of those means regenerating them all. The guard bakes under a
// key of its own instead, so that what this service holds can be revoked
// without touching anything else on the node. These tests are about that:
// which key the credential is under, when it is deleted, and what became of
// the second key, which spend credentials were under before 0.2.0:0.

var (
	recvKey  = strconv.FormatUint(guard.ReceiveRootKeyID, 10)
	spendKey = strconv.FormatUint(guard.RetiredSpendRootKeyID, 10)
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
	// Core is given nothing that can pay: the root key that spend
	// credentials were under before 0.2.0:0 is deleted and never used again.
	if _, err := os.Stat(filepath.Join(credDir, "spend.macaroon")); err == nil {
		t.Fatal("a spend credential exists")
	}
	if recvKey == spendKey || recvKey == "0" || spendKey == "0" {
		t.Fatalf("root keys %s and %s must differ from each other and from LND's own", recvKey, spendKey)
	}
	// The ids travel as JSON; one past 2^63 would not fit the int64 some
	// clients read a uint64 into.
	if guard.ReceiveRootKeyID>>63 != 0 || guard.RetiredSpendRootKeyID>>63 != 0 {
		t.Fatal("a root key id uses the top bit")
	}
	log := r.lnd.keys()
	// Both keys deleted first, and nothing ever baked under key 0.
	if len(log) < 3 || log[0] != "delete "+recvKey || log[1] != "delete "+spendKey {
		t.Fatalf("the guard did not start by deleting its root keys: %q", log)
	}
	for _, e := range log {
		if e == "bake 0" || e == "bake "+spendKey {
			t.Fatalf("a credential was baked under LND's default root key, or under the old spend key: %q", log)
		}
	}
	st, err := r.svc.GuardStatus(r.ctx)
	if err != nil || st["receive_root_key_id"] != recvKey {
		t.Fatalf("status does not name the root key: %v %v", st, err)
	}
}

// startGuard runs a guard (receive only: no gRPC, so it can pay nothing) over the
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

// TestTheGuardLeavesAtOnceWhenItsMacaroonIsRevoked: LND's Revoke Macaroons
// regenerates every root key and restarts LND. The guard holds the admin
// macaroon in memory, so the only cure is to exit and be started again to
// read the new file. On a real node it did not: nothing made it look until
// its next hourly pass, and for that hour nothing in the service could reach
// LND. Core is the one LND refuses first, and core asks the guard to look;
// and the guard looks by itself when LND refuses a call it makes to pay.
func TestTheGuardLeavesAtOnceWhenItsMacaroonIsRevoked(t *testing.T) {
	t.Run("core asks it to look", func(t *testing.T) { guardLeavesWhenRevoked(t, false) })
	t.Run("it is asked to pay", func(t *testing.T) { guardLeavesWhenRevoked(t, true) })
}

func guardLeavesWhenRevoked(t *testing.T, byPaying bool) {
	guard.ExitPause = 0
	guard.AuthPoll = 100 * time.Millisecond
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
	waitFor(t, "receive credential", 10*time.Second, func() bool {
		st, err := os.Stat(filepath.Join(dir, "credentials", "recv.macaroon"))
		return err == nil && st.Size() > 0
	})
	ask := func(typ string, params, out any) {
		t.Helper()
		c := &ipc.Client{Path: filepath.Join(sockDir, "g.sock"), Timeout: 3 * time.Second}
		defer c.Close()
		if err := c.Call(ctx, typ, params, out); err != nil {
			t.Fatal(err)
		}
	}
	// askToLook is what core sends when LND refuses its credential.
	askToLook := func() { ask("rebake", nil, nil) }
	if byPaying {
		a := guard.Authorization{ID: "a1", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Enabled: true, MaxPaymentMsat: 10_000_000, Max24hMsat: 10_000_000}
		raw, _ := json.Marshal(a)
		if err := os.WriteFile(filepath.Join(dir, "guard", "authorization.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "sending enabled", 5*time.Second, func() bool {
			var st map[string]any
			ask("status", nil, &st)
			return st["sending_enabled"] == true
		})
		// A payment while LND accepts the macaroon is just a payment.
		var res guardapi.PayResult
		ask("pay", guardapi.PayRequest{Invoice: makeFakeInvoice(1_000_000, false), FeeLimitMsat: 1000}, &res)
		if res.Status != guardapi.PaySucceeded {
			t.Fatalf("payment before the rotation: %+v", res)
		}
	}
	// Being asked to look is not a reason to leave.
	askToLook()
	time.Sleep(500 * time.Millisecond)
	select {
	case code := <-exited:
		t.Fatalf("the guard exited (%d) though LND accepts its macaroon", code)
	default:
	}
	// The rotation: every root key new, LND restarted.
	f.mu.Lock()
	f.adminRevoked = true
	f.mu.Unlock()
	if byPaying {
		var res guardapi.PayResult
		ask("pay", guardapi.PayRequest{Invoice: makeFakeInvoice(1_000_000, false), FeeLimitMsat: 1000}, &res)
		if res.Status != guardapi.PayRefused || !strings.Contains(res.Reason, "macaroon") {
			t.Fatalf("a payment LND refuses the guard's macaroon for: %+v", res)
		}
	} else {
		askToLook()
	}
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
