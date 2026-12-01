package lnd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A wallet app supplies the invoice, and the invoice goes into a URL path.
// Nothing but a plain invoice may reach LND: a crafted string must not be
// able to address a different endpoint with this client's macaroon.
func TestInvoiceAndHashCannotSteerTheRequest(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{baseURL: srv.URL, http: srv.Client()}
	ctx := context.Background()

	for _, bad := range []string{
		"../getinfo",
		"lnbc1/../../v1/getinfo",
		"lnbc1xyz?x=/../v1/invoices/subscribe",
		"lnbc1xyz%2f..%2f..%2fv1%2fgetinfo",
		"lnbc1xyz#frag",
		"lnbc1 xyz",
		"https://example.com/lnbc1xyz",
		"",
	} {
		if _, err := c.DecodePayReq(ctx, bad); err == nil {
			t.Errorf("DecodePayReq accepted %q", bad)
		}
	}
	for _, bad := range []string{
		strings.Repeat("g", 64), // not hex
		"../../v1/getinfo" + strings.Repeat("0", 48),
		strings.Repeat("A", 64), // uppercase is not what we store
		"abcd",
	} {
		if _, err := c.LookupInvoice(ctx, bad); err == nil {
			t.Errorf("LookupInvoice accepted %q", bad)
		}
		if _, err := c.TrackPayment(ctx, bad); err == nil {
			t.Errorf("TrackPayment accepted %q", bad)
		}
	}
	mu.Lock()
	n := len(seen)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("crafted input reached LND: %v", seen)
	}

	// The honest forms still work and land where they should.
	if _, err := c.DecodePayReq(ctx, "LIGHTNING:LNBC1PVJLUEZ"+strings.Repeat("Q", 20)); err != nil {
		t.Fatalf("uppercase invoice with scheme: %v", err)
	}
	if _, err := c.LookupInvoice(ctx, strings.Repeat("ab", 32)); err != nil {
		t.Fatalf("hex hash: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "/v1/payreq/lnbc1pvjluez") || seen[1] != "/v1/invoice/"+strings.Repeat("ab", 32)+"?" {
		t.Fatalf("requests: %v", seen)
	}
}

// LND's REST gateway refuses a streaming call with the error wrapped in an
// envelope; the message must come out bare, as the guard wrote it.
func TestSendPaymentRefusalMessage(t *testing.T) {
	const msg = "guard: payment of 15000 msat (with fee limit) exceeds the per-payment cap of 10000 msat"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":2,"message":"` + msg + `","details":[]}}`))
	}))
	defer srv.Close()
	c := &Client{baseURL: srv.URL, http: srv.Client()}
	_, err := c.SendPaymentV2(context.Background(), SendPaymentRequest{})
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("err = %T %v, want *Error", err, err)
	}
	if e.Message != msg || e.Code != 2 {
		t.Fatalf("got code %d message %q", e.Code, e.Message)
	}
}

// A streaming endpoint wraps its error as {"error": {...}}. Every reader of
// a non-2xx answer has to look inside, not only SendPaymentV2: TrackPayment
// tells "the node never started this payment" from "the node could not be
// asked" by the code in there, and the first releases an identity's balance
// while the second must not.
func TestStreamErrorsAreUnwrapped(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name     string
		status   int
		body     string
		notFound bool
		message  string
	}{
		{"wrapped not found behind a 500", 500, `{"error":{"code":5,"message":"payment isn't initiated","details":[]}}`, true, ""},
		{"bare not found", 404, `{"code":5,"message":"payment isn't initiated"}`, true, ""},
		{"wrapped refusal", 500, `{"error":{"code":2,"message":"cannot get macaroon: root key with id 7 doesn't exist","details":[]}}`, false, "cannot get macaroon: root key with id 7 doesn't exist"},
		{"not JSON", 502, "bad gateway\n", false, "bad gateway"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		cli := &Client{baseURL: srv.URL, http: srv.Client()}
		_, err := cli.TrackPayment(context.Background(), hash)
		srv.Close()
		if c.notFound {
			if !errors.Is(err, ErrPaymentNotFound) {
				t.Errorf("%s: err = %v, want ErrPaymentNotFound", c.name, err)
			}
			continue
		}
		var e *Error
		if !errors.As(err, &e) || e.Message != c.message || e.Status != c.status {
			t.Errorf("%s: err = %v, want status %d message %q", c.name, err, c.status, c.message)
		}
	}
}

