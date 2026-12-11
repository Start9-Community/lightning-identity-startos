package guard

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndgrpc"
	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// MiddlewareName is both the registered middleware name and the custom caveat
// name every spend credential carries (`lnd-custom <MiddlewareName> <nonce>`).
// LND routes every request bearing that caveat to this middleware, and
// rejects such requests outright while no middleware is registered.
const MiddlewareName = "lightning-identity-guard"

// Methods the spend credential grants. SendPaymentV2 is the one that moves
// money and the one the pricer understands; the other two are read-only.
const (
	methodSendPayment  = "/routerrpc.Router/SendPaymentV2"
	methodTrackPayment = "/routerrpc.Router/TrackPaymentV2"
	methodDecodePayReq = "/lnrpc.Lightning/DecodePayReq"
)

// SpendMethods is the URI set baked into the spend credential.
var SpendMethods = []string{methodSendPayment, methodTrackPayment, methodDecodePayReq}

// readOnlySpendMethods may pass without pricing. Anything else intercepted
// under our caveat is rejected: adding a URI to the credential without a
// pricer fails closed.
var readOnlySpendMethods = map[string]bool{methodTrackPayment: true, methodDecodePayReq: true}

// reservationTTL bounds how long an in-flight payment holds budget before it
// is committed as spent (the conservative outcome if LND never tells us).
const reservationTTL = 15 * time.Minute

type reservation struct {
	msat int64
	at   time.Time
	hash string
	// unsure marks a reservation whose stream ended in an error or that was
	// restored after a restart: only LND's own record can say what became
	// of the payment.
	unsure bool
	// held marks one that is unsure for no reason of its own: it was
	// restored, or carried over a new registration (holdLocked). Nothing
	// has been heard about its payment, which may not have reached LND's
	// records yet; see resolveUnsure.
	held bool
}

// largeMessage is the size from which the guard gives a message's memory
// back to the system as soon as it has answered it. LND sends a request to
// the middleware whole, and takes requests of up to 200 MiB.
const largeMessage = 1 << 20

// maxSendRequest is the largest SendPaymentV2 request the guard prices. An
// invoice is at most a few kilobytes, and nothing else core sends has any
// size to speak of.
const maxSendRequest = 16 << 10

// sendFields are the fields of a SendPaymentV2 request that core sends, and
// the only ones the guard lets through. Between the guard's accepting a
// request and LND's writing its record of the payment, LND works through
// the rest of the request, and a field the guard does not read is one whose
// cost in time its caller chooses: a long enough list of route hints holds
// the record back for seconds, during which LND, asked about the payment,
// knows of none.
var sendFields = map[protoreflect.Name]bool{
	"payment_request": true, "amt_msat": true, "fee_limit_msat": true, "timeout_seconds": true, "no_inflight_updates": true,
}

// runMiddleware keeps a middleware registered with LND for as long as ctx
// lives, reconnecting after every failure. While it is down LND refuses a
// new request made with the spend credential (it rejects a custom caveat with
// no middleware), and the job here is to come back, without delay.
func (g *Guard) runMiddleware(ctx context.Context) {
	var backoff time.Duration
	for ctx.Err() == nil {
		err := g.serveMiddleware(ctx)
		g.mu.Lock()
		registered := g.status.MiddlewareRegistered
		g.mu.Unlock()
		var lasted time.Duration
		if registered {
			lasted = time.Since(time.Unix(0, g.registeredAt.Load()))
		}
		g.setMiddleware(false)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			g.log.Warn("guard: middleware stream ended", "err", err)
			// Registration uses the admin macaroon. If that is what LND
			// refused, waiting and trying again will never work.
			if refusedOverGRPC(err) {
				g.adminRejected(ctx, err)
			}
		}
		backoff = retryDelay(backoff, registered, lasted)
		sleep(ctx, backoff)
	}
}

// A registration that lasted this long is taken to have been a working one.
const settledAfter = 5 * time.Second

// The waits after a registration that ended before settledAfter: 100 ms, and
// twice the last, up to 1.6 s.
const (
	briefWait    = 100 * time.Millisecond
	briefWaitMax = 1600 * time.Millisecond
)

