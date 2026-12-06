package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// signIn posts the sign-in form as the OS proxy would pass it on: from the
// given client address, over TLS or not.
func signIn(srv *Server, password, clientIP string, tls bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"password": {password}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	if tls {
		req.Header.Set("X-Forwarded-Proto", "https")
	} else {
		req.Header.Set("X-Forwarded-Proto", "http")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func sessionOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	return nil
}

// A session started over TLS is kept to TLS by the browser; one started
// without it (an onion address, plain http on the LAN) must still work, so
// there the attribute is left off.
func TestSessionCookieIsSecureOverTLS(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()

	c := sessionOf(signIn(a.srv, "hunter2hunter2", "192.0.2.10", true))
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie over TLS: %+v", c)
	}
	plain := sessionOf(signIn(a.srv, "hunter2hunter2", "192.0.2.11", false))
	if plain == nil || plain.Secure || !plain.HttpOnly {
		t.Fatalf("session cookie without TLS: %+v", plain)
	}

	// Signing out clears the cookie with the attributes it was set with.
	req := httptest.NewRequest("POST", "/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	a.srv.ServeHTTP(rec, req)
	gone := sessionOf(rec)
	if gone == nil || gone.MaxAge >= 0 || !gone.Secure {
		t.Fatalf("cookie after signing out: %+v", gone)
	}
	// And the session it named is over.
	req = httptest.NewRequest("GET", "/", nil)
	req.AddCookie(c)
	rec = httptest.NewRecorder()
	a.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("a signed-out session still opens the dashboard: %d", rec.Code)
	}
}

func TestSignInRecoversWhenHashCapacityReturns(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	for range cap(a.srv.hashSlots) {
		a.srv.hashSlots <- struct{}{}
	}
	if rec := signIn(a.srv, "hunter2hunter2", "192.0.2.10", true); rec.Code != http.StatusServiceUnavailable || sessionOf(rec) != nil {
		t.Fatalf("sign-in with no hash capacity: HTTP %d", rec.Code)
	}
	<-a.srv.hashSlots
	if c := sessionOf(signIn(a.srv, "hunter2hunter2", "192.0.2.10", true)); c == nil {
		t.Fatal("sign-in was still unavailable after a hash slot freed up")
	}
}

// Wrong guesses are limited for the address they come from, and for no one
// else: someone guessing must not be able to keep the operator out.
func TestSignInIsLimitedPerAddressOnly(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()

	// More wrong guesses than one address is allowed, each from another.
	var wg sync.WaitGroup
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			signIn(a.srv, "wrong", "198.51.100."+string(rune('0'+i/10))+string(rune('0'+i%10)), true)
		}(i)
	}
	wg.Wait()
	if c := sessionOf(signIn(a.srv, "hunter2hunter2", "192.0.2.10", true)); c == nil {
		t.Fatal("guesses from other addresses kept the operator from signing in")
	}

	// The same number from one address: that address is told to wait, and
	// the right password does not get it in until it has.
	limited := make(chan bool, 15)
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limited <- strings.Contains(signIn(a.srv, "wrong", "203.0.113.7", true).Body.String(), "Too many attempts")
		}()
	}
	wg.Wait()
	close(limited)
	n := 0
	for l := range limited {
		if l {
			n++
		}
	}
	if n == 0 {
		t.Fatal("15 wrong guesses in a row from one address were all taken")
	}
	if c := sessionOf(signIn(a.srv, "hunter2hunter2", "203.0.113.7", true)); c != nil {
		t.Fatal("an address that is being limited signed in")
	}
	// The operator, elsewhere, is still unaffected.
	if c := sessionOf(signIn(a.srv, "hunter2hunter2", "192.0.2.10", true)); c == nil {
		t.Fatal("one address being limited kept another from signing in")
	}
}
