package edge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/ipc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
)

// twoDomains is an edge serving a.example and b.example. alice is on both,
// as two identities with nothing in common; bob is on b.example only; and
// carol is on c.example, which the service no longer answers for.
type twoDomains struct {
	*Server
	sites string
	asked chan ipc.Request
	pk    map[string]string // address -> the identity's NIP-05 pubkey
}

func newTwoDomains(t *testing.T, invoicesPerMinute int) *twoDomains {
	t.Helper()
	dir := t.TempDir()
	td := &twoDomains{sites: t.TempDir(), asked: make(chan ipc.Request, 16), pk: map[string]string{}}
	entry := func(name, domain, base string) identity.Entry {
		pk, _ := nostr.GetPublicKey(nostr.GeneratePrivateKey())
		td.pk[name+"@"+domain] = pk
		return identity.Entry{Name: name, Domain: domain, BaseURL: base, DisplayName: name + " on " + domain, UserPubkey: pk, NIP05: true, MinMsat: 1000, MaxMsat: 100000}
	}
	doc := &identity.Doc{
		Domains: []string{"a.example", "b.example"},
		Identities: []identity.Entry{
			entry("alice", "a.example", "https://a.example"),
			entry("alice", "b.example", "https://b.example:8443"),
			entry("bob", "b.example", "https://b.example:8443"),
			entry("carol", "c.example", "https://c.example"),
		}}
	if err := identity.Write(dir, doc); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(shortTempDir(t), "c.sock")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := &ipc.Server{Path: sock, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: func(ctx context.Context, req ipc.Request) (any, error) {
		td.asked <- req
		switch req.Type {
		case "create_invoice":
			return map[string]string{"pr": "lnbc1test", "payment_hash": "ab"}, nil
		case "verify_invoice":
			return lnurl.VerifyResponse{Status: "OK", PR: "lnbc1test"}, nil
		}
		return map[string]bool{"ok": true}, nil
	}}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)
	td.Server = New(Options{Identities: identity.NewWatcher(dir), Core: &ipc.Client{Path: sock, Timeout: time.Second}, Log: slog.Default(),
		SitesDir: td.sites, InvoicesPerMinute: invoicesPerMinute, RequestsPerMinute: 10000})
	return td
}

// as makes one request the way the OS proxy delivers it for a host.
func (td *twoDomains) as(host, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = host
	r.Header.Set("X-Forwarded-For", "203.0.113.40")
	rec := httptest.NewRecorder()
	td.ServeHTTP(rec, r)
	return rec
}

// noCall fails the test if edge asked core anything.
func (td *twoDomains) noCall(t *testing.T, why string) {
	t.Helper()
	select {
	case req := <-td.asked:
		t.Fatalf("%s: core was asked %s %s", why, req.Type, req.Params)
	default:
	}
}

// The host a request arrives for decides whose document it gets, and every
// URL in that document names the identity's own domain.
func TestEachDomainHasItsOwnNames(t *testing.T) {
	td := newTwoDomains(t, 1000)
	doc := func(host, name string) (int, lnurl.PayResponse) {
		rec := td.as(host, "/.well-known/lnurlp/"+name)
		var res lnurl.PayResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		return rec.Code, res
	}
	code, a := doc("a.example", "alice")
	if code != 200 || a.Callback != "https://a.example/lnurlp/alice/callback" || !strings.Contains(a.Metadata, "alice@a.example") || strings.Contains(a.Metadata, "b.example") {
		t.Fatalf("alice@a.example: %d %+v", code, a)
	}
	code, b := doc("B.Example:8443", "alice") // as a client writes it: any case, with the port
	if code != 200 || b.Callback != "https://b.example:8443/lnurlp/alice/callback" || !strings.Contains(b.Metadata, "alice@b.example") || strings.Contains(b.Metadata, "a.example") {
		t.Fatalf("alice@b.example: %d %+v", code, b)
	}
	if a.Metadata == b.Metadata {
		t.Fatal("two identities answered with the same metadata, so their invoices would commit to the same thing")
	}
	// A name exists only on its own domain.
	if code, _ := doc("b.example", "bob"); code != 200 {
		t.Errorf("bob@b.example: %d", code)
	}
	if code, _ := doc("a.example", "bob"); code != 404 {
		t.Errorf("bob was served on a.example: %d", code)
	}
	// A host that is none of the service's domains gets no one's document:
	// with several domains there is no telling whose it should be.
	for _, host := range []string{"box.local", "abcdef.onion", "c.example", "a.example.evil.test", "", "../a.example"} {
		if code, _ := doc(host, "alice"); code != 404 {
			t.Errorf("host %q was given alice's document: %d", host, code)
		}
	}
	// carol's domain has left the service; her address resolves nowhere.
	for _, host := range []string{"c.example", "a.example", "b.example"} {
		if code, _ := doc(host, "carol"); code != 404 {
			t.Errorf("carol was served for host %q: %d", host, code)
		}
	}
}

