package guard

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guardapi"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndgrpc"
	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc/routerrpc"
)

// The guard pays. Core holds no credential that moves money: it asks, over
// the guard's socket, for an invoice to be paid, and the guard decodes the
// invoice, checks the caps, writes a reservation down, makes the call to LND
// itself and settles the reservation from its own stream. Nothing core sends
// is passed on to LND but the invoice, a fee limit, and an amount for an
// invoice that names none; and nothing core sends can settle, release or
// replace a reservation.

// The two messages, and the names of a payment's states, are guardapi's.
const (
	PayRefused   = guardapi.PayRefused
	PaySucceeded = guardapi.PaySucceeded
	PayFailed    = guardapi.PayFailed
	PayInFlight  = guardapi.PayInFlight
	PayUnknown   = guardapi.PayUnknown

	PayUnresolved = guardapi.PayUnresolved
)

type (
	PayRequest = guardapi.PayRequest
	PayResult  = guardapi.PayResult
)

// Two amounts bounded by maxMsat fit in int64.
const maxMsat = amount.SupplyMsat

// PaymentInFlight is one unresolved payment as the status document shows it.
type PaymentInFlight struct {
	Hash string    `json:"payment_hash"`
	Msat int64     `json:"msat"` // amount plus fee limit
	At   time.Time `json:"at"`
	// Released: the operator gave its reservation up. It holds nothing, and
	// is watched until the node's record of it ends (release.go).
	Released bool `json:"released,omitempty"`
	// Carried: a version before 0.2.0:0 let it through, on the caller's
	// terms.
	Carried bool `json:"carried,omitempty"`
}

