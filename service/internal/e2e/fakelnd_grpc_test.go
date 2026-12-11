package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	mac "gopkg.in/macaroon.v2"

	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// fakeGRPC is the gRPC face of the fake LND: GetInfo, BakeMacaroon,
// DecodePayReq and the RPC middleware stream. Its REST sibling routes
// SendPaymentV2 through the registered middleware exactly as LND does — a
// stream_auth intercept, a request intercept, then a response intercept per
// Payment update — so the guard's caps are exercised for real.
type fakeGRPC struct {
	lnrpc.UnimplementedLightningServer
	lnd  *fakeLND
	addr string

	mu       sync.Mutex
	stream   lnrpc.Lightning_RegisterRPCMiddlewareServer
	caveat   string // registered custom caveat name
	nextMsg  uint64
	nextReq  uint64
	pending  map[uint64]chan *lnrpc.InterceptFeedback
	payments map[string]*fakePayment
	drop     chan struct{} // closed to end the middleware stream, then replaced
	// registrations counts the times a middleware has registered.
	registrations int
	// recordDelay is how long LND takes, after the middleware has let a
	// payment through, to write its record of it.
	recordDelay time.Duration
}

type fakePayment struct {
	Hash     string
	Preimage string
	Msat     int64
	FeeMsat  int64
	Status   string
	Created  time.Time
	ReqID    uint64 // middleware request id, for the late response intercept
	Guarded  bool
	// Gone: the caller's stream has ended (it hung up, or its deadline
	// passed). LND sends the middleware nothing more about the request.
	Gone bool
}

// fakeRouter is the slice of routerrpc the guard uses with the admin
// macaroon: looking a payment up by hash.
type fakeRouter struct {
	routerrpc.UnimplementedRouterServer
	g *fakeGRPC
}

func (r *fakeRouter) TrackPaymentV2(req *routerrpc.TrackPaymentRequest, stream grpc.ServerStreamingServer[lnrpc.Payment]) error {
	if err := r.g.authGRPC(stream.Context()); err != nil {
		return err
	}
	r.g.mu.Lock()
	p := r.g.payments[hex.EncodeToString(req.GetPaymentHash())]
	var out *lnrpc.Payment
	if p != nil {
		out = &lnrpc.Payment{PaymentHash: p.Hash, ValueMsat: p.Msat, FeeMsat: p.FeeMsat, PaymentPreimage: p.Preimage, CreationTimeNs: p.Created.UnixNano(),
			Status: lnrpc.Payment_PaymentStatus(lnrpc.Payment_PaymentStatus_value[p.Status])}
	}
	r.g.mu.Unlock()
	if out == nil {
		return status.Error(codes.NotFound, "payment isn't initiated")
	}
	return stream.Send(out)
}

// release resolves a held payment the way the recipient of a hold invoice
// would: settle it (or fail it) long after the sender stopped waiting.
func (g *fakeGRPC) release(hash string, succeed bool) {
	g.mu.Lock()
	p := g.payments[hash]
	if p == nil || p.Status != "IN_FLIGHT" {
		g.mu.Unlock()
		return
	}
	p.Status = "SUCCEEDED"
	st := lnrpc.Payment_SUCCEEDED
	if !succeed {
		p.Status, st = "FAILED", lnrpc.Payment_FAILED
	}
	pay := &lnrpc.Payment{PaymentHash: p.Hash, ValueMsat: p.Msat, FeeMsat: p.FeeMsat, PaymentPreimage: p.Preimage, Status: st}
	reqID, guarded := p.ReqID, p.Guarded && !p.Gone
	g.mu.Unlock()
	if guarded {
		raw, _ := proto.Marshal(pay)
		_, _ = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, InterceptType: &lnrpc.RPCMiddlewareRequest_Response{Response: &lnrpc.RPCMessage{MethodFullUri: "/routerrpc.Router/SendPaymentV2", StreamRpc: true, TypeName: "lnrpc.Payment", Serialized: raw}}})
	}
}

