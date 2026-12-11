package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mac "gopkg.in/macaroon.v2"
)

// fakeLND is enough of LND's REST API for the three processes to run end to
// end: state, getinfo, bake, invoices, lookup, a subscribe stream and the
// channel balance. It records the macaroons it saw so tests can assert what
// the guard baked and what core used.
type fakeLND struct {
	srv     *httptest.Server
	caFile  string
	rootKey []byte // root key 0, the one LND's own macaroons are under
	leaf    tls.Certificate
	grpc    *fakeGRPC

	// The other root keys, by id in decimal, as LND keeps them: made the
	// first time a macaroon is baked under an id, gone when it is deleted.
	// keyLog is every bake and delete in the order they happened
	// ("bake <id>", "delete <id>").
	rootKeys map[string][]byte
	keyLog   []string

	mu       sync.Mutex
	invoices map[string]*fakeInvoiceRow
	addIdx   int64
	settled  chan *fakeInvoiceRow
	seenMacs []string

	// What /v1/channels answers, and how often it was asked.
	channels     []map[string]any
	channelsErr  bool
	channelCalls int

	// How often each invoice was looked up, and how often the invoice
	// stream was opened.
	lookups    map[string]int
	subscribes int

	// deleteErr makes every root key deletion fail, and delete nothing.
	deleteErr bool
	// adminRevoked: LND has regenerated its root keys, as its Revoke
	// Macaroons action makes it do, and the admin macaroon the guard read
	// at start no longer verifies.
	adminRevoked bool
	// afterDecode runs when an invoice has been decoded, before the answer
	// is sent: the moment between core reading an invoice and paying it.
	afterDecode func()
}

type fakeInvoiceRow struct {
	Hash      []byte
	Preimage  []byte
	ValueMsat int64
	DescHash  []byte
	Memo      string
	AddIndex  int64
	Settled   bool
	Canceled  bool
	SettleIdx int64
	Created   int64
	SettledAt int64 // unix seconds; 0 means "now" when asked
	PaidMsat  int64 // what the payer sent; 0 means exactly ValueMsat
}

// bolt11 renders the fake's decodable invoice form for this row.
func (i *fakeInvoiceRow) bolt11() string {
	return fmt.Sprintf("lnfakex%dx%s", i.ValueMsat, hex.EncodeToString(i.Hash))
}

