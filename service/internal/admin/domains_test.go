package admin

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/pw"
)

// adminOn is the Admin UI over a core that serves the given domains, logged
// in. The same dir is the same database.
type adminOn struct {
	t       *testing.T
	svc     *core.Service
	srv     *Server
	session *http.Cookie
}

func newAdminOn(t *testing.T, dir string, domains ...string) *adminOn {
	t.Helper()
	var urls []string
	for _, d := range domains {
		urls = append(urls, "https://"+d)
	}
	svc, err := core.New(core.Config{DataDir: filepath.Join(dir, "core"), CredentialsDir: filepath.Join(dir, "cred"), IdentitiesDir: filepath.Join(dir, "ids"),
		GuardSocket: filepath.Join(dir, "g.sock"), EdgeSocket: filepath.Join(dir, "e.sock"), LNDRestURL: "https://127.0.0.1:1", LNDCAFile: filepath.Join(dir, "missing.pem"),
		Domains: urls, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := pw.Hash("hunter2hunter2", []byte("0123456789abcdef"))
	srv, err := New(Options{Core: svc, NWC: nwc.New(svc, slog.Default()), PasswordHash: hash, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	a := &adminOn{t: t, svc: svc, srv: srv}
	rec := a.post("/login", url.Values{"password": {"hunter2hunter2"}})
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			a.session = c
		}
	}
	if a.session == nil {
		t.Fatal("no session cookie")
	}
	return a
}

func (a *adminOn) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if a.session != nil {
		req.AddCookie(a.session)
	}
	rec := httptest.NewRecorder()
	a.srv.ServeHTTP(rec, req)
	return rec
}

func (a *adminOn) post(path string, form url.Values) *httptest.ResponseRecorder {
	return a.do("POST", path, form)
}

func (a *adminOn) page(path string) string {
	a.t.Helper()
	rec := a.do("GET", path, nil)
	if rec.Code != 200 {
		a.t.Fatalf("GET %s: %d", path, rec.Code)
	}
	return rec.Body.String()
}

// create posts the new-identity form and returns the identity's page path,
// or "" with the form's answer when it was refused.
func (a *adminOn) create(name, domain string) (loc, refused string) {
	a.t.Helper()
	form := url.Values{"name": {name}, "min_sat": {"1"}, "max_sat": {"100000"}, "comment_allowed": {"0"}}
	if domain != "" {
		form.Set("domain", domain)
	}
	rec := a.post("/identities", form)
	if rec.Code == http.StatusSeeOther {
		return rec.Header().Get("Location"), ""
	}
	return "", rec.Body.String()
}

func TestDomainsInTheAdminUI(t *testing.T) {
	dir := t.TempDir()
	a := newAdminOn(t, dir, "b.example", "a.example")

	// With several domains the form offers each and starts on none: the
	// operator has to say which, and the browser will not submit without.
	form := a.page("/identities/new")
	sel := form[strings.Index(form, "<select id=\"domain\""):]
	sel = sel[:strings.Index(sel, "</select>")]
	for _, want := range []string{`name="domain" required>`, `<option value="" selected disabled>`, `<option value="a.example">a.example</option>`, `<option value="b.example">b.example</option>`} {
		if !strings.Contains(sel, want) {
			t.Fatalf("the new-identity form's domain select lacks %q:\n%s", want, sel)
		}
	}
	if strings.Count(sel, " selected") != 1 || strings.Contains(form, "primary") {
		t.Fatalf("the form prefers a domain:\n%s", sel)
	}
	// And a request that names none creates nothing, whatever the browser
	// did; the form comes back saying why, still without a preference.
	if _, refused := a.create("alice", ""); !strings.Contains(refused, "choose the domain this identity is on") || !strings.Contains(refused, `<option value="" selected disabled>`) {
		t.Fatalf("an identity without a domain was not refused with a reason")
	}
	if ids, _ := a.svc.Store().ListIdentities(); len(ids) != 0 {
		t.Fatalf("a refused identity exists: %s", ids[0].Address())
	}

	zedA, _ := a.create("zed", "a.example")
	aliceB, _ := a.create("alice", "b.example")
	aliceA, _ := a.create("alice", "a.example")
	bobB, _ := a.create("bob", "b.example")
	for _, loc := range []string{zedA, aliceB, aliceA, bobB} {
		if loc == "" {
			t.Fatal("an identity was not created")
		}
	}
	if aliceA == aliceB {
		t.Fatal("alice on two domains is one identity")
	}
	// The same address twice, and a domain that is not the service's, are
	// refused where the operator can see why.
	if _, refused := a.create("alice", "a.example"); !strings.Contains(refused, "already in use on this domain") {
		t.Errorf("a second alice@a.example was not refused with a reason")
	}
	if _, refused := a.create("dave", "c.example"); !strings.Contains(refused, "c.example is not a domain of this service") {
		t.Errorf("an identity on c.example was not refused with a reason")
	}

	// The list: one address per identity, grouped by domain, then by name.
	dash := a.page("/")
	var at []int
	for _, addr := range []string{"alice@a.example", "zed@a.example", "alice@b.example", "bob@b.example"} {
		i := strings.Index(dash, ">"+addr+"</a>")
		if i < 0 {
			t.Fatalf("the dashboard does not list %s", addr)
		}
		at = append(at, i)
	}
	for i := 1; i < len(at); i++ {
		if at[i] < at[i-1] {
			t.Fatalf("the identities are not grouped by domain, then name (positions %v)", at)
		}
	}
	if strings.Contains(dash, "<th>Name</th>") {
		t.Error("the list still has a separate name column")
	}
	stranger := &adminOn{t: t, srv: a.srv}
	login := stranger.page("/login")
	for _, d := range []string{"a.example", "b.example", "2 domains"} {
		if strings.Contains(login, d) {
			t.Errorf("the login page shows %q", d)
		}
	}
	sys := a.page("/system")
	for _, want := range []string{"wss://a.example/relay", "wss://b.example/relay", "name@a.example", "name@b.example"} {
		if !strings.Contains(sys, want) {
			t.Errorf("the System page lacks %q", want)
		}
	}
	if strings.Contains(sys, "primary") || strings.Contains(dash, "rimary") {
		t.Error("a page still speaks of a primary domain")
	}

	// An identity's page and its connection strings name its own domain.
	idPage := a.page(aliceA)
	for _, want := range []string{"<h1>alice@a.example</h1>", "https://a.example/.well-known/lnurlp/alice", `<option value="a.example" selected>`} {
		if !strings.Contains(idPage, want) {
			t.Errorf("alice@a.example's page lacks %q", want)
		}
	}
	a.post(aliceA+"/connections", url.Values{"label": {"phone"}, "m_get_info": {"on"}})
	uri := a.page(aliceA)
	if !strings.Contains(uri, "relay=wss%3A%2F%2Fa.example%2Frelay") || !strings.Contains(uri, "lud16=alice%40a.example") {
		i := strings.Index(uri, "nostr&#43;walletconnect")
		t.Fatalf("alice@a.example's connection string names another domain:\n%s", uri[max(i, 0):min(len(uri), max(i, 0)+400)])
	}

	// Moving: refused onto a taken address or an unknown domain, and the
	// refusal is said (a save that did nothing must not read "Saved").
	update := func(loc, name, domain string) string {
		t.Helper()
		a.post(loc+"/update", url.Values{"name": {name}, "domain": {domain}, "min_sat": {"1"}, "max_sat": {"100000"}, "comment_allowed": {"0"}})
		return a.page(loc)
	}
	if got := update(aliceA, "alice", "b.example"); !strings.Contains(got, "Not saved") || !strings.Contains(got, "<h1>alice@a.example</h1>") {
		t.Error("a move onto alice@b.example was not refused out loud")
	}
	if got := update(zedA, "zed", "c.example"); !strings.Contains(got, "Not saved") || !strings.Contains(got, "<h1>zed@a.example</h1>") {
		t.Error("a move to c.example was not refused out loud")
	}
	if got := update(zedA, "zed", "b.example"); !strings.Contains(got, "Moved to zed@b.example") || !strings.Contains(got, "<h1>zed@b.example</h1>") {
		t.Error("a move to a free address did not happen, or was not said")
	}
	if got := update(zedA, "zed", "b.example"); !strings.Contains(got, "<h2>Saved</h2>") {
		t.Error("a save that moves nothing is not just saved")
	}
	a.svc.Close()

	// a.example leaves the service. Its identities stay on it, and the
	// operator is told that they resolve nowhere.
	a = newAdminOn(t, dir, "b.example")
	defer a.svc.Close()
	dash = a.page("/")
	if !strings.Contains(dash, "1 identity is on a.example, which is not a domain of this service") {
		t.Error("the dashboard does not say that a.example's identity is stranded")
	}
	if strings.Count(dash, "(domain not served)") != 1 {
		t.Errorf("stranded identities marked in the list: %d, want 1", strings.Count(dash, "(domain not served)"))
	}
	idPage = a.page(aliceA)
	if !strings.Contains(idPage, "a.example is not a domain of this service, so this address does not resolve") {
		t.Error("the stranded identity's page does not say so")
	}
	// It can still be moved off: its own domain is in the select, with the
	// served one beside it.
	if !strings.Contains(idPage, `<option value="a.example" selected>`) || !strings.Contains(idPage, `<option value="b.example">`) {
		t.Error("the stranded identity's form does not offer its own domain and the served one")
	}
	// No connection string that names a relay nobody can reach.
	a.post(aliceA+"/connections", url.Values{"label": {"tablet"}, "m_get_info": {"on"}})
	if got := a.page(aliceA); !strings.Contains(got, "No relay to connect through") || strings.Contains(got, "nostr&#43;walletconnect://") {
		t.Error("a connection string was issued for a domain that is not served")
	}
	// alice@b.example exists, so alice@a.example cannot simply move over;
	// zed's old name on a.example is free to no one any more.
	if got := update(aliceA, "alice", "b.example"); !strings.Contains(got, "Not saved") {
		t.Error("the stranded alice moved onto alice@b.example")
	}
}

// With one domain there is nothing to choose, so the form does not ask, and
// with none it says what is missing.
func TestOneDomainOrNoneInTheAdminUI(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	stranger := &adminOn{t: t, srv: a.srv}
	if strings.Contains(stranger.page("/login"), "pay.example") {
		t.Error("the login page shows the public domain")
	}
	form := a.page("/identities/new")
	if !strings.Contains(form, `<option value="pay.example" selected>pay.example</option>`) || strings.Contains(form, `<option value="" selected disabled>`) {
		t.Errorf("one domain: the form does not start on it")
	}
	loc, refused := a.create("alice", "") // as a client that sends no domain at all
	if loc == "" {
		t.Fatalf("one domain, none named: refused: %s", refused[strings.Index(refused, "<main>"):])
	}
	if !strings.Contains(a.page(loc), "<h1>alice@pay.example</h1>") {
		t.Error("the identity is not on the one domain")
	}
	if dash := a.page("/"); strings.Contains(dash, "no public domain yet") {
		t.Error("a service with a domain is told it has none")
	}

	none := newAdminOn(t, t.TempDir())
	defer none.svc.Close()
	if dash := none.page("/"); !strings.Contains(dash, "This service has no public domain yet") {
		t.Error("the dashboard does not say that there is no domain")
	}
	if form := none.page("/identities/new"); !strings.Contains(form, "This service has no public domain yet") || strings.Contains(form, "<select id=\"domain\"") {
		t.Error("the form of a service without a domain")
	}
	if _, refused := none.create("alice", ""); !strings.Contains(refused, "no public domain yet") {
		t.Error("an identity on no domain was not refused with a reason")
	}
	if sys := none.page("/system"); !strings.Contains(sys, "This service has no public domain yet") {
		t.Error("the System page does not say that there is no domain")
	}
}

// The two amounts on the identity form are refused outside the limits, on
// a new identity and on an edit, and nothing is stored when they are.
func TestIdentityFormRefusesAmountsOutsideTheLimits(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	form := a.page("/identities/new")
	for _, want := range []string{"Minimum payment accepted (sats)", "Maximum payment accepted (sats)", `name="max_sat" value="1000000" min="1" max="10000000"`} {
		if !strings.Contains(form, want) {
			t.Errorf("the form lacks %q", want)
		}
	}
	try := func(min, max string) *httptest.ResponseRecorder {
		return a.post("/identities", url.Values{"name": {"alice"}, "domain": {"pay.example"}, "min_sat": {min}, "max_sat": {max}, "comment_allowed": {"0"}})
	}
	for _, c := range []struct{ min, max, want string }{
		{"0", "1000", "the minimum payment accepted (sats) must be a whole number from 1 to 10,000,000"},
		{"-5", "1000", "the minimum payment accepted (sats)"},
		{"1", "10000001", "the maximum payment accepted (sats) must be a whole number from 1 to 10,000,000"},
		{"1", "9223372036854775807", "the maximum payment accepted (sats)"},
		{"500", "100", "below the minimum"},
		{"", "1000", "the minimum payment accepted (sats)"},
		{"1", "1.5", "the maximum payment accepted (sats)"},
		{"1", "lots", "the maximum payment accepted (sats)"},
	} {
		rec := try(c.min, c.max)
		if rec.Code == http.StatusSeeOther || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("min %q max %q: status %d, want the form back saying %q", c.min, c.max, rec.Code, c.want)
		}
	}
	if ids, _ := a.svc.Store().ListIdentities(); len(ids) != 0 {
		t.Fatalf("a refused identity was stored: %d", len(ids))
	}
	// The limits themselves are accepted.
	rec := try("1", "10000000")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("1..10,000,000 sats refused: %d %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	id, _ := a.svc.Store().GetIdentity(strings.TrimPrefix(loc, "/identities/"))
	if id == nil || id.MinSendableMsat != 1000 || id.MaxSendableMsat != 10_000_000_000 {
		t.Fatalf("stored range: %+v", id)
	}

	// An edit past the ceiling is refused, says why, and changes nothing.
	a.post(loc+"/update", url.Values{"name": {"alice"}, "domain": {"pay.example"}, "display_name": {"changed"}, "min_sat": {"1"}, "max_sat": {"20000000"}, "comment_allowed": {"0"}})
	if page := a.page(loc); !strings.Contains(page, "Not saved") || !strings.Contains(page, "from 1 to 10,000,000") {
		t.Error("the refused edit is not reported")
	}
	if got, _ := a.svc.Store().GetIdentity(id.ID); got.MaxSendableMsat != 10_000_000_000 || got.DisplayName == "changed" {
		t.Fatalf("the refused edit was stored: %+v", got)
	}

	// A range an earlier build stored past the ceiling: the form shows it,
	// and saving the form with it still there is refused, so an edit is
	// when it gets corrected.
	id.MaxSendableMsat = 21_000_000_000
	if err := a.svc.Store().PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	a.post(loc+"/update", url.Values{"name": {"alice"}, "domain": {"pay.example"}, "display_name": {"changed"}, "min_sat": {"1"}, "max_sat": {"21000000"}, "comment_allowed": {"0"}})
	if page := a.page(loc); !strings.Contains(page, "from 1 to 10,000,000") {
		t.Error("saving an old range past the ceiling is not refused")
	}
	if got, _ := a.svc.Store().GetIdentity(id.ID); got.DisplayName == "changed" {
		t.Fatal("the form was saved with a range past the ceiling")
	}

	// An old range with both ends inside the limits but the wrong way
	// round. Core does not look at a range that has not changed, so the
	// form is what refuses it.
	id.MinSendableMsat, id.MaxSendableMsat = 5_000_000, 100_000
	if err := a.svc.Store().PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	a.post(loc+"/update", url.Values{"name": {"alice"}, "domain": {"pay.example"}, "display_name": {"changed"}, "min_sat": {"5000"}, "max_sat": {"100"}, "comment_allowed": {"0"}})
	if page := a.page(loc); !strings.Contains(page, "below the minimum") {
		t.Error("saving an old inverted range is not refused")
	}
	if got, _ := a.svc.Store().GetIdentity(id.ID); got.DisplayName == "changed" {
		t.Fatal("the form was saved with an inverted range")
	}
}