// retryDelay is how long to wait before registering again.
//
// After a registration that had lasted, not at all: the time without a
// middleware is kept as short as it can be, however many times one has
// ended. After one that ended almost as soon as it began, a tenth of a
// second, and twice the last wait, up to 1.6 s, for each such one in a row:
// an LND that takes a registration and drops it at once, over and over, is
// not answered with a loop as fast as the guard can dial. After an attempt
// that did not get as far as registering, two seconds, and twice the last
// wait, up to about a minute, for each such attempt in a row. (The two
// ranges do not meet, so the last wait says which run it belongs to.)
func retryDelay(last time.Duration, registered bool, lasted time.Duration) time.Duration {
	switch {
	case registered && lasted >= settledAfter:
		return 0
	case registered && last >= briefWait && last < briefWaitMax:
		return last * 2
	case registered && last == briefWaitMax:
		return last
	case registered:
		return briefWait
	case last < 2*time.Second:
		return 2 * time.Second
	case last < time.Minute:
		return last * 2
	}
	return last
}

// refusedOverGRPC reports whether err is, or wraps, a gRPC status in which
// LND's macaroon check refuses the caller. The message of the status itself
// is what is examined: an error wrapped on the way up has more in front.
func refusedOverGRPC(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if s, ok := e.(interface{ GRPCStatus() *status.Status }); ok && lnd.IsRefusalText(s.GRPCStatus().Message()) {
			return true
		}
	}
	return false
}

func (g *Guard) serveMiddleware(ctx context.Context) error {
	adminHex, err := g.adminMacaroon()
	if err != nil {
		return err
	}
	conn, err := lndgrpc.Dial(ctx, g.cfg.LNDGRPCAddress, g.cfg.LNDCAFile, adminHex)
	if err != nil {
		return err
	}
	defer conn.Close()
	// The guard takes a message of any size LND can send it. LND passes a
	// request on whole, whatever its size, and a message the guard could
	// not receive would end the stream, and with it the registration, at
	// the caller's will. Received, an oversized request is refused like any
	// other the rules do not allow.
	stream, err := conn.Lightning.RegisterRPCMiddleware(ctx, grpc.MaxCallRecvMsgSize(math.MaxInt32))
	if err != nil {
		return err
	}
	reg := &lnrpc.RPCMiddlewareResponse{MiddlewareMessage: &lnrpc.RPCMiddlewareResponse_Register{Register: &lnrpc.MiddlewareRegistration{
		MiddlewareName:           MiddlewareName,
		CustomMacaroonCaveatName: MiddlewareName,
		ReadOnlyMode:             false,
	}}}
	if err := stream.Send(reg); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("registration: %w", err)
	}
	if !first.GetRegComplete() {
		return errors.New("LND did not confirm middleware registration")
	}
	// A new registration may be a new LND, counting its requests from 1
	// again. Before the first of them can arrive, every reservation made
	// under the last registration leaves LND's range of ids, so that none
	// can be replaced, or resolved, by a request that merely has its number.
	g.stateMu.Lock()
	moved := g.holdAllLocked()
	g.stateMu.Unlock()
	g.registeredAt.Store(time.Now().UnixNano())
	g.setMiddleware(true)
	g.log.Info("guard: middleware registered", "name", MiddlewareName, "reservations_carried_over", moved)
	// Reservations are looked up on LND now and every minute, on their own
	// goroutine, so that the stream loop below is never held for a pass
	// over all of them. The loop does wait on LND in two places, for at
	// most 1.5 s each: to decode the invoice of a payment it prices, and
	// for one lookup after an error on a payment's stream. That is inside
	// the two seconds LND gives a middleware to answer a message
	// (rpcmiddleware.intercepttimeout); past them LND refuses the one
	// request that was waiting, and the registration stands.
	rctx, stopResolver := context.WithCancel(ctx)
	defer stopResolver()
	go func() {
		t := time.NewTicker(g.cfg.LookupEvery)
		defer t.Stop()
		for {
			g.resolveOutstanding(rctx, conn)
			select {
			case <-rctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	select {
	case g.kick <- struct{}{}:
	default:
	}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("stream closed by LND")
		}
		if err != nil {
			return err
		}
		feedback := g.intercept(ctx, conn, req)
		res := &lnrpc.RPCMiddlewareResponse{
			RefMsgId:          req.GetMsgId(),
			MiddlewareMessage: &lnrpc.RPCMiddlewareResponse_Feedback{Feedback: feedback},
		}
		if err := stream.Send(res); err != nil {
			return err
		}
		if len(req.GetRequest().GetSerialized())+len(req.GetResponse().GetSerialized()) >= largeMessage {
			// Receiving a message takes about three times its size for a
			// moment (640 MiB resident for one of 200 MiB, measured). Two
			// collections give all of it back: the buffers the gRPC library
			// read it into are pooled, and a pool outlives one collection.
			// Without the first, the next large message would start from
			// 430 MiB, not 20.
			req = nil
			runtime.GC()
			debug.FreeOSMemory()
		}
	}
}