func newFakeLND(t *testing.T, dir string) *fakeLND {
	t.Helper()
	f := &fakeLND{invoices: map[string]*fakeInvoiceRow{}, settled: make(chan *fakeInvoiceRow, 16), rootKey: []byte("fake-root-key"), rootKeys: map[string][]byte{}}
	// CA + leaf for 127.0.0.1
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "lnd"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTpl, caCert, &leafKey.PublicKey, caKey)
	f.caFile = filepath.Join(dir, "ca.pem")
	_ = os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"state": "SERVER_ACTIVE"})
	})
	mux.HandleFunc("/v1/getinfo", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		writeJSON(w, map[string]any{"identity_pubkey": strings.Repeat("ab", 33), "alias": "fake", "color": "#ff9900", "block_height": 900000, "block_hash": "00", "synced_to_chain": true, "chains": []map[string]string{{"chain": "bitcoin", "network": "mainnet"}}})
	})
	// Channels are readable with the admin macaroon only, as on a real node
	// where the baked credentials carry no channel permission.
	mux.HandleFunc("/v1/channels", func(w http.ResponseWriter, r *http.Request) {
		m, ok := f.authMac(w, r)
		if !ok {
			return
		}
		if string(m.Id()) != "admin" {
			refuse(w, r, "permission denied")
			return
		}
		f.mu.Lock()
		f.channelCalls++
		chs, bad := f.channels, f.channelsErr
		f.mu.Unlock()
		if bad {
			http.Error(w, `{"code":2,"message":"channel db unavailable"}`, 500)
			return
		}
		// Like LND, name the peers only when the caller asked.
		out := []map[string]any{}
		for _, c := range chs {
			row := map[string]any{}
			for k, v := range c {
				if k == "peer_alias" && r.URL.Query().Get("peer_alias_lookup") != "true" {
					continue
				}
				row[k] = v
			}
			out = append(out, row)
		}
		writeJSON(w, map[string]any{"channels": out})
	})
	mux.HandleFunc("/v1/macaroon", func(w http.ResponseWriter, r *http.Request) {
		if !f.adminOnly(w, r) {
			return
		}
		var body struct {
			Permissions []struct{ Entity, Action string } `json:"permissions"`
			RootKeyID   json.RawMessage                   `json:"root_key_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Permissions) == 0 || body.Permissions[0].Entity != "uri" {
			http.Error(w, `{"code":3,"message":"bad permissions"}`, 400)
			return
		}
		// A uint64: proto3 JSON takes it as a string or as a number.
		id := strings.Trim(string(body.RootKeyID), `"`)
		if id == "" {
			id = "0"
		}
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			http.Error(w, `{"code":3,"message":"bad root_key_id"}`, 400)
			return
		}
		raw, _ := f.bake(id).MarshalBinary()
		writeJSON(w, map[string]string{"macaroon": hex.EncodeToString(raw)})
	})
	// DELETE /v1/macaroon/{root_key_id}, as LND answers it: the default
	// key cannot be deleted, a key that does not exist is not an error.
	mux.HandleFunc("/v1/macaroon/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, `{"code":12,"message":"Method Not Allowed"}`, 405)
			return
		}
		if !f.adminOnly(w, r) {
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/macaroon/")
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			http.Error(w, `{"code":3,"message":"bad root_key_id"}`, 400)
			return
		}
		if id == "0" {
			http.Error(w, `{"code":2,"message":"the specified ID cannot be deleted"}`, 500)
			return
		}
		f.mu.Lock()
		if f.deleteErr {
			f.mu.Unlock()
			http.Error(w, `{"code":2,"message":"macaroon store unavailable"}`, 500)
			return
		}
		_, existed := f.rootKeys[id]
		delete(f.rootKeys, id)
		f.keyLog = append(f.keyLog, "delete "+id)
		f.mu.Unlock()
		writeJSON(w, map[string]bool{"deleted": existed})
	})
	mux.HandleFunc("/v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		var body struct {
			ValueMsat       string `json:"value_msat"`
			DescriptionHash string `json:"description_hash"`
			Memo            string `json:"memo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		pre := make([]byte, 32)
		_, _ = rand.Read(pre)
		h := sha256.Sum256(pre)
		dh, _ := base64.StdEncoding.DecodeString(body.DescriptionHash)
		var v int64
		fmt.Sscan(body.ValueMsat, &v)
		f.mu.Lock()
		f.addIdx++
		inv := &fakeInvoiceRow{Hash: h[:], Preimage: pre, ValueMsat: v, DescHash: dh, Memo: body.Memo, AddIndex: f.addIdx, Created: time.Now().Unix()}
		f.invoices[hex.EncodeToString(h[:])] = inv
		f.mu.Unlock()
		writeJSON(w, map[string]any{"r_hash": base64.StdEncoding.EncodeToString(h[:]), "payment_request": inv.bolt11(), "add_index": fmt.Sprint(inv.AddIndex)})
	})
	mux.HandleFunc("/v1/invoice/", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		hash := strings.TrimPrefix(r.URL.Path, "/v1/invoice/")
		f.mu.Lock()
		inv := f.invoices[hash]
		if f.lookups == nil {
			f.lookups = map[string]int{}
		}
		f.lookups[hash]++
		f.mu.Unlock()
		if inv == nil {
			http.Error(w, `{"code":5,"message":"unable to locate invoice"}`, 404)
			return
		}
		writeJSON(w, f.row(inv))
	})
	mux.HandleFunc("/v2/invoices/cancel", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		var body struct {
			PaymentHash string `json:"payment_hash"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := base64.StdEncoding.DecodeString(body.PaymentHash)
		f.mu.Lock()
		defer f.mu.Unlock()
		inv := f.invoices[hex.EncodeToString(raw)]
		switch {
		case inv == nil:
			http.Error(w, `{"code":5,"message":"unable to locate invoice"}`, 404)
		case inv.Settled:
			http.Error(w, `{"code":9,"message":"invoice already settled"}`, 400)
		default:
			inv.Canceled = true
			writeJSON(w, map[string]any{})
		}
	})
	mux.HandleFunc("/v1/payreq/", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		pr, err := decodeFakeInvoice(strings.TrimPrefix(r.URL.Path, "/v1/payreq/"))
		if err != nil {
			http.Error(w, `{"code":3,"message":"`+err.Error()+`"}`, 400)
			return
		}
		f.mu.Lock()
		hook := f.afterDecode
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		writeJSON(w, map[string]any{"destination": strings.Repeat("cd", 33), "payment_hash": pr.hash, "num_msat": fmt.Sprint(pr.msat), "timestamp": fmt.Sprint(time.Now().Unix()), "expiry": "3600", "description": "fake"})
	})
	mux.HandleFunc("/v2/router/send", func(w http.ResponseWriter, r *http.Request) {
		if f.grpc == nil {
			refuse(w, r, "cannot accept macaroon with custom caveat, no middleware registered to handle it")
			return
		}
		f.grpc.sendPaymentREST(w, r)
	})
	mux.HandleFunc("/v2/router/track/", func(w http.ResponseWriter, r *http.Request) {
		if f.grpc == nil {
			refuse(w, r, "cannot accept macaroon with custom caveat, no middleware registered to handle it")
			return
		}
		f.grpc.trackPaymentREST(w, r)
	})
	mux.HandleFunc("/v1/invoices/subscribe", func(w http.ResponseWriter, r *http.Request) {
		if !f.auth(w, r) {
			return
		}
		fl, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fl.Flush()
		f.mu.Lock()
		f.subscribes++
		f.mu.Unlock()
		for {
			select {
			case <-r.Context().Done():
				return
			case inv := <-f.settled:
				b, _ := json.Marshal(map[string]any{"result": f.row(inv)})
				_, _ = w.Write(append(b, '\n'))
				fl.Flush()
			}
		}
	})
	f.leaf = tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}
	f.srv = httptest.NewUnstartedServer(mux)
	f.srv.TLS = &tls.Config{Certificates: []tls.Certificate{f.leaf}}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// bake makes a macaroon under the root key with this id, creating the key if
