package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/pw"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// The templates are parsed at construction but executed only per request, so
// this walks every page once against a core with no LND behind it.
func TestPagesRender(t *testing.T) {
	dir := t.TempDir()
	svc, err := core.New(core.Config{DataDir: filepath.Join(dir, "core"), CredentialsDir: filepath.Join(dir, "cred"), IdentitiesDir: filepath.Join(dir, "ids"),
		GuardSocket: filepath.Join(dir, "g.sock"), EdgeSocket: filepath.Join(dir, "e.sock"), LNDRestURL: "https://127.0.0.1:1", LNDCAFile: filepath.Join(dir, "missing.pem"),
		Domains: []string{"https://pay.example"}, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	hash, _ := pw.Hash("hunter2hunter2", []byte("0123456789abcdef"))
	srv, err := New(Options{Core: svc, NWC: nwc.New(svc, slog.Default()), PasswordHash: hash, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("GET %s: %d, want %d\n%s", path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	post := func(path string, form url.Values, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST %s: %d, want %d\n%s", path, rec.Code, want, rec.Body.String())
		}
		return rec
	}

	get("/login", nil, 200)
	get("/", nil, http.StatusSeeOther) // no session → redirect
	post("/login", url.Values{"password": {"wrong"}}, nil, 200)
	rec := post("/login", url.Values{"password": {"hunter2hunter2"}}, nil, http.StatusSeeOther)
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}
	// No page may depend on script: the content security policy allows none,
	// so an inline handler (the onsubmit="return confirm(...)" these forms
	// once carried) silently never runs and the form just submits.
	pages := map[string]string{}
	page := func(path string) string {
		t.Helper()
		body := get(path, session, 200).Body.String()
		pages[path] = body
		for _, bad := range []string{"<script", " onsubmit=", " onclick=", "javascript:"} {
			if strings.Contains(strings.ToLower(body), bad) {
				t.Errorf("%s contains %q, which the page's content security policy blocks", path, bad)
			}
		}
		return body
	}
	dash := page("/")
	if !strings.Contains(dash, "No identities yet") || !strings.Contains(dash, `href="/system"`) {
		t.Errorf("empty dashboard lacks its hint or the System link")
	}
	sys := page("/system")
	for _, want := range []string{"Public endpoints", "LND node", "Guard", "wss://pay.example/relay", `<a href="/">← Dashboard</a>`} {
		if !strings.Contains(sys, want) {
			t.Errorf("system page lacks %q", want)
		}
	}
	// No guard runs in this test, so the page above shows "not answering"
	// where the credentials go. That part is rendered here from a status as
	// the guard sends it: each credential names the LND root key it is
	// under, and says what deleting that key does.
	credentials := func(status string) string {
		t.Helper()
		var guard map[string]any
		if err := json.Unmarshal([]byte(status), &guard); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		srv.render(rr, "system.html", map[string]any{"OnSystem": true, "Sys": newSystemView(guard), "NodeErr": "not asked", "Config": svc.Config()})
		if rr.Code != 200 {
			t.Fatalf("system page with a guard status: %d %s", rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	const keys = `"receive_root_key_id":"5507420089548628854","receive_expires":"2031-01-02T03:04:05Z"`
	on := credentials(`{` + keys + `,"sending_enabled":true,"max_payments_in_flight":48,"pay_wait_seconds":90,"payments_in_flight":[{"payment_hash":"feedc0de","msat":11000,"at":"2031-01-02T03:04:05Z"}]}`)
	for _, want := range []string{"5507420089548628854", "replaced each time the service starts", "On.", "holds no credential that can pay", "feedc0de", "2031-01-02 03:04 UTC",
		"At most 48 payments in flight at once", "after 90 seconds", "may tell you to ask again"} {
		if !strings.Contains(on, want) {
			t.Errorf("system page, sending on, lacks %q", want)
		}
	}
	for _, not := range []string{"from before the update", "still watched"} {
		if strings.Contains(on, not) {
			t.Errorf("system page with one payment of the guard's own says %q", not)
		}
	}
	// A payment from before the update comes with a warning, and one the
	// operator released is listed apart from those that hold something.
	special := credentials(`{` + keys + `,"sending_enabled":true,"payments_in_flight":[{"payment_hash":"0ldc0de","msat":11000,"at":"2031-01-02T03:04:05Z","carried":true},
		{"payment_hash":"1etg0","msat":0,"at":"2031-01-02T03:04:05Z","released":true}]}`)
	for _, want := range []string{"0ldc0de", "(from before the update)", "while your node's record of it has not ended", "Released, and still watched", "1etg0", "If your node pays one after all"} {
		if !strings.Contains(special, want) {
			t.Errorf("system page with a carried and a released payment lacks %q", want)
		}
	}
	// A payment core holds as pending from before the guard's record
	// begins is listed with what to do about it, and named on the
	// dashboard; the outcome of the last release request is shown.
	stale := &store.Payment{PaymentHash: strings.Repeat("9a", 32), IdentityID: "none", AmountMsat: 20_000_000, FeeLimitMsat: 200_000, State: store.PaymentPending, CreatedAt: time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := svc.Store().PutPayment(stale); err != nil {
		t.Fatal(err)
	}
	var withRelease map[string]any
	_ = json.Unmarshal([]byte(`{`+keys+`,"sending_enabled":true,"last_release":{"payment_hash":"c0ffee","at":"2031-01-02T03:04:05Z","released":false,"result":"Your node has 1 HTLC(s) of this payment out."},
		"paid_after_release":{"payment_hash":"badc0ffee","at":"2031-01-03T03:04:05Z","released":true,"result":"Your node has paid a payment that was released: 5000 msat."},
		"payments_unresolved":[{"payment_hash":"10570ne","msat":7700000,"at":"2031-01-04T03:04:05Z"}]}`), &withRelease)
	view := newSystemView(withRelease)
	view.Awaiting = srv.awaiting(withRelease)
	awaitingPage := httptest.NewRecorder()
	srv.render(awaitingPage, "system.html", map[string]any{"OnSystem": true, "Sys": view, "NodeErr": "not asked", "Config": svc.Config()})
	for _, want := range []string{strings.Repeat("9a", 32), "<td>20200</td>", "2031-01-01 00:00 UTC", "older than the guard's record", "Release Payment action", "Last Release Payment request, 2031-01-02 03:04 UTC", "c0ffee", "1 HTLC(s) of this payment out",
		"2031-01-03 03:04 UTC", "badc0ffee", "has paid a payment that was released",
		"No record on your node", "10570ne", "<td>7700</td>", "2031-01-04 03:04 UTC", "the guard cannot tell which"} {
		if !strings.Contains(awaitingPage.Body.String(), want) {
			t.Errorf("system page with a payment awaiting the operator lacks %q", want)
		}
	}
	if got := srv.awaitingProblem(withRelease, nil); len(got) != 2 || !strings.Contains(got[0], "cannot account for 1 payment") || !strings.Contains(got[1], "1 pending payment is older") {
		t.Errorf("dashboard problems: %q", got)
	}
	// The guard is following it after all (an earlier version's payment it
	// took over): then it is in flight, not waiting for anyone.
	var following map[string]any
	_ = json.Unmarshal([]byte(`{"payments_in_flight":[{"payment_hash":"`+strings.Repeat("9a", 32)+`","msat":20200000,"at":"2031-01-01T00:00:00Z"}]}`), &following)
	if got := srv.awaiting(following); len(got) != 0 {
		t.Errorf("a payment the guard is following is listed as awaiting the operator: %+v", got)
	}
	// Or the guard lists it itself, as one it cannot account for: then it
	// is shown there and not a second time.
	var listed map[string]any
	_ = json.Unmarshal([]byte(`{"payments_unresolved":[{"payment_hash":"`+strings.Repeat("9a", 32)+`","msat":20200000,"at":"2031-01-01T00:00:00Z"}]}`), &listed)
	if got := srv.awaiting(listed); len(got) != 0 {
		t.Errorf("a payment the guard lists as unresolved is also listed as awaiting the operator: %+v", got)
	}
	stale.State = store.PaymentFailed
	if err := svc.Store().PutPayment(stale); err != nil {
		t.Fatal(err)
	}
	off := credentials(`{` + keys + `,"sending_enabled":false}`)
	for _, want := range []string{"5507420089548628854", "Off.", "holds no credential that can pay"} {
		if !strings.Contains(off, want) {
			t.Errorf("system page, sending off, lacks %q", want)
		}
	}
	if strings.Contains(off, "Payments in flight") || strings.Contains(on, "Spend credential") {
		t.Error("system page: a list of payments in flight with none in flight, or a spend credential that no longer exists")
	}
	if newIdentity := page("/identities/new"); !strings.Contains(newIdentity, `<a href="/">← Dashboard</a>`) {
		t.Errorf("the new-identity page has no way back")
	}
	rec = post("/identities", url.Values{"name": {"alice"}, "display_name": {"Alice"}, "min_sat": {"1"}, "max_sat": {"100000"}, "comment_allowed": {"100"}}, session, http.StatusSeeOther)
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/identities/") {
		t.Fatalf("create redirected to %q", loc)
	}
	idPage := page(loc)
	for _, want := range []string{`<a href="/">← Dashboard</a>`, `action="` + loc + `/delete"`, "Yes, delete this identity", `<details class="confirm danger"><summary>Delete identity</summary>`} {
		if !strings.Contains(idPage, want) {
			t.Errorf("identity page lacks %q", want)
		}
	}
	// What a settled invoice was credited is shown when it is not what the
	// invoice asked for, to the millisat, and an invoice credited less is
	// listed apart whatever its age: before 0.1.5:0 one could be settled
	// for 1 msat and reported paid in full, and an operator has to be able
	// to find those.
	aliceID := strings.TrimPrefix(loc, "/identities/")
	for i, inv := range []*store.Invoice{
		{PaymentHash: strings.Repeat("1a", 32), AmountMsat: 21_000_000, AmtPaidMsat: 1, State: store.InvoiceSettled},
		{PaymentHash: strings.Repeat("2b", 32), AmountMsat: 5_000, AmtPaidMsat: 6_000, State: store.InvoiceSettled},
		{PaymentHash: strings.Repeat("3c", 32), AmountMsat: 7_000, AmtPaidMsat: 7_000, State: store.InvoiceSettled},
		{PaymentHash: strings.Repeat("4d", 32), AmountMsat: 8_000, State: store.InvoiceSettled}, // settled before the amount was kept
		{PaymentHash: strings.Repeat("5e", 32), AmountMsat: 9_000, State: store.InvoiceOpen},
	} {
		inv.IdentityID, inv.Source, inv.CreatedAt = aliceID, "lnurl", time.Now().Add(time.Duration(i)*time.Second)
		if err := svc.Store().PutInvoice(inv); err != nil {
			t.Fatal(err)
		}
	}
	withInvoices := page(loc)
	for _, want := range []string{`21,000 sats <span class="mut">(received 0.001 sats)</span>`, `5 sats <span class="mut">(received 6 sats)</span>`,
		"Settled for less than the invoice asked", `<td>21,000 sats</td><td class="bad">0.001 sats</td>`} {
		if !strings.Contains(withInvoices, want) {
			t.Errorf("identity page with invoices lacks %q", want)
		}
	}
	if n := strings.Count(withInvoices, "(received "); n != 2 {
		t.Errorf("%d invoices show what they received; only the two that differ should", n)
	}
	if n := strings.Count(withInvoices, `class="bad">`); n != 1 {
		t.Errorf("%d invoices are listed as settled for less; one was", n)
	}
	if strings.Contains(idPage, "Settled for less") {
		t.Error("an identity with no such invoice is shown the warning")
	}
	// The result of creating it is shown once, with a way to put it away.
	if !strings.Contains(idPage, `<a class="mut" href="">Dismiss</a>`) && strings.Contains(idPage, `class="card flash`) {
		t.Errorf("a result is shown with nothing to dismiss it")
	}
	// The dashboard leads with the identities, one link each.
	dash = page("/")
	if i, j := strings.Index(dash, "<h2>Identities</h2>"), strings.Index(dash, "<h2>Liquidity</h2>"); i < 0 || j < 0 || i > j {
		t.Errorf("identities should come before liquidity on the dashboard (%d, %d)", i, j)
	}
	if n := strings.Count(dash, `href="`+loc+`"`); n != 1 {
		t.Errorf("the dashboard links to the identity %d times, want once", n)
	}
	for _, gone := range []string{"<h2>Node</h2>", "<h2>Guard</h2>", "Caveats", "manage</a>"} {
		if strings.Contains(dash, gone) {
			t.Errorf("the dashboard still carries %q, which belongs on the System page or nowhere", gone)
		}
	}
	post(loc+"/connections", url.Values{"label": {"phone"}, "m_get_info": {"on"}, "m_pay_invoice": {"on"}, "budget_sat": {"10000"}, "budget_period": {"weekly"}}, session, http.StatusSeeOther)
	body := page(loc)
	if !strings.Contains(body, `<a class="btn" href="">Done</a>`) {
		t.Errorf("the connection string is shown with no way to put it away")
	}
	if again := page(loc); strings.Contains(again, "nostr&#43;walletconnect://") {
		t.Errorf("the connection string was shown a second time")
	}
	if !strings.Contains(body, "nostr&#43;walletconnect://") || !strings.Contains(body, "pay_invoice") || !strings.Contains(body, `src="data:image/png;base64,`) {
		i := strings.Index(body, "<main>")
		t.Fatalf("connection page should show the URI once and the permission:\n%s", body[i:min(len(body), i+1500)])
	}
	// A cross-site POST is refused even with a session.
	req := httptest.NewRequest("POST", loc+"/delete", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(session)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST got %d", rr.Code)
	}
}