func TestNIP05IsPerDomain(t *testing.T) {
	td := newTwoDomains(t, 1000)
	names := func(host, query string) map[string]string {
		rec := td.as(host, "/.well-known/nostr.json"+query)
		var out struct {
			Names map[string]string `json:"names"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("nostr.json for %q: %d %s", host, rec.Code, rec.Body.String())
		}
		return out.Names
	}
	a := names("a.example", "")
	if len(a) != 1 || a["alice"] != td.pk["alice@a.example"] {
		t.Errorf("a.example names: %v", a)
	}
	b := names("b.example", "")
	if len(b) != 2 || b["alice"] != td.pk["alice@b.example"] || b["bob"] != td.pk["bob@b.example"] {
		t.Errorf("b.example names: %v", b)
	}
	if a["alice"] == b["alice"] {
		t.Fatal("the same key verifies alice on both domains")
	}
	if got := names("a.example", "?name=bob"); len(got) != 0 {
		t.Errorf("bob is verified on a.example: %v", got)
	}
	for _, host := range []string{"box.local", "c.example", ""} {
		if got := names(host, ""); len(got) != 0 {
			t.Errorf("host %q verifies %v", host, got)
		}
	}
}

// What edge asks of core names the whole address, and a request for no
// domain of the service never reaches core.
func TestCallbackAndVerifyCarryTheDomain(t *testing.T) {
	td := newTwoDomains(t, 1000)
	rec := td.as("b.example", "/lnurlp/alice/callback?amount=5000")
	if rec.Code != 200 {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}
	req := <-td.asked
	var p lnurl.CallbackRequest
	_ = json.Unmarshal(req.Params, &p)
	if req.Type != "create_invoice" || p.Identity != "alice" || p.Domain != "b.example" {
		t.Fatalf("core was asked for %+v", p)
	}
	var res lnurl.CallbackResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Verify != "https://b.example:8443/lnurlp/alice/verify/ab" {
		t.Fatalf("verify URL: %q", res.Verify)
	}

	hash := strings.Repeat("ab", 32)
	if rec := td.as("a.example", "/lnurlp/alice/verify/"+hash); rec.Code != 200 {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body.String())
	}
	req = <-td.asked
	var v struct{ Identity, Domain string }
	_ = json.Unmarshal(req.Params, &v)
	if req.Type != "verify_invoice" || v.Identity != "alice" || v.Domain != "a.example" {
		t.Fatalf("core was asked to verify for %+v", v)
	}

	for _, path := range []string{"/lnurlp/alice/callback?amount=5000", "/lnurlp/alice/verify/" + hash} {
		for _, host := range []string{"box.local", "c.example"} {
			if rec := td.as(host, path); rec.Code != 404 {
				t.Errorf("host %q, %s: %d", host, path, rec.Code)
			}
			td.noCall(t, "host "+host+" "+path)
		}
	}
	if rec := td.as("a.example", "/lnurlp/bob/verify/"+hash); rec.Code != 200 {
		t.Fatalf("verification without an advertised identity: %d", rec.Code)
	}
	req = <-td.asked
	v.Identity, v.Domain = "", ""
	if err := json.Unmarshal(req.Params, &v); err != nil || req.Type != "verify_invoice" || v.Identity != "bob" || v.Domain != "a.example" {
		t.Fatalf("core was not asked to check the unadvertised address: %s %s", req.Type, req.Params)
	}
	// Core is asked about names, though, not about whatever fits in a URL.
	for _, name := range []string{strings.Repeat("a", 65), strings.Repeat("a", 9000), "al%20ice", "alice%40b.example", "al%2Fice", "%00"} {
		if rec := td.as("a.example", "/lnurlp/"+name+"/verify/"+hash); rec.Code != 404 {
			t.Errorf("verify for a name that cannot be one (%.20s): %d", name, rec.Code)
		}
		td.noCall(t, "a name that cannot be one")
	}
}

// Invoice requests are budgeted per address: a flood at one alice leaves
// the other alice alone.
func TestInvoiceBudgetIsPerAddress(t *testing.T) {
	td := newTwoDomains(t, 2)
	for i := 0; i < 2; i++ {
		if rec := td.as("a.example", "/lnurlp/alice/callback?amount=5000"); rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	if rec := td.as("a.example", "/lnurlp/alice/callback?amount=5000"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("alice@a.example was not limited: %d", rec.Code)
	}
	if rec := td.as("b.example", "/lnurlp/alice/callback?amount=5000"); rec.Code != 200 {
		t.Fatalf("alice@b.example paid for alice@a.example's traffic: %d", rec.Code)
	}
}

// Each domain has its own site folder; a request sees its own and nothing of
// the other's.
func TestEachDomainHasItsOwnSite(t *testing.T) {
	td := newTwoDomains(t, 1000)
	put := func(rel, body string) {
		t.Helper()
		p := filepath.Join(td.sites, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const defaultPage = "Lightning addresses are served from this domain."
	put("a.example/index.html", "site A")
	put("a.example/only-a.html", "only on A")
	put("c.example/index.html", "site C") // a folder left behind by a domain that is gone
	put("index.html", "the sites folder itself")
	put("secret.txt", "beside the sites")

	if rec := td.as("a.example", "/"); rec.Code != 200 || rec.Body.String() != "site A" {
		t.Errorf("a.example /: %d %q", rec.Code, rec.Body.String())
	}
	if rec := td.as("A.Example:443", "/only-a.html"); rec.Code != 200 || rec.Body.String() != "only on A" {
		t.Errorf("a.example /only-a.html: %d %q", rec.Code, rec.Body.String())
	}
	// b.example has no site: the default page, and none of a's files.
	if rec := td.as("b.example", "/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), defaultPage) {
		t.Errorf("b.example /: %d %q", rec.Code, rec.Body.String())
	}
	if rec := td.as("b.example", "/only-a.html"); rec.Code != 404 {
		t.Errorf("b.example served a.example's file: %d %q", rec.Code, rec.Body.String())
	}
	put("b.example/index.html", "site B")
	if rec := td.as("b.example", "/"); rec.Code != 200 || rec.Body.String() != "site B" {
		t.Errorf("b.example / after its upload: %d %q", rec.Code, rec.Body.String())
	}
	// No served domain, no site: not the folder of a domain that left, not
	// the sites folder itself, not a path out of it.
	for _, host := range []string{"c.example", "box.local", "", "..", "a.example/..", "."} {
		if rec := td.as(host, "/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), defaultPage) {
			t.Errorf("host %q /: %d %q", host, rec.Code, rec.Body.String())
		}
		if rec := td.as(host, "/secret.txt"); rec.Code != 404 {
			t.Errorf("host %q /secret.txt: %d %q", host, rec.Code, rec.Body.String())
		}
	}
	// The LNURL endpoints are served alongside a site, on its own domain.
	if rec := td.as("a.example", "/.well-known/lnurlp/alice"); rec.Code != 200 {
		t.Errorf("lnurlp beside a site: %d", rec.Code)
	}
}

// With one domain, edge answers whatever it is called, as before: the
// .local name and the onion address reach the same identities and site.
func TestOneDomainAnswersForAnyHost(t *testing.T) {
	s, _, _ := testServer(t) // pay.example only
	for _, host := range []string{"pay.example", "box.local", "abcdef.onion", "10.0.0.7:8080"} {
		r := httptest.NewRequest("GET", "/.well-known/lnurlp/alice", nil)
		r.Host = host
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		var res lnurl.PayResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		if rec.Code != 200 || res.Callback != "https://pay.example/lnurlp/alice/callback" {
			t.Errorf("host %q: %d %+v", host, rec.Code, res)
		}
	}
}