func (g *Guard) setMiddleware(up bool) {
	g.update(func(s *Status) { s.MiddlewareRegistered = up })
}

// Two amounts bounded by maxMsat fit in int64.
const maxMsat = amount.SupplyMsat

func reject(msg string) *lnrpc.InterceptFeedback { return &lnrpc.InterceptFeedback{Error: msg} }

func accept() *lnrpc.InterceptFeedback { return &lnrpc.InterceptFeedback{} }

// intercept decides one message. Every decision defaults to rejection.
func (g *Guard) intercept(ctx context.Context, conn *lndgrpc.Conn, req *lnrpc.RPCMiddlewareRequest) *lnrpc.InterceptFeedback {
	switch {
	case req.GetStreamAuth() != nil:
		if err := g.authorized(req.GetCustomCaveatCondition()); err != nil {
			return reject(err.Error())
		}
		m := req.GetStreamAuth().GetMethodFullUri()
		if m == methodSendPayment || readOnlySpendMethods[m] {
			return accept()
		}
		return reject("guard: stream " + m + " is not permitted by this credential")
	case req.GetRequest() != nil:
		if err := g.authorized(req.GetCustomCaveatCondition()); err != nil {
			return reject(err.Error())
		}
		msg := req.GetRequest()
		m := msg.GetMethodFullUri()
		if readOnlySpendMethods[m] {
			return accept()
		}
		if m != methodSendPayment {
			return reject("guard: " + m + " is not permitted by this credential")
		}
		return g.priceSendPayment(ctx, conn, req.GetRequestId(), msg)
	case req.GetResponse() != nil:
		g.settleFromResponse(ctx, conn, req.GetRequestId(), req.GetResponse())
		return accept()
	default:
		return accept()
	}
}

// authorized checks the caveat condition against the current nonce and the
// latch: a credential from an earlier enabled period, or any credential
// while sending is off, is refused here even though LND accepted its
// signature.
func (g *Guard) authorized(condition string) error {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if !g.state.SendingEnabled {
		return errors.New("guard: sending is disabled")
	}
	if condition == "" || condition != g.state.Nonce {
		return errors.New("guard: credential does not belong to the current sending authorization")
	}
	return nil
}