// LND does not give a refused macaroon a status of its own: over REST every
// one of them is HTTP 500 with gRPC code 2, and only the text says what
// happened. These are the messages LND 0.21 produces, and a few that must
// not be mistaken for them.
func TestIsPermissionDenied(t *testing.T) {
	for msg, want := range map[string]bool{
		// As a node on LND 0.21 words it, over REST and over gRPC alike.
		"cannot retrieve macaroon: cannot get macaroon: root key with id 5507420089548628854 doesn't exist": true,
		"cannot get macaroon: root key with id 5507420089548628854 doesn't exist":                           true,
		// A node that is restarting says these, with the same HTTP 500 and
		// code 2. They are not refusals: the credential is fine.
		"wallet locked, unlock it to enable full RPC access":                                                 false,
		"the RPC server is in the process of starting up, but not yet ready to accept calls":                 false,
		"verification failed: signature mismatch after caveat verification":                                  true,
		`verification failed: caveat "time-before 2026-01-01T00:00:00Z" not satisfied: macaroon has expired`: true,
		"permission denied":          true,
		"expected 1 macaroon, got 0": true,
		"cannot accept macaroon with custom caveat 'lightning-identity-guard', no middleware registered to handle it": true,
		"guard: sending is disabled":            false,
		"invoice expired":                       false,
		"payment isn't initiated":               false,
		"the wallet's verification failed once": false,
		"":                                      false,
	} {
		if got := IsPermissionDenied(&Error{Status: 500, Code: 2, Message: msg}); got != want {
			t.Errorf("%q: %v, want %v", msg, got, want)
		}
	}
	for _, e := range []*Error{{Status: 401}, {Status: 403}, {Status: 500, Code: 7}, {Status: 500, Code: 16}} {
		if !IsPermissionDenied(e) {
			t.Errorf("%+v not recognized", e)
		}
	}
	if IsPermissionDenied(errors.New("permission denied")) {
		t.Error("an error that did not come from LND was taken for a refusal")
	}
}

// A credential is baked under the root key it is told to use, and that key
// can be deleted by its id. The id is sent as a string: it is a uint64, and
// the ones this service uses are far past what a double holds exactly.
func TestBakeAndDeleteUnderARootKey(t *testing.T) {
	const id = uint64(5507420089548628854)
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()
		if r.Method == http.MethodDelete {
			_, _ = w.Write([]byte(`{"deleted":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"macaroon":"00"}`))
	}))
	defer srv.Close()
	c := &Client{baseURL: srv.URL, http: srv.Client()}
	if _, err := c.BakeMacaroon(context.Background(), id, URIPermissions("/lnrpc.Lightning/GetInfo")); err != nil {
		t.Fatal(err)
	}
	deleted, err := c.DeleteMacaroonID(context.Background(), id)
	if err != nil || !deleted {
		t.Fatalf("delete: %v %v", deleted, err)
	}
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "POST /v1/macaroon ") || !strings.Contains(seen[0], `"root_key_id":"5507420089548628854"`) {
		t.Fatalf("bake request: %q", seen)
	}
	if seen[1] != "DELETE /v1/macaroon/5507420089548628854 " {
		t.Fatalf("delete request: %q", seen[1])
	}
}

// Core shares one client between every request and reloads the macaroon
// before each use, so the credential is replaced while other requests are
// sending it. Each request must send one credential whole, old or new.
// Run with -race: the detector is what catches a credential written in
// place.
func TestMacaroonReloadWhileRequestsAreInFlight(t *testing.T) {
	old, renewed := strings.Repeat("ab", 40), strings.Repeat("cd", 48)
	var mu sync.Mutex
	var bad []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mac := r.Header.Get("Grpc-Metadata-macaroon"); mac != old && mac != renewed {
			mu.Lock()
			bad = append(bad, mac)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{baseURL: srv.URL, http: srv.Client()}
	c.SetMacaroonHex(old)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_, _ = c.GetInfo(ctx)
			}
		}()
	}
	for i := 0; i < 200; i++ {
		if i%2 == 0 {
			c.SetMacaroonHex(renewed)
		} else {
			c.SetMacaroonHex(old)
		}
	}
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("%d request(s) sent a credential that was neither: %q", len(bad), bad[0])
	}
}