// trackPaymentREST is GET /v2/router/track/{payment_hash}: the current state
// of a payment this node initiated, or NOT_FOUND. The hash is base64 in the
// path, as grpc-gateway encodes bytes fields.
func (g *fakeGRPC) trackPaymentREST(w http.ResponseWriter, r *http.Request) {
	m, ok := g.lnd.authMac(w, r)
	if !ok {
		return
	}
	guarded := hasCustomCaveat(m)
	var reqID uint64
	if guarded {
		g.mu.Lock()
		g.nextReq++
		reqID = g.nextReq
		g.mu.Unlock()
		fb, err := g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, CustomCaveatCondition: g.customCondition(m), InterceptType: &lnrpc.RPCMiddlewareRequest_StreamAuth{StreamAuth: &lnrpc.StreamAuth{MethodFullUri: "/routerrpc.Router/TrackPaymentV2"}}})
		if err != nil {
			refuse(w, r, err.Error())
			return
		}
		if fb.GetError() != "" {
			refuse(w, r, fb.GetError())
			return
		}
	}
	enc, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/v2/router/track/"))
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(enc)
	}
	if err != nil || len(raw) != 32 {
		http.Error(w, `{"code":3,"message":"invalid payment hash"}`, 400)
		return
	}
	g.mu.Lock()
	p := g.payments[hex.EncodeToString(raw)]
	var line []byte
	if p != nil {
		line, _ = json.Marshal(map[string]any{"result": map[string]any{
			"payment_hash": p.Hash, "payment_preimage": p.Preimage, "value_msat": fmt.Sprint(p.Msat), "fee_msat": fmt.Sprint(p.FeeMsat),
			"status": p.Status, "creation_time_ns": fmt.Sprint(p.Created.UnixNano()),
		}})
	}
	g.mu.Unlock()
	if p == nil {
		http.Error(w, `{"code":5,"message":"payment isn't initiated"}`, 404)
		return
	}
	// LND shows the middleware every answer it gives under the caveat,
	// this one included: the same message type a payment's own stream
	// carries, under this request's id.
	if guarded {
		raw, _ := proto.Marshal(&lnrpc.Payment{PaymentHash: p.Hash, ValueMsat: p.Msat, FeeMsat: p.FeeMsat, PaymentPreimage: p.Preimage, CreationTimeNs: p.Created.UnixNano(),
			Status: lnrpc.Payment_PaymentStatus(lnrpc.Payment_PaymentStatus_value[p.Status])})
		_, _ = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, InterceptType: &lnrpc.RPCMiddlewareRequest_Response{Response: &lnrpc.RPCMessage{MethodFullUri: "/routerrpc.Router/TrackPaymentV2", StreamRpc: true, TypeName: "lnrpc.Payment", Serialized: raw}}})
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(line, '\n'))
}

func (f *fakeLND) startGRPC(t *testing.T, leaf tls.Certificate) *fakeGRPC {
	t.Helper()
	g := &fakeGRPC{lnd: f, pending: map[uint64]chan *lnrpc.InterceptFeedback{}, payments: map[string]*fakePayment{}, drop: make(chan struct{})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g.addr = ln.Addr().String()
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{leaf}})))
	lnrpc.RegisterLightningServer(srv, g)
	routerrpc.RegisterRouterServer(srv, &fakeRouter{g: g})
	go srv.Serve(ln)
	t.Cleanup(srv.Stop)
	f.grpc = g
	return g
}

func (g *fakeGRPC) registered() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stream == nil {
		return ""
	}
	return g.caveat
}

func (g *fakeGRPC) registrationCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.registrations
}

func (g *fakeGRPC) authGRPC(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get("macaroon")
	if len(vals) == 0 {
		return status.Error(codes.Unknown, "expected 1 macaroon, got 0")
	}
	if _, err := g.lnd.checkMacaroon(vals[0]); err != nil {
		return status.Error(codes.Unknown, err.Error())
	}
	return nil
}

func (g *fakeGRPC) GetInfo(ctx context.Context, _ *lnrpc.GetInfoRequest) (*lnrpc.GetInfoResponse, error) {
	if err := g.authGRPC(ctx); err != nil {
		return nil, err
	}
	return &lnrpc.GetInfoResponse{IdentityPubkey: strings.Repeat("ab", 33), Alias: "fake", BlockHeight: 900000, SyncedToChain: true}, nil
}

func (g *fakeGRPC) BakeMacaroon(ctx context.Context, req *lnrpc.BakeMacaroonRequest) (*lnrpc.BakeMacaroonResponse, error) {
	if err := g.authGRPC(ctx); err != nil {
		return nil, err
	}
	raw, _ := g.lnd.bake(strconv.FormatUint(req.GetRootKeyId(), 10)).MarshalBinary()
	return &lnrpc.BakeMacaroonResponse{Macaroon: hex.EncodeToString(raw)}, nil
}