// priceSendPayment learns what a SendPaymentV2 would cost, applies the caps,
// and reserves the amount against the window.
func (g *Guard) priceSendPayment(ctx context.Context, conn *lndgrpc.Conn, requestID uint64, msg *lnrpc.RPCMessage) *lnrpc.InterceptFeedback {
	if msg.GetTypeName() != "routerrpc.SendPaymentRequest" {
		return reject("guard: unexpected message type " + msg.GetTypeName())
	}
	if len(msg.GetSerialized()) > maxSendRequest {
		return reject(fmt.Sprintf("guard: payment request of %d bytes is larger than any this service sends", len(msg.GetSerialized())))
	}
	var sp routerrpc.SendPaymentRequest
	if err := proto.Unmarshal(msg.GetSerialized(), &sp); err != nil {
		return reject("guard: cannot decode payment request")
	}
	if strings.TrimSpace(sp.GetPaymentRequest()) == "" {
		return reject("guard: only invoice payments are permitted (no keysend)")
	}
	// The reservation is filed under the invoice's payment hash, and that
	// hash is what LND is asked about when a payment's outcome is unknown.
	// So the invoice must be the only thing that names the payment. LND
	// files an AMP payment under a set id of its own choosing: asked about
	// the invoice's hash it would say "never started" of a payment in
	// flight, and the reservation would be released.
	if sp.GetAmp() {
		return reject("guard: AMP payments are not permitted")
	}
	if len(sp.GetPaymentHash()) != 0 || len(sp.GetDest()) != 0 || len(sp.GetPaymentAddr()) != 0 {
		return reject("guard: a payment is named by its invoice alone (no dest, payment_hash or payment_addr)")
	}
	// And nothing else that core does not send (sendFields), known to this
	// build of the guard or not.
	var extra []string
	sp.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if !sendFields[fd.Name()] {
			extra = append(extra, string(fd.Name()))
		}
		return true
	})
	if len(sp.ProtoReflect().GetUnknown()) != 0 {
		extra = append(extra, "fields this guard does not know")
	}
	if len(extra) != 0 {
		sort.Strings(extra)
		return reject("guard: the payment request sets " + strings.Join(extra, ", ") + ", which this service never sends")
	}
	dctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	pr, err := conn.Lightning.DecodePayReq(dctx, &lnrpc.PayReqString{PayReq: sp.GetPaymentRequest()})
	if err != nil {
		return reject("guard: invoice could not be decoded")
	}
	// Every number in the request is the caller's, and the caller may be a
	// compromised core: nothing is added or multiplied before it is known
	// to be a non-negative amount that could exist. With each term bounded
	// by maxMsat, the sums below cannot wrap int64.
	for name, v := range map[string]int64{
		"amt": sp.GetAmt(), "amt_msat": sp.GetAmtMsat(), "fee_limit_sat": sp.GetFeeLimitSat(), "fee_limit_msat": sp.GetFeeLimitMsat(),
		"invoice amount": pr.GetNumMsat(),
	} {
		if v < 0 || v > maxMsat {
			return reject("guard: " + name + " is out of range")
		}
	}
	if (sp.GetAmt() != 0 && sp.GetAmtMsat() != 0) || (sp.GetFeeLimitSat() != 0 && sp.GetFeeLimitMsat() != 0) {
		return reject("guard: sat and msat fields are mutually exclusive")
	}
	if sp.GetAmt() > maxMsat/1000 || sp.GetFeeLimitSat() > maxMsat/1000 {
		return reject("guard: amount is out of range")
	}
	amount := pr.GetNumMsat()
	if amount == 0 {
		amount = sp.GetAmtMsat() + sp.GetAmt()*1000 // one of them is zero
	} else if sp.GetAmtMsat() != 0 || sp.GetAmt() != 0 {
		return reject("guard: an amount may only be given for an invoice without one")
	}
	if amount <= 0 {
		return reject("guard: payment amount is unknown")
	}
	feeLimit := sp.GetFeeLimitMsat() + sp.GetFeeLimitSat()*1000 // one of them is zero
	total := amount + feeLimit
	if total <= 0 || total < amount {
		return reject("guard: payment total is out of range")
	}

	now := time.Now()
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if g.state.MaxPaymentMsat <= 0 || g.state.Max24hMsat <= 0 {
		return reject("guard: spending caps are zero")
	}
	if total > g.state.MaxPaymentMsat {
		return reject(fmt.Sprintf("guard: payment of %d msat (with fee limit) exceeds the per-payment cap of %d msat", total, g.state.MaxPaymentMsat))
	}
	g.expireReservationsLocked(now)
	used := g.spentLocked(now) + g.reservedLocked()
	if used+total > g.state.Max24hMsat {
		return reject(fmt.Sprintf("guard: payment of %d msat would exceed the 24-hour cap (%d of %d msat already used)", total, used, g.state.Max24hMsat))
	}
	// Never over another reservation. holdAllLocked keeps ids from being
	// reused, and if one is all the same, the earlier payment keeps its
	// place in the window.
	if old, taken := g.reservations[requestID]; taken {
		g.holdLocked(old)
	}
	g.reservations[requestID] = &reservation{msat: total, at: now, hash: pr.GetPaymentHash()}
	if err := g.saveStateLocked(); err != nil {
		// A reservation that cannot be written down could be forgotten by a
		// restart while the payment is in flight: refuse rather than risk it.
		delete(g.reservations, requestID)
		g.log.Error("guard: cannot persist reservation", "err", err)
		return reject("guard: cannot record the payment; refusing it")
	}
	g.log.Info("guard: payment reserved", "request_id", requestID, "msat", total, "hash", pr.GetPaymentHash())
	return accept()
}

func (g *Guard) reservedLocked() int64 {
	var sum int64
	for _, r := range g.reservations {
		sum += r.msat
	}
	return sum
}

// expireReservationsLocked commits reservations LND never resolved: a payment
// we lost track of counts as spent, never as free.
func (g *Guard) expireReservationsLocked(now time.Time) {
	for id, r := range g.reservations {
		if now.Sub(r.at) > reservationTTL {
			g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: r.at, Msat: r.msat, Hash: r.hash})
			delete(g.reservations, id)
			_ = g.saveStateLocked()
			g.log.Warn("guard: reservation expired, committed as spent", "request_id", id, "msat", r.msat)
		}
	}
}