// this is the first use of the id, as LND does. The macaroon's own id says
// which key it is under ("baked" for key 0, "baked:<id>" otherwise), which
// is where LND keeps that too.
func (f *fakeLND) bake(id string) *mac.Macaroon {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keyLog = append(f.keyLog, "bake "+id)
	if id == "0" {
		m, _ := mac.New(f.rootKey, []byte("baked"), "lnd", mac.V2)
		return m
	}
	key, ok := f.rootKeys[id]
	if !ok {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		f.rootKeys[id] = key
	}
	m, _ := mac.New(key, []byte("baked:"+id), "lnd", mac.V2)
	return m
}

// keys returns the log of bakes and deletes so far.
func (f *fakeLND) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keyLog...)
}

// rootKeyID is the root key a macaroon says it is under, in decimal.
func rootKeyID(m *mac.Macaroon) string {
	if id, ok := strings.CutPrefix(string(m.Id()), "baked:"); ok {
		return id
	}
	return "0"
}

// checkMacaroon verifies a hex macaroon the way LND would (signature chain
// over the root key it names, except for the unbaked "admin" test macaroon)
// and returns it parsed. The errors are LND's own words: they are all a
// client has to go on (see lnd.IsPermissionDenied).
func (f *fakeLND) checkMacaroon(h string) (*mac.Macaroon, error) {
	raw, err := hex.DecodeString(h)
	if err != nil {
		return nil, errors.New("encoding/hex: invalid byte")
	}
	var m mac.Macaroon
	if err := m.UnmarshalBinary(raw); err != nil {
		return nil, errors.New("unmarshal v2: invalid macaroon")
	}
	f.mu.Lock()
	revoked := f.adminRevoked
	f.mu.Unlock()
	if string(m.Id()) == "admin" && revoked {
		return nil, errors.New("verification failed: signature mismatch after caveat verification")
	}
	if string(m.Id()) != "admin" {
		key := f.rootKey
		if id := rootKeyID(&m); id != "0" {
			f.mu.Lock()
			k, ok := f.rootKeys[id]
			f.mu.Unlock()
			if !ok {
				// Word for word what a node on LND 0.21 answers.
				return nil, errors.New("cannot retrieve macaroon: cannot get macaroon: root key with id " + id + " doesn't exist")
			}
			key = k
		}
		if err := m.Verify(key, func(c string) error { return nil }, nil); err != nil {
			return nil, errors.New("verification failed: signature mismatch after caveat verification")
		}
		// A custom caveat with no middleware registered is rejected outright,
		// as LND does.
		if hasCustomCaveat(&m) && (f.grpc == nil || f.grpc.registered() == "") {
			return nil, errors.New("cannot accept macaroon with custom caveat, no middleware registered to handle it")
		}
	}
	f.mu.Lock()
	f.seenMacs = append(f.seenMacs, h)
	f.mu.Unlock()
	return &m, nil
}