// mark is what tells one state of LND's record of a payment from another:
// which record it is, how it stands, and the attempts made under it. LND
// gives a payment it begins a new index and a new creation time, and every
// HTLC it sends a new attempt id, so a record with the same mark as before
// is one under which nothing has been begun and nothing sent in between.
// The zero mark is "no record".
type mark struct {
	Index     uint64 `json:"index,omitempty"`
	CreatedNs int64  `json:"created_ns,omitempty"`
	Status    int32  `json:"status,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
	LastID    uint64 `json:"last_attempt_id,omitempty"`
	LastNs    int64  `json:"last_attempt_ns,omitempty"`
}

func markOf(u *lnrpc.Payment) mark {
	if u == nil {
		return mark{}
	}
	m := mark{Index: u.GetPaymentIndex(), CreatedNs: u.GetCreationTimeNs(), Status: int32(u.GetStatus()), Attempts: len(u.GetHtlcs())}
	for _, h := range u.GetHtlcs() {
		m.LastID, m.LastNs = max(m.LastID, h.GetAttemptId()), max(m.LastNs, h.GetAttemptTimeNs())
	}
	return m
}

// reservedLocked is what is held against the window for payments in flight.
func (g *Guard) reservedLocked() int64 {
	var sum int64
	for _, p := range g.payments {
		sum += p.msat
	}
	return sum
}

// inFlightLocked is how many payments hold a reservation. One the operator
// released holds none.
func (g *Guard) inFlightLocked() (n int) {
	for _, p := range g.payments {
		if !p.released {
			n++
		}
	}
	return n
}

// payTimeoutSeconds is how long LND goes on trying to find a route. It is
// the guard's choice, not the caller's.
const payTimeoutSeconds = 60

// The two limits an operator may set with Authorize Sending, and their
// bounds. The wait is how long a caller is kept before it is told its
// payment is still in flight: by default a little longer than LND looks for
// a route, so that a payment that fails for want of one is answered as
// failed. The number in flight bounds what the guard follows at once; what
// may be out at once is bounded by the 24-hour cap, whatever this is.
const (
	DefaultPayWait          = (payTimeoutSeconds + 15) * time.Second
	MinPayWait              = 5 * time.Second
	MaxPayWait              = 5 * time.Minute
	DefaultPaymentsInFlight = 32
	MaxPaymentsInFlight     = 128
)

// payWait and maxPaymentsInFlight are the limits in force: the operator's,
// or the defaults.
func (g *Guard) payWait() time.Duration {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.payWaitLocked()
}

func (g *Guard) payWaitLocked() time.Duration {
	if s := g.state.PayWaitSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return g.cfg.PayWait
}

func (g *Guard) maxPaymentsInFlightLocked() int {
	if n := g.state.MaxPaymentsInFlight; n > 0 {
		return n
	}
	return g.cfg.MaxPaymentsInFlight
}

// outcomeKept is how long the guard remembers how a payment it made ended,
// and maxOutcomes how many it remembers at most. What it has let go of it
// says so about (recordSinceLocked): it answers "unknown" for a payment it
// never made and for one it has forgotten, and the caller must be able to
// tell which. outcomeMargin is how much sooner than it forgets that it stops
// vouching, so that an answer on the edge errs toward the operator.
const (
	outcomeKept   = 30 * 24 * time.Hour
	outcomeMargin = 24 * time.Hour
)

// A var so a test need not make thousands of payments.
var maxOutcomes = 2048

// Outcome is how a payment the guard made ended, as kept in state.json.
type Outcome struct {
	At     time.Time `json:"at"`
	Result PayResult `json:"result"`
	// Vouched: the guard did not follow this payment; the operator had it
	// read the node's record (rememberOutcome). It answers for a payment
	// asked about, and never stands in for one asked for.
	Vouched bool `json:"vouched,omitempty"`
	// HeldMsat, of an unresolved payment: what was held for it, and stays
	// counted as spent until it is a day old.
	HeldMsat int64 `json:"held_msat,omitempty"`
}

// payment is one the guard has reserved and not seen the end of.
type payment struct {
	hash string
	msat int64 // amount plus fee limit: what is held against the window
	at   time.Time
	// live: a goroutine of this process holds the payment's own stream.
	// One that is not live (restored after a restart, or its stream broke)
	// is asked about until LND says how it ended.
	live bool
	// before: LND's record of this hash as it stood just before the guard
	// asked LND to pay, which is never one that is in flight or paid (Pay
	// refuses those). A record that still has this mark is not this
	// payment's: under it nothing has been begun or sent since.
	before mark
	// decisive: the guard's own call came back with an error. It is not
	// believed by itself; it says how a payment LND turns out to have no
	// record of is named: refused, where one whose stream merely broke is
	// failed.
	decisive bool
	why      string // what that error said
	// absentAt: when LND was first seen, by this process, to have nothing
	// of this payment (no record, or only the one from before). It is
	// believed when it is seen again LookupAfter later.
	absentAt time.Time
	// carried: written down by a version before 0.2.0:0, which did not make
	// payments itself. There is no mark from before it, so LND's record of
	// the hash is taken for this payment's only if it was created no later
	// than carriedMargin after the time written down. booked: that version
	// had it in its ledger, as spent.
	carried, booked bool
	// released: the operator gave its reservation up (release.go). It
	// holds nothing (msat is zero, was is what it held) and is still
	// watched: if LND pays it after all, it is booked.
	released bool
	was      int64
	done     chan struct{} // closed when the payment has ended
	result   PayResult     // valid once done is closed
}

// carriedMargin is how much later than the time an earlier version wrote
// down LND's record of that payment may have been created. That version
// wrote a reservation down as LND's handler was about to run, and a ledger
// entry after the payment had begun.
const carriedMargin = time.Minute

func refused(reason string) PayResult { return PayResult{Status: PayRefused, Reason: reason} }

// Pay prices, reserves and makes one payment, and waits up to the wait in
// force for LND's verdict. The payment does not depend on the caller: once reserved it
// runs to its end whether or not anyone is waiting.
func (g *Guard) Pay(ctx context.Context, req PayRequest) PayResult {
	bolt11, err := lnd.NormalizeBolt11(req.Invoice)
	if err != nil {
		return refused("guard: that is not a lightning invoice")
	}
	if req.AmtMsat < 0 || req.AmtMsat > maxMsat || req.FeeLimitMsat < 0 || req.FeeLimitMsat > maxMsat {
		return refused("guard: amount is out of range")
	}
	if on, why := g.sendingOn(); !on {
		return refused(why)
	}
	conn, err := g.lndConn(ctx)
	if err != nil {
		return refused("guard: cannot reach LND")
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	pr, err := conn.Lightning.DecodePayReq(dctx, &lnrpc.PayReqString{PayReq: bolt11})
	cancel()
	if err != nil {
		if g.adminRefused(conn, err) {
			return refused("guard: LND refuses the guard's macaroon")
		}
		return refused("guard: LND cannot decode the invoice")
	}
	hash := strings.ToLower(pr.GetPaymentHash())
	if raw, err := hex.DecodeString(hash); err != nil || len(raw) != 32 {
		return refused("guard: the invoice has no payment hash")
	}
	// LND files an AMP payment under an id of its own, not the invoice's
	// hash, and the hash is how the guard follows a payment.
	for bit := range pr.GetFeatures() {
		if bit == 30 || bit == 31 {
			return refused("guard: AMP invoices are not paid")
		}
	}
	if pr.GetNumMsat() < 0 || pr.GetNumMsat() > maxMsat {
		return refused("guard: invoice amount is out of range")
	}
	expiry := pr.GetExpiry()
	if expiry <= 0 {
		expiry = 3600
	}
	if ts := pr.GetTimestamp(); ts > 0 && time.Now().After(time.Unix(ts+expiry, 0)) {
		return refused("guard: the invoice has expired")
	}
	amount := pr.GetNumMsat()
	if amount == 0 {
		amount = req.AmtMsat
	} else if req.AmtMsat != 0 {
		return refused("guard: an amount may only be given for an invoice without one")
	}
	if amount <= 0 {
		return refused("guard: payment amount is unknown")
	}
	total := amount + req.FeeLimitMsat
	if total <= 0 || total < amount || total > maxMsat {
		return refused("guard: payment total is out of range")
	}

	// One payment per hash. A second request for one the guard is making,
	// or has made, is answered with that payment and starts nothing.
	g.stateMu.Lock()
	held, answer := g.heldLocked(hash)
	g.stateMu.Unlock()
	if held != nil {
		return g.await(ctx, held)
	}
	if answer != nil {
		return *answer
	}
	// LND's record of this hash as it stands before the guard asks. If it
	// is in flight or paid, LND would refuse the payment; the guard does,
	// without reserving. Otherwise there is none, or one that failed, and
	// its mark is how the guard will know afterwards whether the record it
	// is shown is of the payment it asked for.
	u, err := g.lndRecord(ctx, conn, hash)
	switch {
	case status.Code(err) == codes.NotFound:
	case err != nil:
		return refused("guard: cannot ask LND about this invoice")
	case u.GetStatus() != lnrpc.Payment_FAILED:
		return refused("guard: this node has already paid, or is paying, this invoice")
	}
	before := markOf(u)

	now := time.Now()
	g.stateMu.Lock()
	if held, answer := g.heldLocked(hash); held != nil {
		g.stateMu.Unlock()
		return g.await(ctx, held)
	} else if answer != nil {
		g.stateMu.Unlock()
		return *answer
	}
	if !g.state.SendingEnabled {
		g.stateMu.Unlock()
		return refused("guard: sending is disabled")
	}
	if g.state.MaxPaymentMsat <= 0 || g.state.Max24hMsat <= 0 {
		g.stateMu.Unlock()
		return refused("guard: spending caps are zero")
	}
	if total > g.state.MaxPaymentMsat {
		g.stateMu.Unlock()
		return refused(fmt.Sprintf("guard: payment of %d msat (with fee limit) exceeds the per-payment cap of %d msat", total, g.state.MaxPaymentMsat))
	}
	if n := g.inFlightLocked(); n >= g.maxPaymentsInFlightLocked() {
		g.stateMu.Unlock()
		return refused(fmt.Sprintf("guard: %d payments are in flight already", n))
	}
	used := g.spentLocked(now) + g.reservedLocked()
	if used+total > g.state.Max24hMsat {
		g.stateMu.Unlock()
		return refused(fmt.Sprintf("guard: payment of %d msat would exceed the 24-hour cap (%d of %d msat already used)", total, used, g.state.Max24hMsat))
	}
	p := &payment{hash: hash, msat: total, at: now, live: true, before: before, done: make(chan struct{})}
	g.payments[hash] = p
	delete(g.state.Outcomes, hash) // a new attempt at an invoice that failed before
	if err := g.saveStateLocked(); err != nil {
		// A reservation that cannot be written down could be forgotten by a
		// restart while the payment is in flight: refuse rather than risk it.
		delete(g.payments, hash)
		g.stateMu.Unlock()
		g.log.Error("guard: cannot persist reservation", "err", err)
		return refused("guard: cannot record the payment; refusing it")
	}
	g.stateMu.Unlock()
	g.log.Info("guard: payment reserved", "msat", total, "hash", hash)

	send := &routerrpc.SendPaymentRequest{PaymentRequest: bolt11, FeeLimitMsat: req.FeeLimitMsat, TimeoutSeconds: payTimeoutSeconds, NoInflightUpdates: true}
	if pr.GetNumMsat() == 0 {
		send.AmtMsat = amount
	}
	go g.runPayment(p, conn, send)
	return g.await(ctx, p)
}

// heldLocked is what the guard already has under a hash: a payment it is
// making (held), or an answer that needs no payment.
func (g *Guard) heldLocked(hash string) (held *payment, answer *PayResult) {
	if p, ok := g.payments[hash]; ok {
		if p.released {
			r := refused("guard: the operator released an earlier payment of this invoice, and the node has not finished with it")
			return nil, &r
		}
		return p, nil
	}
	if o, ok := g.state.Outcomes[hash]; ok && o.Result.Status == PaySucceeded && !o.Vouched {
		return nil, &o.Result
	}
	return nil, nil
}

// Payment answers for a payment the guard made, and for no other. Where it
// has nothing to say, it says since when it would have: of a payment begun
// after that, "unknown" means the guard never made it.
func (g *Guard) Payment(hash string) PayResult {
	hash = strings.ToLower(strings.TrimSpace(hash))
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if p, ok := g.payments[hash]; ok && !p.released {
		return PayResult{Status: PayInFlight, PaymentHash: hash}
	}
	if o, ok := g.state.Outcomes[hash]; ok {
		return o.Result
	}
	since := g.recordSinceLocked(time.Now())
	return PayResult{Status: PayUnknown, PaymentHash: hash, RecordSince: &since}
}

// recordSinceLocked is where the guard's record of the payments it made
// begins: when this guard first ran, or the end of what it has since let go
// of, by age or by number, whichever is latest.
func (g *Guard) recordSinceLocked(now time.Time) time.Time {
	since := g.state.Since
	for _, t := range []time.Time{g.state.Forgot, now.Add(outcomeMargin - outcomeKept)} {
		if t.After(since) {
			since = t
		}
	}
	return since.UTC()
}

func (g *Guard) sendingOn() (bool, string) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if !g.state.SendingEnabled {
		return false, "guard: sending is disabled"
	}
	return true, ""
}

// await is the caller's view of a payment: its result if it ends within
// the wait in force, "in flight" otherwise.
func (g *Guard) await(ctx context.Context, p *payment) PayResult {
	t := time.NewTimer(g.payWait())
	defer t.Stop()
	select {
	case <-p.done:
		return p.result
	case <-t.C:
	case <-ctx.Done():
	}
	return PayResult{Status: PayInFlight, PaymentHash: p.hash}
}

// runPayment makes the call and owns the payment until LND gives a verdict
// or the stream breaks without one.
func (g *Guard) runPayment(p *payment, conn *lndgrpc.Conn, send *routerrpc.SendPaymentRequest) {
	ctx := g.lifetime()
	stream, err := conn.Router.SendPaymentV2(ctx, send)
	for err == nil {
		var u *lnrpc.Payment
		if u, err = stream.Recv(); err != nil {
			break
		}
		switch u.GetStatus() {
		case lnrpc.Payment_SUCCEEDED:
			g.endPayment(p, PayResult{Status: PaySucceeded, PaymentHash: p.hash, Preimage: u.GetPaymentPreimage(), ValueMsat: u.GetValueMsat(), FeeMsat: u.GetFeeMsat()})
			return
		case lnrpc.Payment_FAILED:
			g.endPayment(p, PayResult{Status: PayFailed, PaymentHash: p.hash, Reason: u.GetFailureReason().String()})
			return
		}
	}
	if ctx.Err() != nil {
		return // the guard is stopping; the reservation is on disk
	}
	switch status.Code(err) {
	case codes.AlreadyExists, codes.Unknown, codes.InvalidArgument, codes.FailedPrecondition:
		// What LND's handler says when it will not begin a payment. The
		// error is not taken at its word, whatever it is and wherever it
		// came from: the payment is released only when LND's record,
		// asked for now and again LookupAfter later, shows nothing of it.
		g.stateMu.Lock()
		p.live, p.decisive, p.why = false, true, status.Convert(err).Message()
		g.stateMu.Unlock()
		g.log.Info("guard: LND answered a payment with an error; asking for its record", "hash", p.hash, "err", err)
		if g.adminRefused(conn, err) {
			// Nothing asked over this connection will be answered. The
			// payment stays reserved until LND, asked with a macaroon it
			// accepts, shows what became of it.
			return
		}
		g.resolvePayment(ctx, conn, p, status.Convert(err).Message())
		return
	}
	// The stream broke, or ended without a verdict. The payment may be in
	// flight: it stays reserved, and LND's record decides.
	g.stateMu.Lock()
	p.live = false
	g.stateMu.Unlock()
	g.log.Warn("guard: lost the stream of a payment; it stays reserved until LND says how it ended", "hash", p.hash, "err", err)
}

// endPayment settles p: a success goes into the ledger for what was paid,
// anything else gives its reservation back. It does nothing unless p is
// still the payment filed under its hash, or if the guard is stopping.
func (g *Guard) endPayment(p *payment, res PayResult) { g.finishPayment(p, res, false) }

// shelvePayment is for a payment the guard holds, is not following, and LND
// shows no record of that could be its own: one an earlier version wrote
// down, or one of the guard's own whose call ended without an answer from
// LND. It may never have begun. It may also have been made, and its record
// deleted from LND since. Nothing says which, so the guard does not say:
// what was held for it stays counted as spent, in the ledger at the time
// written down, where it ages out of the window like any spend; and the
// payment is remembered as unresolved, which leaves it pending wherever it
// was asked for until the operator decides (release.go).
func (g *Guard) shelvePayment(p *payment) {
	g.finishPayment(p, PayResult{Status: PayUnresolved, PaymentHash: p.hash, Reason: "the node has no record of this payment that could be its own"}, true)
}

func (g *Guard) finishPayment(p *payment, res PayResult, shelve bool) {
	if g.lifetime().Err() != nil {
		return
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if g.payments[p.hash] != p {
		return
	}
	delete(g.payments, p.hash)
	delete(g.quiet, p.hash)
	now := time.Now().UTC()
	switch {
	case shelve:
		g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: p.at, Msat: p.msat, Hash: p.hash, Unresolved: true})
		g.setOutcomeLocked(p.hash, now, res)
		o := g.state.Outcomes[p.hash]
		o.HeldMsat = p.msat
		g.state.Outcomes[p.hash] = o
	case res.Status == PaySucceeded:
		msat := res.ValueMsat + res.FeeMsat
		if msat <= 0 {
			msat = max(p.msat, p.was, 1)
		}
		at := now
		if p.booked && !p.released {
			at = p.at // it has been counted since then
		}
		g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: at, Msat: msat, Hash: p.hash})
		if p.released {
			// Its reservation was given up, and whoever asked for it has
			// been told it failed. What was spent is counted all the same.
			g.log.Error("guard: a payment released by the operator has succeeded; it is booked as spent", "hash", p.hash, "msat", msat)
			g.paidAfterRelease = &ReleaseOutcome{PaymentHash: p.hash, At: now, Released: true, Result: fmt.Sprintf("Your node has paid a payment that was released: %d msat. It is counted against the 24-hour cap from now. The identity it was made for was given its amount back when it was released, and keeps it.", msat)}
		}
		g.setOutcomeLocked(p.hash, now, res)
	case p.released:
		// Already put down as failed, in the operator's words.
	default:
		g.setOutcomeLocked(p.hash, now, res)
	}
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save state", "err", err)
	}
	g.log.Info("guard: payment ended", "hash", p.hash, "status", res.Status, "reason", res.Reason, "msat", res.ValueMsat+res.FeeMsat)
	p.result = res
	close(p.done)
}

// lndRecord is LND's record of the payment with this hash, as it stands. An
// error with the code NotFound means LND has none.
func (g *Guard) lndRecord(ctx context.Context, conn *lndgrpc.Conn, hash string) (*lnrpc.Payment, error) {
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("not a payment hash")
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := conn.Router.TrackPaymentV2(tctx, &routerrpc.TrackPaymentRequest{PaymentHash: raw})
	if err != nil {
		g.adminRefused(conn, err)
		return nil, err
	}
	u, err := stream.Recv()
	if err != nil {
		g.adminRefused(conn, err)
		return nil, err
	}
	return u, nil
}

// resolvePayment asks LND for the record of a payment the guard is not
// following on its own stream, and settles it if the record says how it
// ended. It reports whether the payment is settled.
//
// Whose record it is shown is the question. LND keeps one record per hash,
// and the one it shows may be of an earlier payment of the same invoice, or
// of one made by something else on the node.
//
//   - A payment the guard made: the record is this payment's unless it is
//     the record that was there before the guard asked, unchanged (p.before).
//     That, and no record at all, mean LND has nothing of this payment. Each
//     is also what LND shows in the moment between taking a request and
//     writing its record, so it is believed only when it is seen twice,
//     LookupAfter apart (absentTwice). No clock is compared with LND's.
//     What follows from it depends on what the guard heard on its own call.
//     If LND answered with an error, it refused, and the reservation is
//     given back. If the call ended with no answer, or the guard was
//     restarted, LND may have made the payment and lost its record since:
//     the guard does not guess (shelvePayment).
//   - A payment an earlier version wrote down: there is no mark from before
//     it. The record is its own if it was created by the time written down
//     (carriedMargin); a later one is of some other payment. With none that
//     could be its own, the guard does not guess (shelvePayment).
//   - A payment the operator released: whatever the record says. If the
//     node paid it, it is booked; when the record has ended, or is gone, the
//     watch is over.
func (g *Guard) resolvePayment(ctx context.Context, conn *lndgrpc.Conn, p *payment, why string) bool {
	u, err := g.lndRecord(ctx, conn, p.hash)
	notFound := status.Code(err) == codes.NotFound
	if err != nil && !notFound {
		g.log.Warn("guard: cannot look up a payment; it stays reserved", "hash", p.hash, "err", err)
		return false
	}
	g.stateMu.Lock()
	released, carried, decisive, before := p.released, p.carried, p.decisive, p.before
	g.stateMu.Unlock()
	st := u.GetStatus()
	succeeded := PayResult{Status: PaySucceeded, PaymentHash: p.hash, Preimage: u.GetPaymentPreimage(), ValueMsat: u.GetValueMsat(), FeeMsat: u.GetFeeMsat()}
	failed := PayResult{Status: PayFailed, PaymentHash: p.hash, Reason: u.GetFailureReason().String()}
	switch {
	case released:
		switch {
		case notFound:
			// LND has finished with it and its record is gone: there is
			// nothing left to watch for.
			if !g.absentTwice(ctx, p) {
				return false
			}
			g.endPayment(p, failed)
		case st == lnrpc.Payment_SUCCEEDED:
			g.endPayment(p, succeeded)
		case st == lnrpc.Payment_FAILED:
			g.endPayment(p, failed)
		default:
			return false
		}
	case carried:
		later := !notFound && u.GetCreationTimeNs() > 0 && time.Unix(0, u.GetCreationTimeNs()).After(p.at.Add(carriedMargin))
		switch {
		case later:
			g.log.Warn("guard: the node's record of a payment from before the update is of a later payment; it stays counted as it was, for the operator", "hash", p.hash)
			g.shelvePayment(p)
		case notFound:
			if !g.absentTwice(ctx, p) {
				return false
			}
			g.log.Warn("guard: the node has no record of a payment from before the update; it stays counted as it was, for the operator", "hash", p.hash)
			g.shelvePayment(p)
		case st == lnrpc.Payment_SUCCEEDED:
			g.endPayment(p, succeeded)
		case st == lnrpc.Payment_FAILED:
			g.endPayment(p, failed)
		default:
			g.present(p, u)
			return false
		}
	case notFound || (st == lnrpc.Payment_FAILED && markOf(u) == before):
		if !g.absentTwice(ctx, p) {
			return false
		}
		if !decisive {
			// The guard's call ended without a word from LND, or this
			// process never saw it end. A payment that never reached LND
			// looks like this. So does one LND made whose record has been
			// deleted since, and the guard cannot tell them apart.
			g.log.Warn("guard: the node has no record of a payment the guard may have asked for; it stays counted as spent, for the operator", "hash", p.hash, "msat", p.msat)
			g.shelvePayment(p)
			break
		}
		// LND answered the guard's call with an error, and has nothing of
		// the payment now or a minute later: it refused to begin.
		res := PayResult{Status: PayRefused, PaymentHash: p.hash, Reason: "the node refused this payment"}
		if why != "" {
			res.Reason = why
		}
		g.endPayment(p, res)
	case st == lnrpc.Payment_SUCCEEDED:
		g.endPayment(p, succeeded)
	case st == lnrpc.Payment_FAILED:
		g.endPayment(p, failed)
	default:
		g.present(p, u)
		return false // in flight
	}
	return true
}

// absentTwice notes that LND has just been seen to have nothing of p, and
// reports whether it was seen so before, LookupAfter ago or more, with
// nothing of p seen in between. The first time, it arranges for LND to be
// asked again when that time is up. The time is this process's own: a
// restart begins again, and a step of the clock changes nothing.
func (g *Guard) absentTwice(ctx context.Context, p *payment) bool {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if p.absentAt.IsZero() {
		p.absentAt = time.Now()
		time.AfterFunc(g.cfg.LookupAfter, func() {
			g.stateMu.Lock()
			held, why := g.payments[p.hash] == p, p.why
			g.stateMu.Unlock()
			if !held || ctx.Err() != nil || g.lifetime().Err() != nil {
				return
			}
			if conn, err := g.lndConn(ctx); err == nil {
				g.resolvePayment(ctx, conn, p, why)
			}
		})
		return false
	}
	return time.Since(p.absentAt) >= g.cfg.LookupAfter
}

// present notes that LND has a record of p that is not ended: whatever was
// seen of its absence before no longer counts. And it keeps the record's
// mark, for the operator (quietFor).
func (g *Guard) present(p *payment, u *lnrpc.Payment) {
	g.stateMu.Lock()
	p.absentAt = time.Time{}
	g.stateMu.Unlock()
	g.quietFor(p.hash, u)
}

// resolvePayments asks about every payment no stream of this process is
// following.
func (g *Guard) resolvePayments(ctx context.Context) {
	g.stateMu.Lock()
	var ask []*payment
	for _, p := range g.payments {
		if !p.live {
			ask = append(ask, p)
		}
	}
	g.stateMu.Unlock()
	if len(ask) == 0 {
		return
	}
	conn, err := g.lndConn(ctx)
	if err != nil {
		g.log.Warn("guard: cannot reach LND to ask about payments; they stay reserved", "err", err)
		return
	}
	for _, p := range ask {
		g.resolvePayment(ctx, conn, p, "")
	}
}

// runPayments asks about unfollowed payments now and every LookupEvery.
func (g *Guard) runPayments(ctx context.Context) {
	t := time.NewTicker(g.cfg.LookupEvery)
	defer t.Stop()
	for {
		g.resolvePayments(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// lndConn is the guard's own connection to LND, for the payments it makes.
// It is dialed once; the gRPC library reconnects it as needed.
func (g *Guard) lndConn(ctx context.Context) (*lndgrpc.Conn, error) {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if g.conn != nil {
		return g.conn, nil
	}
	if g.cfg.LNDGRPCAddress == "" {
		return nil, errors.New("no LND gRPC address")
	}
	adminHex, err := g.adminMacaroon()
	if err != nil {
		return nil, err
	}
	conn, err := lndgrpc.Dial(ctx, g.cfg.LNDGRPCAddress, g.cfg.LNDCAFile, adminHex)
	if err != nil {
		return nil, err
	}
	g.conn = conn
	return conn, nil
}

// adminRefused reports whether err is LND's macaroon check refusing the
// guard on conn, and if so drops that connection and wakes the renewal pass.
// The macaroon is the admin macaroon: LND has rotated its root keys. The
// renewal pass is where that is dealt with (adminRejected); the next
// connection is dialed with whatever macaroon the guard has by then.
func (g *Guard) adminRefused(conn *lndgrpc.Conn, err error) bool {
	if !refusedOverGRPC(err) {
		return false
	}
	g.connMu.Lock()
	dropped := g.conn == conn
	if dropped {
		g.conn = nil
	}
	g.connMu.Unlock()
	if dropped {
		_ = conn.Close()
	}
	select {
	case g.kick <- struct{}{}:
	default:
	}
	return true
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

// lifetime is the context the guard's own work runs under: Run's, or one
// that never ends when Run has not been called (tests).
func (g *Guard) lifetime() context.Context {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if g.life == nil {
		return context.Background()
	}
	return g.life
}

// setOutcomeLocked records how a payment ended.
func (g *Guard) setOutcomeLocked(hash string, at time.Time, res PayResult) {
	if g.state.Outcomes == nil {
		g.state.Outcomes = map[string]Outcome{}
	}
	g.state.Outcomes[hash] = Outcome{At: at, Result: res}
}

// pruneOutcomesLocked drops what the guard no longer answers for: outcomes
// older than outcomeKept, and, past maxOutcomes, the oldest of those that
// did not succeed and then the oldest of those that did. Whatever goes by
// number moves the beginning of the guard's record up to it (Forgot).
func (g *Guard) pruneOutcomesLocked(now time.Time) {
	m := g.state.Outcomes
	for h, o := range m {
		if now.Sub(o.At) > outcomeKept {
			delete(m, h)
			// Whatever the clock says later, the record does not begin
			// before something that has been let go of.
			if o.At.After(g.state.Forgot) && !o.At.After(now) {
				g.state.Forgot = o.At
			}
		}
	}
	over := len(m) - maxOutcomes
	if over <= 0 {
		return
	}
	type kept struct {
		hash string
		o    Outcome
	}
	all := make([]kept, 0, len(m))
	for h, o := range m {
		all = append(all, kept{h, o})
	}
	sort.Slice(all, func(i, j int) bool {
		if a, b := all[i].o.Result.Status == PaySucceeded, all[j].o.Result.Status == PaySucceeded; a != b {
			return b
		}
		return all[i].o.At.Before(all[j].o.At)
	})
	for _, k := range all[:over] {
		delete(m, k.hash)
		if k.o.At.After(g.state.Forgot) {
			g.state.Forgot = k.o.At
		}
	}
	g.log.Info("guard: more payments remembered than the guard keeps; the oldest were let go", "dropped", over, "kept", maxOutcomes, "record_since", g.state.Forgot)
}