func (g *fakeGRPC) DecodePayReq(ctx context.Context, req *lnrpc.PayReqString) (*lnrpc.PayReq, error) {
	if err := g.authGRPC(ctx); err != nil {
		return nil, err
	}
	pr, err := decodeFakeInvoice(req.GetPayReq())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &lnrpc.PayReq{Destination: strings.Repeat("cd", 33), PaymentHash: pr.hash, NumMsat: pr.msat, Timestamp: time.Now().Unix(), Expiry: 3600, Description: "fake"}, nil
}

func (g *fakeGRPC) RegisterRPCMiddleware(stream lnrpc.Lightning_RegisterRPCMiddlewareServer) error {
	if err := g.authGRPC(stream.Context()); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	reg := first.GetRegister()
	if reg == nil || reg.GetCustomMacaroonCaveatName() == "" {
		return status.Error(codes.InvalidArgument, "first message must be a registration")
	}
	g.mu.Lock()
	g.stream, g.caveat = stream, reg.GetCustomMacaroonCaveatName()
	g.registrations++
	g.mu.Unlock()
	if err := stream.Send(&lnrpc.RPCMiddlewareRequest{InterceptType: &lnrpc.RPCMiddlewareRequest_RegComplete{RegComplete: true}}); err != nil {
		return err
	}
	defer func() {
		g.mu.Lock()
		if g.stream == stream {
			g.stream = nil
		}
		g.mu.Unlock()
	}()
	// Recv blocks, so it runs on its own goroutine and this one can end
	// the stream when the test says LND went away.
	type msg struct {
		res *lnrpc.RPCMiddlewareResponse
		err error
	}
	in := make(chan msg)
	go func() {
		for {
			res, err := stream.Recv()
			select {
			case in <- msg{res, err}:
			case <-stream.Context().Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	g.mu.Lock()
	drop := g.drop
	g.mu.Unlock()
	for {
		select {
		case <-drop:
			return status.Error(codes.Unavailable, "error reading from server: EOF")
		case m := <-in:
			if m.err != nil {
				return m.err
			}
			g.mu.Lock()
			ch := g.pending[m.res.GetRefMsgId()]
			delete(g.pending, m.res.GetRefMsgId())
			g.mu.Unlock()
			if ch != nil {
				ch <- m.res.GetFeedback()
			}
		}
	}
}

// restart is what the guard sees of an LND restart: the middleware stream
// ends, and requests are numbered from 1 again. Payments in flight stay in
// flight, as LND resumes them.
func (g *fakeGRPC) restart() {
	g.mu.Lock()
	g.nextReq = 0
	for _, p := range g.payments {
		p.Gone = true
	}
	g.mu.Unlock()
	g.dropMiddleware()
}

// dropMiddleware ends the registered middleware stream, as an LND restart
// does. The guard will register again.
func (g *fakeGRPC) dropMiddleware() {
	g.mu.Lock()
	close(g.drop)
	g.drop = make(chan struct{})
	g.mu.Unlock()
}

// intercept sends one intercept message to the middleware and waits for its
// feedback, as LND does (with its intercept timeout).
func (g *fakeGRPC) intercept(req *lnrpc.RPCMiddlewareRequest) (*lnrpc.InterceptFeedback, error) {
	g.mu.Lock()
	stream := g.stream
	if stream == nil {
		g.mu.Unlock()
		return nil, errors.New("no middleware registered for custom caveat")
	}
	g.nextMsg++
	req.MsgId = g.nextMsg
	ch := make(chan *lnrpc.InterceptFeedback, 1)
	g.pending[req.MsgId] = ch
	g.mu.Unlock()
	if err := stream.Send(req); err != nil {
		return nil, err
	}
	select {
	case fb := <-ch:
		return fb, nil
	case <-time.After(3 * time.Second):
		return nil, errors.New("middleware intercept timeout")
	}
}

// customCondition extracts the condition of the registered custom caveat
// from a macaroon, or "" when the macaroon carries none.
func (g *fakeGRPC) customCondition(m *mac.Macaroon) string {
	g.mu.Lock()
	name := g.caveat
	g.mu.Unlock()
	for _, c := range m.Caveats() {
		if len(c.VerificationId) > 0 {
			continue
		}
		parts := strings.SplitN(string(c.Id), " ", 3)
		if len(parts) == 3 && parts[0] == "lnd-custom" && parts[1] == name {
			return parts[2]
		}
	}
	return ""
}

func hasCustomCaveat(m *mac.Macaroon) bool {
	for _, c := range m.Caveats() {
		if len(c.VerificationId) == 0 && strings.HasPrefix(string(c.Id), "lnd-custom ") {
			return true
		}
	}
	return false
}

// sendPaymentREST is the REST handler for POST /v2/router/send. It mimics
// LND's path: macaroon check, middleware stream_auth + request intercepts for
// a macaroon that carries the custom caveat, the payment, and a response
// intercept carrying the terminal lnrpc.Payment.
func (g *fakeGRPC) sendPaymentREST(w http.ResponseWriter, r *http.Request) {
	m, ok := g.lnd.authMac(w, r)
	if !ok {
		return
	}
	// The request as the REST gateway reads it: JSON into the same message
	// the gRPC call takes, every field the caller set. The middleware is
	// shown exactly that, so the guard's list of the fields it lets through
	// is tried against what core really sends.
	rawBody, _ := io.ReadAll(r.Body)
	var body routerrpc.SendPaymentRequest
	if err := protojson.Unmarshal(rawBody, &body); err != nil {
		http.Error(w, `{"code":3,"message":"cannot read the request"}`, 400)
		return
	}
	pr, err := decodeFakeInvoice(body.GetPaymentRequest())
	if err != nil {
		http.Error(w, `{"code":3,"message":"`+err.Error()+`"}`, 400)
		return
	}
	amt := pr.msat
	if amt == 0 {
		amt = body.GetAmtMsat()
	}

	g.mu.Lock()
	g.nextReq++
	reqID := g.nextReq
	g.mu.Unlock()
	const method = "/routerrpc.Router/SendPaymentV2"
	if hasCustomCaveat(m) {
		cond := g.customCondition(m)
		fb, err := g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, CustomCaveatCondition: cond, InterceptType: &lnrpc.RPCMiddlewareRequest_StreamAuth{StreamAuth: &lnrpc.StreamAuth{MethodFullUri: method}}})
		if err != nil {
			refuse(w, r, err.Error())
			return
		}
		if fb.GetError() != "" {
			refuse(w, r, fb.GetError())
			return
		}
		spr, _ := proto.Marshal(&body)
		fb, err = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, CustomCaveatCondition: cond, InterceptType: &lnrpc.RPCMiddlewareRequest_Request{Request: &lnrpc.RPCMessage{MethodFullUri: method, StreamRpc: true, TypeName: "routerrpc.SendPaymentRequest", Serialized: spr}}})
		if err != nil {
			refuse(w, r, err.Error())
			return
		}
		if fb.GetError() != "" {
			refuse(w, r, fb.GetError())
			return
		}
	}

	// LND pays an AMP invoice only when the request says so; on any other
	// invoice it ignores the flag. It finds out after the middleware has
	// seen the request.
	if pr.amp && !body.GetAmp() {
		http.Error(w, `{"code":2,"message":"invoice is an AMP invoice, but the request does not set amp"}`, 500)
		return
	}
	g.mu.Lock()
	delay := g.recordDelay
	g.mu.Unlock()
	time.Sleep(delay)
	// LND refuses a second payment of a hash it has paid or is paying. The
	// refusal comes from the handler, after the middleware accepted the
	// request, so the middleware hears about it as an error response.
	g.mu.Lock()
	prev := g.payments[pr.hash]
	g.mu.Unlock()
	if prev != nil && (prev.Status == "SUCCEEDED" || prev.Status == "IN_FLIGHT") {
		msg := "invoice is already paid"
		if prev.Status == "IN_FLIGHT" {
			msg = "payment is in transition"
		}
		if hasCustomCaveat(m) {
			_, _ = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, InterceptType: &lnrpc.RPCMiddlewareRequest_Response{Response: &lnrpc.RPCMessage{MethodFullUri: method, StreamRpc: true, TypeName: "error", Serialized: []byte(msg), IsError: true}}})
		}
		http.Error(w, `{"code":6,"message":"`+msg+`"}`, 409)
		return
	}

	// "Pay": success unless the invoice says to fail — or to hold, where the
	// recipient accepts the HTLC and sits on it: the payment is IN_FLIGHT on
	// the node and the caller hears nothing until release() or it gives up.
	pre := make([]byte, 32)
	_, _ = rand.Read(pre)
	pay := &lnrpc.Payment{PaymentHash: pr.hash, ValueMsat: amt, FeeMsat: 1000, PaymentPreimage: hex.EncodeToString(pre), Status: lnrpc.Payment_SUCCEEDED}
	if pr.fail {
		pay.Status, pay.FailureReason = lnrpc.Payment_FAILED, lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE
	}
	rec := &fakePayment{Hash: pr.hash, Preimage: pay.PaymentPreimage, Msat: amt, FeeMsat: 1000, Status: pay.Status.String(), Created: time.Now(), ReqID: reqID, Guarded: hasCustomCaveat(m)}
	if pr.hold || pr.amp {
		rec.Status = "IN_FLIGHT"
	}
	// LND keeps an AMP payment under a random set id, not under the
	// invoice's payment hash: a lookup by that hash finds nothing.
	key := pr.hash
	if pr.amp {
		id := make([]byte, 32)
		_, _ = rand.Read(id)
		key = hex.EncodeToString(id)
	}
	g.mu.Lock()
	g.payments[key] = rec
	g.mu.Unlock()
	if pr.hold || pr.amp {
		// no_inflight_updates: nothing is written; the stream just stays open.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// The stream ends in one of two ways, and LND treats them
		// differently. A caller that hangs up gets no error from the
		// handler, so the middleware is told nothing. A caller whose own
		// deadline passes (Grpc-Timeout, as the REST gateway takes it)
		// gets "deadline exceeded", and the middleware hears that error.
		// Either way the payment is untouched and still in flight.
		var deadline <-chan time.Time
		if d := fakeGrpcTimeout(r.Header.Get("Grpc-Timeout")); d > 0 {
			deadline = time.After(d)
		}
		expired := false
		select {
		case <-r.Context().Done():
		case <-deadline:
			expired = true
		}
		g.mu.Lock()
		rec.Gone = true
		g.mu.Unlock()
		if expired && hasCustomCaveat(m) {
			_, _ = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, InterceptType: &lnrpc.RPCMiddlewareRequest_Response{Response: &lnrpc.RPCMessage{MethodFullUri: method, StreamRpc: true, TypeName: "error", Serialized: []byte("context deadline exceeded"), IsError: true}}})
		}
		return
	}
	if hasCustomCaveat(m) {
		raw, _ := proto.Marshal(pay)
		_, _ = g.intercept(&lnrpc.RPCMiddlewareRequest{RequestId: reqID, InterceptType: &lnrpc.RPCMiddlewareRequest_Response{Response: &lnrpc.RPCMessage{MethodFullUri: method, StreamRpc: true, TypeName: "lnrpc.Payment", Serialized: raw}}})
	}
	w.Header().Set("Content-Type", "application/json")
	line, _ := json.Marshal(map[string]any{"result": map[string]any{
		"payment_hash": pay.PaymentHash, "payment_preimage": pay.PaymentPreimage, "value_msat": fmt.Sprint(pay.ValueMsat),
		"fee_msat": fmt.Sprint(pay.FeeMsat), "status": pay.Status.String(), "failure_reason": pay.FailureReason.String(),
	}})
	_, _ = w.Write(append(line, '\n'))
}

