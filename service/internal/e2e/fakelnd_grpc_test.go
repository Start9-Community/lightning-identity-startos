package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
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

	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// fakeGRPC is the gRPC face of the fake LND: GetInfo, BakeMacaroon,
// DecodePayReq, and the two router calls the guard pays with.
type fakeGRPC struct {
	lnrpc.UnimplementedLightningServer
	lnd  *fakeLND
	addr string

	mu       sync.Mutex
	payments map[string]*fakePayment
	// recordDelay is how long LND takes, once asked to pay, to write its
	// record of the payment.
	recordDelay time.Duration
}

type fakePayment struct {
	Hash     string
	Preimage string
	Msat     int64
	FeeMsat  int64
	Status   string
	Created  time.Time
	// done is closed when a held payment is released, for the caller (the
	// guard) that is waiting on its stream.
	done chan struct{}
}

// fakeRouter is the slice of routerrpc the guard uses with the admin
// macaroon: making a payment, and looking one up by hash.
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

// SendPaymentV2 is how the guard pays, with the admin macaroon. LND writes
// its record of a payment
// before anything else about it can fail, refuses a second payment of an
// invoice with AlreadyExists, and answers on the stream when the payment
// ends.
func (r *fakeRouter) SendPaymentV2(req *routerrpc.SendPaymentRequest, stream grpc.ServerStreamingServer[lnrpc.Payment]) error {
	g := r.g
	if err := g.authGRPC(stream.Context()); err != nil {
		return err
	}
	pr, err := decodeFakeInvoice(req.GetPaymentRequest())
	if err != nil {
		return status.Error(codes.Unknown, err.Error())
	}
	amt := pr.msat
	if amt == 0 {
		amt = req.GetAmtMsat()
	}
	if pr.amp && !req.GetAmp() {
		return status.Error(codes.Unknown, "invoice is an AMP invoice, but the request does not set amp")
	}
	g.mu.Lock()
	delay := g.recordDelay
	g.mu.Unlock()
	time.Sleep(delay)
	g.mu.Lock()
	if prev := g.payments[pr.hash]; prev != nil && prev.Status != "FAILED" {
		g.mu.Unlock()
		return status.Error(codes.AlreadyExists, "payment is in transition or invoice is already paid")
	}
	pre := make([]byte, 32)
	_, _ = rand.Read(pre)
	rec := &fakePayment{Hash: pr.hash, Preimage: hex.EncodeToString(pre), Msat: amt, FeeMsat: 1000, Status: "SUCCEEDED", Created: time.Now(), done: make(chan struct{})}
	switch {
	case pr.hold:
		rec.Status = "IN_FLIGHT"
	case pr.fail:
		rec.Status = "FAILED"
	}
	g.payments[pr.hash] = rec
	g.mu.Unlock()
	if pr.hold {
		select {
		case <-rec.done:
		case <-stream.Context().Done():
			return status.FromContextError(stream.Context().Err()).Err()
		}
	}
	g.mu.Lock()
	out := &lnrpc.Payment{PaymentHash: rec.Hash, ValueMsat: rec.Msat, CreationTimeNs: rec.Created.UnixNano(), Status: lnrpc.Payment_PaymentStatus(lnrpc.Payment_PaymentStatus_value[rec.Status])}
	if rec.Status == "SUCCEEDED" {
		out.FeeMsat, out.PaymentPreimage = rec.FeeMsat, rec.Preimage
	} else {
		out.FailureReason = lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE
	}
	g.mu.Unlock()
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
	if !succeed {
		p.Status = "FAILED"
	}
	if p.done != nil {
		close(p.done)
	}
	g.mu.Unlock()
}

func (f *fakeLND) startGRPC(t *testing.T, leaf tls.Certificate) *fakeGRPC {
	t.Helper()
	g := &fakeGRPC{lnd: f, payments: map[string]*fakePayment{}}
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
	out := &lnrpc.PayReq{Destination: strings.Repeat("cd", 33), PaymentHash: pr.hash, NumMsat: pr.msat, Timestamp: time.Now().Unix(), Expiry: 3600, Description: "fake"}
	if pr.amp {
		out.Features = map[uint32]*lnrpc.Feature{30: {Name: "amp", IsRequired: true}}
	}
	return out, nil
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

// paymentCount is how many payments this LND has a record of, whatever
// became of them.
func (g *fakeGRPC) paymentCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.payments)
}