// refuse answers the way LND answers a call it will not let through, whether
// its own macaroon check or a middleware said no: a plain error, which the
// REST gateway turns into HTTP 500 with gRPC code 2 (not 401 or 403, and not
// code 7 or 16). A streaming endpoint wraps the object as {"error": {...}}.
func refuse(w http.ResponseWriter, r *http.Request, msg string) {
	obj := map[string]any{"code": 2, "message": msg, "details": []any{}}
	var body []byte
	if strings.HasPrefix(r.URL.Path, "/v2/router/") || r.URL.Path == "/v1/invoices/subscribe" {
		body, _ = json.Marshal(map[string]any{"error": obj})
	} else {
		body, _ = json.Marshal(obj)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write(body)
}

func (f *fakeLND) authMac(w http.ResponseWriter, r *http.Request) (*mac.Macaroon, bool) {
	h := r.Header.Get("Grpc-Metadata-macaroon")
	if h == "" {
		refuse(w, r, "expected 1 macaroon, got 0")
		return nil, false
	}
	m, err := f.checkMacaroon(h)
	if err != nil {
		refuse(w, r, err.Error())
		return nil, false
	}
	return m, true
}

func (f *fakeLND) auth(w http.ResponseWriter, r *http.Request) bool {
	_, ok := f.authMac(w, r)
	return ok
}

// adminOnly is auth for the methods no baked credential covers.
func (f *fakeLND) adminOnly(w http.ResponseWriter, r *http.Request) bool {
	m, ok := f.authMac(w, r)
	if !ok {
		return false
	}
	if string(m.Id()) != "admin" {
		refuse(w, r, "permission denied")
		return false
	}
	return true
}

func (f *fakeLND) adminMacaroonFile(t *testing.T, dir string) string {
	m, _ := mac.New(f.rootKey, []byte("admin"), "lnd", mac.V2)
	raw, _ := m.MarshalBinary()
	p := filepath.Join(dir, "admin.macaroon")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fakeLND) settle(hash string) {
	f.mu.Lock()
	inv := f.invoices[hash]
	if inv != nil && !inv.Settled {
		inv.Settled = true
		inv.SettleIdx = inv.AddIndex
	}
	f.mu.Unlock()
	if inv != nil {
		f.settled <- inv
	}
}

// settleSilently marks an invoice paid without telling the invoice stream:
// what a stream that has stopped delivering looks like from outside. The
// settlement is dated in the past, as one the stream had time to deliver.
func (f *fakeLND) settleSilently(hash string, ago time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if inv := f.invoices[hash]; inv != nil && !inv.Settled {
		inv.Settled = true
		inv.SettleIdx = inv.AddIndex
		inv.SettledAt = time.Now().Add(-ago).Unix()
	}
}

func (f *fakeLND) counts(hash string) (lookups, subscribes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups[hash], f.subscribes
}

// row is an invoice as LND reports it, read under the lock: a test settles
// invoices while requests for them are being answered.
func (f *fakeLND) row(inv *fakeInvoiceRow) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return inv.json()
}

func (i *fakeInvoiceRow) json() map[string]any {
	state := "OPEN"
	if i.Settled {
		state = "SETTLED"
	} else if i.Canceled {
		state = "CANCELED"
	}
	// LND returns the preimage of its own invoices whatever their state.
	out := map[string]any{
		"r_hash": base64.StdEncoding.EncodeToString(i.Hash), "r_preimage": base64.StdEncoding.EncodeToString(i.Preimage), "value_msat": fmt.Sprint(i.ValueMsat), "state": state, "settled": i.Settled,
		"add_index": fmt.Sprint(i.AddIndex), "settle_index": fmt.Sprint(i.SettleIdx), "creation_date": fmt.Sprint(i.Created),
		"payment_request": i.bolt11(), "description_hash": base64.StdEncoding.EncodeToString(i.DescHash), "memo": i.Memo,
	}
	if i.Settled {
		paid := i.ValueMsat
		if i.PaidMsat > 0 {
			paid = i.PaidMsat
		}
		out["amt_paid_msat"] = fmt.Sprint(paid)
		at := i.SettledAt
		if at == 0 {
			at = time.Now().Unix()
		}
		out["settle_date"] = fmt.Sprint(at)
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
