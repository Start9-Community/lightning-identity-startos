package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/edge"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guard"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// One service, two domains, and "alice" on both: guard, core and edge
// against the fake LND, with requests arriving for each domain the way the
// OS proxy delivers them (one listener, the Host header telling them apart).
//
// alice@a.test and alice@b.test are two identities. Everything a payer can
// reach has to keep them apart: the document, the invoice and what it
// commits to, the verify endpoint, the balance, and the wallet.
func TestTwoDomainsOneName(t *testing.T) {
	dir := t.TempDir()
	sockDir, _ := os.MkdirTemp("/tmp", "li")
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	lnd := newFakeLND(t, dir)
	me := uint32(os.Getuid())
	ctx, cancel := context.WithCancel(context.Background())
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	credDir := filepath.Join(dir, "credentials")
	_, cidr, _ := net.ParseCIDR("127.0.0.0/8")
	g, err := guard.New(guard.Config{
		LNDRestURL: lnd.srv.URL, LNDCAFile: lnd.caFile, AdminMacaroon: lnd.adminMacaroonFile(t, dir),
		CredentialsDir: credDir, StateDir: filepath.Join(dir, "guard"), SocketPath: filepath.Join(sockDir, "g.sock"),
		AllowedUIDs: []uint32{me}, IPRange: cidr, Log: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	guardDone := make(chan struct{})
	go func() { _ = g.Run(ctx); close(guardDone) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-guardDone:
		case <-time.After(3 * time.Second):
		}
		time.Sleep(50 * time.Millisecond)
	})
	waitFor(t, "receive credential", 10*time.Second, func() bool {
		st, err := os.Stat(filepath.Join(credDir, "recv.macaroon"))
		return err == nil && st.Size() > 0
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := itoa(ln.Addr().(*net.TCPAddr).Port)
	baseA, baseB := "http://a.test:"+port, "http://b.test:"+port

	identDir := filepath.Join(dir, "identities")
	svc, err := core.New(core.Config{
		DataDir: filepath.Join(dir, "core"), CredentialsDir: credDir, IdentitiesDir: identDir,
		GuardSocket: filepath.Join(sockDir, "g.sock"), EdgeSocket: filepath.Join(sockDir, "e.sock"), EdgeUIDs: []uint32{me},
		LNDRestURL: lnd.srv.URL, LNDCAFile: lnd.caFile,
		Domains:       []string{baseA, baseB},
		InvoiceExpiry: 10 * time.Minute, Log: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	svc.PublishIdentities()
	n := nwc.New(svc, logger) // before anything runs, as cmd/core does
	go svc.ServeEdge(ctx)
	go svc.WatchInvoices(ctx)

	ids := identity.NewWatcher(identDir)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go ids.Run(stop, 50*time.Millisecond, nil)
	es := edge.New(edge.Options{Identities: ids, Core: &ipc.Client{Path: filepath.Join(sockDir, "e.sock"), Timeout: 10 * time.Second}, Log: logger, InvoicesPerMinute: 1000, RequestsPerMinute: 1000})
	hs := &http.Server{Handler: es}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })

	// Every name resolves to the one listener, as every domain's DNS record
	// points at the one node. The URL's host is what arrives as Host.
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+port)
		},
	}}
	get := func(url string, out any) int {
		t.Helper()
		res, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if out != nil && res.StatusCode == 200 {
			if err := json.Unmarshal(body, out); err != nil {
				t.Fatalf("GET %s: %v in %s", url, err, body)
			}
		}
		return res.StatusCode
	}

	newOn := func(domain, name string) *store.Identity {
		t.Helper()
		id, err := svc.NewIdentity(domain, name, name+" of "+domain, "", false, 1000, 1_000_000_000, 100, nil, "")
		if err != nil {
			t.Fatalf("%s@%s: %v", name, domain, err)
		}
		return id
	}
	aliceA, aliceB := newOn("a.test", "alice"), newOn("b.test", "alice")
	newOn("b.test", "bob")
	if _, err := svc.NewIdentity("a.test", "alice", "", "", false, 1000, 1_000_000, 0, nil, ""); !errors.Is(err, store.ErrNameTaken) {
		t.Fatalf("a second alice@a.test: %v", err)
	}
	waitFor(t, "edge sees both alices", 5*time.Second, func() bool {
		d := ids.Doc()
		return d.Find("a.test", "alice") != nil && d.Find("b.test", "alice") != nil && d.Find("b.test", "bob") != nil
	})

	// ---- each domain's own document, callback and invoice ----
	pay := func(base, address string, want *store.Identity) (hash string, doc lnurl.PayResponse) {
		t.Helper()
		if code := get(base+"/.well-known/lnurlp/alice", &doc); code != 200 {
			t.Fatalf("%s lnurlp: %d", address, code)
		}
		if doc.Callback != base+"/lnurlp/alice/callback" {
			t.Fatalf("%s callback is %q: a wallet would be sent to another domain", address, doc.Callback)
		}
		if !strings.Contains(doc.Metadata, address) {
			t.Fatalf("%s metadata does not name it: %s", address, doc.Metadata)
		}
		var cb lnurl.CallbackResponse
		if code := get(doc.Callback+"?amount=5000", &cb); code != 200 {
			t.Fatalf("%s callback: %d", address, code)
		}
		prefix := base + "/lnurlp/alice/verify/"
		if !strings.HasPrefix(cb.Verify, prefix) {
			t.Fatalf("%s verify URL is %q", address, cb.Verify)
		}
		hash = strings.TrimPrefix(cb.Verify, prefix)
		inv, err := svc.Store().GetInvoice(hash)
		if err != nil {
			t.Fatalf("%s invoice: %v", address, err)
		}
		if inv.IdentityID != want.ID {
			t.Fatalf("the invoice asked for at %s belongs to another identity", address)
		}
		// The invoice commits to the metadata the payer was shown, which
		// names this address and not its namesake.
		sum := sha256.Sum256([]byte(doc.Metadata))
		lnd.mu.Lock()
		row := lnd.invoices[hash]
		lnd.mu.Unlock()
		if row == nil || hex.EncodeToString(row.DescHash) != hex.EncodeToString(sum[:]) {
			t.Fatalf("%s: the invoice at LND does not commit to the metadata shown", address)
		}
		return hash, doc
	}
	hashA, docA := pay(baseA, "alice@a.test", aliceA)
	hashB, docB := pay(baseB, "alice@b.test", aliceB)
	if docA.Metadata == docB.Metadata {
		t.Fatal("both alices show the same metadata")
	}

	// ---- a name exists only on its own domain ----
	if code := get(baseB+"/.well-known/lnurlp/bob", nil); code != 200 {
		t.Errorf("bob@b.test: %d", code)
	}
	if code := get(baseA+"/.well-known/lnurlp/bob", nil); code != 404 {
		t.Errorf("bob is served on a.test: %d", code)
	}
	if code := get(baseA+"/lnurlp/bob/callback?amount=5000", nil); code != 404 {
		t.Errorf("bob takes payments on a.test: %d", code)
	}
	// ...and a host that is neither domain gets nobody's.
	if code := get("http://c.test:"+port+"/.well-known/lnurlp/alice", nil); code != 404 {
		t.Errorf("alice is served for a host that is not the service's: %d", code)
	}
	if code := get("http://127.0.0.1:"+port+"/.well-known/lnurlp/alice", nil); code != 404 {
		t.Errorf("alice is served for a bare address: %d", code)
	}

	// ---- an invoice is one identity's, for verify too ----
	var v lnurl.VerifyResponse
	if code := get(baseA+"/lnurlp/alice/verify/"+hashA, &v); code != 200 || v.Settled {
		t.Fatalf("verify of alice@a.test's invoice on a.test: %d %+v", code, v)
	}
	if code := get(baseB+"/lnurlp/alice/verify/"+hashA, nil); code != 404 {
		t.Fatalf("alice@a.test's invoice can be asked about as alice@b.test: %d", code)
	}
	if code := get(baseA+"/lnurlp/alice/verify/"+hashB, nil); code != 404 {
		t.Fatalf("alice@b.test's invoice can be asked about as alice@a.test: %d", code)
	}
	if code := get(baseA+"/lnurlp/bob/verify/"+hashA, nil); code != 404 {
		t.Fatalf("alice@a.test's invoice can be asked about as bob@a.test: %d", code)
	}

	// ---- a payment credits the alice it was for ----
	lnd.settle(hashA)
	waitFor(t, "alice@a.test's invoice settled", 10*time.Second, func() bool {
		i, _ := svc.Store().GetInvoice(hashA)
		return i != nil && i.State == store.InvoiceSettled
	})
	if b, _ := svc.Balance(aliceA.ID); b.Available != 5000 {
		t.Errorf("alice@a.test balance: %d", b.Available)
	}
	if b, _ := svc.Balance(aliceB.ID); b.Available != 0 {
		t.Errorf("alice@b.test was credited with alice@a.test's payment: %d", b.Available)
	}
	if code := get(baseA+"/lnurlp/alice/verify/"+hashA, &v); code != 200 || !v.Settled {
		t.Errorf("verify after settlement: %d %+v", code, v)
	}

	// ---- a wallet's invoice is its own identity's ----
	conn := &store.Connection{ID: "c-b", IdentityID: aliceB.ID, Label: "b", ClientPubkey: strings.Repeat("22", 32), Methods: nwc.AllMethods(), CreatedAt: time.Now()}
	if err := svc.Store().PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	var made struct {
		Error  *struct{ Code, Message string } `json:"error"`
		Result struct {
			PaymentHash string `json:"payment_hash"`
		} `json:"result"`
	}
	if err := json.Unmarshal(n.DispatchForTest(ctx, aliceB, conn, "make_invoice", json.RawMessage(`{"amount":7000}`)), &made); err != nil || made.Error != nil {
		t.Fatalf("make_invoice for alice@b.test: %v %+v", err, made.Error)
	}
	if inv, err := svc.Store().GetInvoice(made.Result.PaymentHash); err != nil || inv.IdentityID != aliceB.ID {
		t.Fatalf("the invoice alice@b.test's wallet made: %+v %v", inv, err)
	}

	// ---- what edge may ask of core ----
	// The two request types that name an identity name its domain too. An
	// address is found by both parts or not at all, and each part is
	// bounded before anything is looked up.
	edgeSock := &ipc.Client{Path: filepath.Join(sockDir, "e.sock"), Timeout: 5 * time.Second}
	ask := func(typ string, params map[string]any) error {
		c, cc := context.WithTimeout(ctx, 5*time.Second)
		defer cc()
		return edgeSock.Call(c, typ, params, nil)
	}
	for why, params := range map[string]map[string]any{
		"no domain":                {"identity": "alice", "amount_msat": 5000},
		"a domain not served":      {"identity": "alice", "domain": "c.test", "amount_msat": 5000},
		"a name not on the domain": {"identity": "bob", "domain": "a.test", "amount_msat": 5000},
	} {
		if err := ask("create_invoice", params); err == nil {
			t.Errorf("create_invoice with %s was accepted", why)
		}
	}
	// Too long is refused for being too long, before any lookup.
	for why, params := range map[string]map[string]any{
		"an oversized domain": {"identity": "alice", "domain": strings.Repeat("a", lnurl.MaxDomain+1), "amount_msat": 5000},
		"an oversized name":   {"identity": strings.Repeat("a", lnurl.MaxName+1), "domain": "a.test", "amount_msat": 5000},
	} {
		if err := ask("create_invoice", params); err == nil || err.Error() != "request too large" {
			t.Errorf("create_invoice with %s: %v", why, err)
		}
		params["payment_hash"] = hashA
		if err := ask("verify_invoice", params); err == nil || err.Error() != "bad request" {
			t.Errorf("verify_invoice with %s: %v", why, err)
		}
	}
	if err := ask("create_invoice", map[string]any{"identity": "alice", "domain": "A.Test", "amount_msat": 5000}); err != nil {
		t.Errorf("create_invoice for alice@a.test: %v", err)
	}
	for why, params := range map[string]map[string]any{
		"no domain":        {"payment_hash": hashA, "identity": "alice"},
		"no name":          {"payment_hash": hashA, "domain": "a.test"},
		"the other domain": {"payment_hash": hashA, "identity": "alice", "domain": "b.test"},
	} {
		if err := ask("verify_invoice", params); err == nil {
			t.Errorf("verify_invoice with %s was answered", why)
		}
	}
	if err := ask("verify_invoice", map[string]any{"payment_hash": hashA, "identity": "alice", "domain": "a.test"}); err != nil {
		t.Errorf("verify_invoice for alice@a.test: %v", err)
	}

	hashDisabled, _ := pay(baseA, "alice@a.test", aliceA)
	aliceA.Disabled = true
	if err := svc.UpdateIdentity(aliceA); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "edge withdraws the disabled identity", 5*time.Second, func() bool {
		return ids.Doc().Find("a.test", "alice") == nil
	})
	if code := get(baseA+"/.well-known/lnurlp/alice", nil); code != 404 {
		t.Errorf("the disabled address still resolves: %d", code)
	}
	if code := get(baseA+"/lnurlp/alice/callback?amount=5000", nil); code != 404 {
		t.Errorf("the disabled address still issues invoices: %d", code)
	}
	v = lnurl.VerifyResponse{}
	if code := get(baseA+"/lnurlp/alice/verify/"+hashDisabled, &v); code != 200 || v.Settled {
		t.Fatalf("the disabled identity's unpaid invoice cannot be verified: %d %+v", code, v)
	}
	lnd.settle(hashDisabled)
	waitFor(t, "the disabled identity's invoice settles", 10*time.Second, func() bool {
		inv, _ := svc.Store().GetInvoice(hashDisabled)
		return inv != nil && inv.State == store.InvoiceSettled
	})
	v = lnurl.VerifyResponse{}
	if code := get(baseA+"/lnurlp/alice/verify/"+hashDisabled, &v); code != 200 || !v.Settled || v.Preimage == nil {
		t.Errorf("the disabled identity's settled invoice cannot be verified: %d %+v", code, v)
	}
	if code := get(baseB+"/lnurlp/alice/verify/"+hashDisabled, nil); code != 404 {
		t.Errorf("the disabled identity's invoice verifies on another domain: %d", code)
	}

	// ---- an invoice outlives its identity's move ----
	// The payer's wallet holds the verify URL of the address it paid. Moving
	// the identity afterwards changes where new payments go, not what that
	// invoice was: it verifies where it was issued, and nowhere else.
	var bobCB lnurl.CallbackResponse
	if code := get(baseB+"/lnurlp/bob/callback?amount=6000", &bobCB); code != 200 {
		t.Fatalf("bob@b.test callback: %d", code)
	}
	hashBob := strings.TrimPrefix(bobCB.Verify, baseB+"/lnurlp/bob/verify/")
	bob, err := svc.Store().GetIdentityByAddress("bob", "b.test")
	if err != nil {
		t.Fatal(err)
	}
	bob.Domain = "a.test"
	if err := svc.UpdateIdentity(bob); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "edge sees bob on a.test", 5*time.Second, func() bool {
		d := ids.Doc()
		return d.Find("a.test", "bob") != nil && d.Find("b.test", "bob") == nil
	})
	if code := get(baseB+"/.well-known/lnurlp/bob", nil); code != 404 {
		t.Errorf("bob's old address still resolves: %d", code)
	}
	lnd.settle(hashBob)
	waitFor(t, "the moved identity's invoice settles", 10*time.Second, func() bool {
		inv, _ := svc.Store().GetInvoice(hashBob)
		return inv != nil && inv.State == store.InvoiceSettled
	})
	v = lnurl.VerifyResponse{}
	if code := get(bobCB.Verify, &v); code != 200 || !v.Settled {
		t.Errorf("an invoice paid at bob@b.test cannot be verified there after bob moved: %d %+v", code, v)
	}
	if code := get(baseA+"/lnurlp/bob/verify/"+hashBob, nil); code != 404 {
		t.Errorf("an invoice issued for bob@b.test verifies as bob@a.test: %d", code)
	}
	if b, _ := svc.Balance(bob.ID); b.Available != 6000 {
		t.Errorf("the moved identity was not credited: %d", b.Available)
	}

	// An invoice that has no address recorded (which the pass at start
	// leaves only where there was none to record) is verified as its
	// identity's address and no other.
	old, err := svc.Store().GetInvoice(hashB)
	if err != nil {
		t.Fatal(err)
	}
	old.Address = ""
	if err := svc.Store().PutInvoice(old); err != nil {
		t.Fatal(err)
	}
	if code := get(baseB+"/lnurlp/alice/verify/"+hashB, nil); code != 200 {
		t.Errorf("an invoice with no recorded address cannot be verified as its identity: %d", code)
	}
	if code := get(baseA+"/lnurlp/alice/verify/"+hashB, nil); code != 404 {
		t.Errorf("an invoice with no recorded address verifies on another domain: %d", code)
	}

	legacy := newOn("a.test", "legacy")
	legacy.MinSendableMsat, legacy.MaxSendableMsat = 11_000_000_000, 12_000_000_000
	if err := svc.Store().PutIdentity(legacy); err != nil {
		t.Fatal(err)
	}
	svc.PublishIdentities()
	waitFor(t, "edge receives the legacy range", 5*time.Second, func() bool {
		entry := ids.Doc().Find("a.test", "legacy")
		return entry != nil && entry.MinMsat == legacy.MinSendableMsat
	})
	var legacyPay lnurl.PayResponse
	if code := get(baseA+"/.well-known/lnurlp/legacy", &legacyPay); code != 200 || legacyPay.MinSendable != 10_000_000_000 || legacyPay.MaxSendable != 10_000_000_000 {
		t.Fatalf("legacy payment range: %d %+v", code, legacyPay)
	}
	if code := get(legacyPay.Callback+"?amount=10000000000", nil); code != 200 {
		t.Fatalf("core did not honor the advertised legacy payment range: %d", code)
	}
}