// settleFromResponse resolves a reservation from the Payment updates LND
// streams back: SUCCEEDED commits amount + fee actually paid, FAILED releases.
//
// An error on the stream is not a verdict. LND sends one when the payment
// was refused before it began, but also when the caller's deadline ran out
// — and a caller that pays a hold invoice with a short deadline has a
// payment in flight that the recipient can still settle. Releasing on an
// error would let that be repeated without limit. So an error only marks
// the reservation unsure, and LND's own payment record decides. (A caller
// that simply hangs up produces no message at all: resolveOutstanding is
// what finds out how that payment ended.)
func (g *Guard) settleFromResponse(ctx context.Context, conn *lndgrpc.Conn, requestID uint64, msg *lnrpc.RPCMessage) {
	// Only a payment's own stream speaks for it. TrackPaymentV2 answers
	// with the same message type, about whatever payment its caller names,
	// and its caller may be a compromised core: such an answer is never
	// taken for the outcome of a reservation that happens to share its
	// request id.
	if msg.GetMethodFullUri() != methodSendPayment {
		return
	}
	if msg.GetIsError() {
		g.stateMu.Lock()
		r, ok := g.reservations[requestID]
		if ok {
			r.unsure = true
		}
		g.stateMu.Unlock()
		if ok {
			g.resolveUnsure(ctx, conn, requestID, r)
		}
		return
	}
	if msg.GetTypeName() != "lnrpc.Payment" {
		return
	}
	var p lnrpc.Payment
	if err := proto.Unmarshal(msg.GetSerialized(), &p); err != nil {
		return
	}
	// And only about the payment that was reserved: an update that names
	// another payment hash decides nothing here.
	g.stateMu.Lock()
	r, ok := g.reservations[requestID]
	mine := ok && strings.EqualFold(r.hash, p.GetPaymentHash())
	g.stateMu.Unlock()
	if !mine {
		if ok {
			g.log.Warn("guard: a payment update does not match the reservation under its request id; ignored", "request_id", requestID, "hash", p.GetPaymentHash())
		} else {
			g.unreserved(&p)
		}
		return
	}
	switch p.GetStatus() {
	case lnrpc.Payment_SUCCEEDED:
		g.commit(requestID, r, p.GetValueMsat()+p.GetFeeMsat(), p.GetPaymentHash())
	case lnrpc.Payment_FAILED:
		g.release(requestID, r, p.GetFailureReason().String())
	}
}

// unreserved is told of an update, on a SendPaymentV2 stream, under a
// request id the guard holds nothing for. Usually the payment is one the
// guard knows by its hash: its reservation was carried over a new
// registration, or has been settled already. If the guard knows nothing of
// it at all, LND is making a payment the guard has no record of pricing.
// That should not happen, so it is said loudly, and the payment is counted:
// it gets a reservation of the guard's own, which LND's record of the payment
// settles.
func (g *Guard) unreserved(p *lnrpc.Payment) {
	hash := p.GetPaymentHash()
	if hash == "" || p.GetStatus() == lnrpc.Payment_FAILED {
		return
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	for _, r := range g.reservations {
		if strings.EqualFold(r.hash, hash) {
			return
		}
	}
	for _, e := range g.state.Ledger {
		if strings.EqualFold(e.Hash, hash) {
			return
		}
	}
	msat := p.GetValueMsat() + p.GetFeeMsat()
	g.log.Error("guard: LND reports a payment this guard has no record of pricing; it is counted against the 24-hour cap", "hash", hash, "status", p.GetStatus().String(), "msat", msat)
	if msat <= 0 {
		return
	}
	g.holdLocked(&reservation{msat: min(msat, maxMsat), at: time.Now(), hash: strings.ToLower(hash)})
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save reservations", "err", err)
	}
}

// commit and release settle the reservation r, which the caller found under
// requestID. Both look again under the lock and do nothing unless r is still
// what is filed there: between the caller's look and now it may have been
// settled by someone else, or moved (holdLocked), and another reservation
// may have taken its number.
func (g *Guard) commit(requestID uint64, r *reservation, msat int64, hash string) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if cur, ok := g.reservations[requestID]; !ok || cur != r {
		return
	}
	delete(g.reservations, requestID)
	if msat <= 0 {
		msat = r.msat
	}
	g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: time.Now().UTC(), Msat: msat, Hash: hash})
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save ledger", "err", err)
	}
	g.log.Info("guard: payment committed", "request_id", requestID, "msat", msat, "hash", hash)
}