// fakeGrpcTimeout reads a Grpc-Timeout header in milliseconds ("300m").
func fakeGrpcTimeout(h string) time.Duration {
	if !strings.HasSuffix(h, "m") {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSuffix(h, "m"))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Millisecond
}

// fakeInvoice is "lnfakex<msat>x<hash32hex>[xfail|xhold|xamp]": lowercase
// alphanumerics only, like a real bolt11, with "x" (not a hex digit) as the
// separator.
type fakeInvoice struct {
	msat int64
	hash string
	fail bool
	hold bool
	amp  bool // an AMP invoice, which the recipient holds
}

func makeFakeInvoice(msat int64, fail bool) string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	h := sha256.Sum256(b[:])
	s := fmt.Sprintf("lnfakex%dx%s", msat, hex.EncodeToString(h[:]))
	if fail {
		s += "xfail"
	}
	return s
}

func makeHoldInvoice(msat int64) string { return makeFakeInvoice(msat, false) + "xhold" }

func decodeFakeInvoice(s string) (*fakeInvoice, error) {
	parts := strings.Split(s, "x")
	if len(parts) < 3 || parts[0] != "lnfake" {
		return nil, errors.New("not a fake invoice")
	}
	msat, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, err
	}
	out := &fakeInvoice{msat: msat, hash: parts[2]}
	if len(parts) > 3 {
		out.fail, out.hold, out.amp = parts[3] == "fail", parts[3] == "hold", parts[3] == "amp"
	}
	return out, nil
}