func (g *Guard) release(requestID uint64, r *reservation, why string) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if cur, ok := g.reservations[requestID]; ok && cur == r {
		delete(g.reservations, requestID)
		_ = g.saveStateLocked()
		g.log.Info("guard: payment released", "request_id", requestID, "msat", r.msat, "why", why)
	}
}

// resolveUnsure asks LND what became of the payment behind an unsure
// reservation. Only a definite answer changes anything: never started or
// failed releases it, succeeded commits what was paid. In flight, or no
// answer, leaves it reserved — and a reservation left alone ages into the
// ledger as spent (expireReservationsLocked), never as free.
//
// For a held reservation younger than LookupAfter only "succeeded" is such
// an answer yet. A held reservation is asked about the moment the middleware
// registers, which a caller can bring about, and its payment may still be on
// its way into LND's records: until it is there LND says it knows of none,
// or shows the failed earlier attempt that this one is a retry of. Each of
// those would release a payment about to go out, so each waits for the next
// pass. After an error on the payment's own stream there is no such doubt:
// LND reports the error once its handler has returned, record written or
// not.
func (g *Guard) resolveUnsure(ctx context.Context, conn *lndgrpc.Conn, requestID uint64, r *reservation) {
	g.stateMu.Lock()
	ok := g.reservations[requestID] == r
	hash, at := r.hash, r.at
	early := r.held && time.Since(r.at) < g.cfg.LookupAfter
	g.stateMu.Unlock()
	if !ok || conn == nil {
		return
	}
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var p *lnrpc.Payment
	stream, err := conn.Router.TrackPaymentV2(tctx, &routerrpc.TrackPaymentRequest{PaymentHash: raw})
	if err == nil {
		p, err = stream.Recv()
	}
	notFound := status.Code(err) == codes.NotFound
	// LND's record for this hash predates the request: the request was
	// refused ("already paid", "in transition") and paid nothing.
	older := err == nil && p.GetCreationTimeNs() > 0 && time.Unix(0, p.GetCreationTimeNs()).Before(at.Add(-5*time.Second))
	switch {
	case err != nil && !notFound:
		g.log.Warn("guard: cannot look up an unresolved payment; it stays reserved", "request_id", requestID, "hash", hash, "err", err)
	case err == nil && !older && p.GetStatus() == lnrpc.Payment_SUCCEEDED:
		g.commit(requestID, r, p.GetValueMsat()+p.GetFeeMsat(), hash)
	case early:
		g.log.Info("guard: too soon to take LND's word on a payment carried over; it stays reserved", "request_id", requestID, "hash", hash)
	case notFound:
		g.release(requestID, r, "LND never started this payment")
	case older:
		g.release(requestID, r, "LND refused it; an earlier payment of this invoice exists")
	case p.GetStatus() == lnrpc.Payment_FAILED:
		g.release(requestID, r, p.GetFailureReason().String())
	default:
		g.log.Info("guard: payment still in flight; it stays reserved", "request_id", requestID, "hash", hash, "status", p.GetStatus().String())
	}
}

// resolveOutstanding asks LND about every reservation that needs asking
// about: once the middleware is up, and then periodically.
//
// An unsure one always does. So does any reservation older than LookupAfter,
// whatever the guard has or has not heard: LND says nothing to the
// middleware when the caller of a payment stops waiting for it, and core
// stops waiting after little more than a minute. Without this such a
// payment would sit reserved until it aged into the ledger as spent, though
// it had failed. A reservation is thus looked up many times before the
// timer can commit it, and is committed unasked only while LND cannot be
// asked or still calls the payment in flight.
func (g *Guard) resolveOutstanding(ctx context.Context, conn *lndgrpc.Conn) {
	now := time.Now()
	g.stateMu.Lock()
	ask := map[uint64]*reservation{}
	for id, r := range g.reservations {
		if r.unsure || now.Sub(r.at) > g.cfg.LookupAfter {
			ask[id] = r
		}
	}
	g.stateMu.Unlock()
	for id, r := range ask {
		g.resolveUnsure(ctx, conn, id, r)
	}
}
