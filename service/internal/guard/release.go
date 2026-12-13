package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	lnrpc "github.com/Start9-Community/lightning-identity-startos/service/internal/lndrpc"
)

// A payment LND never finishes, and a payment the guard has no record of.
//
// The guard holds a payment's reservation until LND says how the payment
// ended, with no timer. LND can leave a payment's record "in flight" for
// good (a restart at the wrong moment, with no HTLC behind the record), and
// the reservation would then count against the 24-hour cap for good. And
// core can hold a payment as pending that the guard cannot answer for: one
// from before the guard's record begins (recordSinceLocked), or one an
// earlier version wrote down that LND shows no record of (shelvePayment).
//
// Neither is the guard's to guess, and neither may be settled by anything
// core can reach: giving a reservation up lets more be spent, and saying how
// a payment ended moves an identity's balance. So it is the operator's, by a
// StartOS action that writes a request into the guard's own directory, like
// an authorization. The guard asks LND for its record of the payment and
// does what the record allows:
//
//   - succeeded: booked as spent. Nothing is released.
//   - failed: released, and remembered as failed.
//   - no record, of a payment the guard holds: nothing. The guard settles
//     that itself, when it has seen it twice (resolvePayment).
//   - no record, of a payment the guard does not hold: remembered as failed.
//   - not ended, with an HTLC out: refused. The money may still leave; the
//     HTLC has to resolve first, and when it does LND gives a verdict.
//   - not ended, with no HTLC out: released on the operator's word, and
//     remembered as failed, but only when the payment is old enough
//     (ReleaseAfter; ReleaseAfterLong where LND may go on trying for longer
//     than the guard knows) and its record has been watched for ReleaseQuiet
//     without anything being sent under it (quietFor). One reading of a
//     record with no HTLC out says nothing about the next moment.
//
// A payment released while its record had not ended is still watched
// (payment.released): it holds nothing against the cap, and if LND pays it
// after all it is booked as spent then, and the operator is told.
//
// Whatever is done is logged, and the last result is in the status for the
// System page. If LND cannot be asked, nothing is done and the request waits
// until it can, or expires.

// Release is what the StartOS action writes into the guard directory.
type Release struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	PaymentHash string    `json:"payment_hash"`
}

// ReleaseOutcome is what became of a release request.
type ReleaseOutcome struct {
	PaymentHash string    `json:"payment_hash"`
	At          time.Time `json:"at"`
	// Released: a reservation was given up, or a payment the guard had no
	// record of was put down as failed.
	Released bool   `json:"released"`
	Result   string `json:"result"`
}

const releaseFile = "release.json"

// What a payment whose record has not ended must be before the operator may
// release it. Vars so tests need not wait them out.
var (
	// ReleaseAfter is how old a payment the guard made must be. LND looks
	// for a route for payTimeoutSeconds and may send an HTLC at any moment
	// of that.
	ReleaseAfter = 10 * time.Minute
	// ReleaseAfterLong is how old any other must be: one LND has not made a
	// first attempt at ("initiated"), which is not where a payment should
	// be found minutes after it was asked for; and one this guard did not
	// make, for which an earlier version let the caller say how long LND
	// may go on trying.
	ReleaseAfterLong = 24 * time.Hour
	// ReleaseQuiet is how long the guard must itself have seen the record
	// stand as it stands, with no HTLC out and no new attempt.
	ReleaseQuiet = 10 * time.Minute
)

// maxReleased is how many released payments are watched at once.
const maxReleased = 64

// quiet is one observation of a record that has not ended: its mark, and
// since when this process has seen it with that mark and no HTLC out.
type quiet struct {
	mark  mark
	since time.Time
}

// quietFor notes LND's record of a payment that has not ended and reports
// for how long this process has seen it as it now is, with no HTLC out. A
// new attempt, a change of state, or an HTLC out begins the count again.
func (g *Guard) quietFor(hash string, u *lnrpc.Payment) time.Duration {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if htlcsOut(u) > 0 {
		delete(g.quiet, hash)
		return 0
	}
	m := markOf(u)
	if q := g.quiet[hash]; q != nil && q.mark == m {
		return time.Since(q.since)
	}
	if len(g.quiet) >= 4*MaxPaymentsInFlight {
		for h := range g.quiet {
			if g.payments[h] == nil {
				delete(g.quiet, h)
			}
		}
	}
	g.quiet[hash] = &quiet{mark: m, since: time.Now()}
	return 0
}

func (g *Guard) releasePath() string { return filepath.Join(g.cfg.StateDir, releaseFile) }

// applyRelease consumes guard/release.json if it is fresh and unseen.
func (g *Guard) applyRelease(ctx context.Context) {
	raw, err := os.ReadFile(g.releasePath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		g.fail(fmt.Errorf("read release request: %w", err))
		return
	}
	var r Release
	if err := json.Unmarshal(raw, &r); err != nil {
		g.fail(fmt.Errorf("release request is not valid JSON; ignoring it: %w", err))
		_ = os.Remove(g.releasePath())
		return
	}
	now := time.Now()
	g.stateMu.Lock()
	seen := false
	for _, id := range g.state.Applied {
		seen = seen || id == r.ID
	}
	g.stateMu.Unlock()
	if seen || r.ID == "" || now.After(r.ExpiresAt) {
		if !seen {
			g.log.Warn("guard: release request ignored", "id", r.ID, "expired", now.After(r.ExpiresAt))
		}
		_ = os.Remove(g.releasePath())
		return
	}
	hash := strings.ToLower(strings.TrimSpace(r.PaymentHash))
	if !isPaymentHash(hash) {
		g.releaseDone(r, hash, false, "That is not a payment hash (64 hex characters).")
		return
	}

	// LND's record first: nothing is decided without it.
	conn, err := g.lndConn(ctx)
	var u *lnrpc.Payment
	if err == nil {
		u, err = g.lndRecord(ctx, conn, hash)
	}
	notFound := status.Code(err) == codes.NotFound
	if err != nil && !notFound {
		if g.releaseWaiting != r.ID {
			g.releaseWaiting = r.ID
			g.log.Warn("guard: cannot ask LND about a payment the operator wants released; the request waits", "hash", hash, "err", err)
		}
		return
	}

	g.stateMu.Lock()
	p := g.payments[hash]
	out, ended := g.state.Outcomes[hash]
	var held, watched, carried bool
	var at time.Time
	if p != nil {
		held, watched, carried, at = !p.released, p.released, p.carried, p.at
	}
	nReleased := len(g.payments) - g.inFlightLocked()
	g.stateMu.Unlock()
	failed := func(reason string) PayResult { return PayResult{Status: PayFailed, PaymentHash: hash, Reason: reason} }
	st := u.GetStatus()
	switch {
	case watched:
		g.releaseDone(r, hash, false, "This payment was released before. The guard is still watching your node's record of it, and will count it as spent if your node pays it.")
	case !held && ended && out.Result.Status != PayUnresolved:
		g.releaseDone(r, hash, false, "The guard already has this payment as "+out.Result.Status+". There was nothing to release.")
	case notFound && held:
		g.releaseDone(r, hash, false, "Your node has no record of this payment. The guard does not take that from one look: it asks again a minute later, and then settles the payment by itself. There is nothing to release.")
	case notFound && ended:
		// One the guard could not account for. The operator's word settles
		// it for whoever asked; what the guard counted for it stays counted.
		g.rememberOutcome(hash, failed("put down as failed by the operator: the node has no record of this payment"))
		g.releaseDone(r, hash, true, "Your node has no record of this payment. It is put down as failed on your word, and its amount goes back to the identity. What the guard counted for it against the 24-hour cap stays counted until it is a day old.")
	case notFound:
		g.rememberOutcome(hash, failed("put down as failed by the operator: the node has no record of this payment"))
		g.releaseDone(r, hash, true, "Your node has no record of this payment, and the guard was holding nothing for it. It is put down as failed.")
	case st == lnrpc.Payment_SUCCEEDED:
		res := PayResult{Status: PaySucceeded, PaymentHash: hash, ValueMsat: u.GetValueMsat(), FeeMsat: u.GetFeeMsat()}
		if held {
			// A payment the guard followed: its proof goes to whoever asked
			// for it. Of any other payment the guard says how it ended and
			// what it cost, and keeps the proof to itself: nothing shows
			// that the payment was this service's.
			res.Preimage = u.GetPaymentPreimage()
			g.endPayment(p, res)
		} else {
			g.rememberOutcome(hash, res)
		}
		g.releaseDone(r, hash, false, "Your node's record says this payment succeeded. It is booked as spent; nothing was released.")
	case st == lnrpc.Payment_FAILED:
		if held {
			g.endPayment(p, failed(u.GetFailureReason().String()))
		} else {
			g.rememberOutcome(hash, failed(u.GetFailureReason().String()))
		}
		if ended {
			// One the guard could not account for: the record now shown
			// may be of another attempt at the invoice.
			g.releaseDone(r, hash, true, "Your node's record under this payment hash says failed. The payment is put down as failed, and its amount goes back to the identity. What the guard counted for it against the 24-hour cap stays counted until it is a day old.")
			return
		}
		g.releaseDone(r, hash, true, "Your node's record says this payment failed. It is released.")
	default:
		// Not ended. How long it must have been so depends on whether the
		// guard knows how long LND will go on trying.
		need, state := ReleaseAfter, "in flight"
		if !held {
			need = ReleaseAfterLong
		}
		if st != lnrpc.Payment_IN_FLIGHT {
			need, state = ReleaseAfterLong, "waiting for its first attempt"
		}
		if !held {
			at = time.Unix(0, u.GetCreationTimeNs())
		}
		quietFor := g.quietFor(hash, u)
		age := time.Since(at)
		switch n := htlcsOut(u); {
		case held && carried:
			g.releaseDone(r, hash, false, "This payment is from before the update, and your node has not finished with it. The version that let it through let the app that asked for it say how long your node may go on trying, so no age makes it safe to release. It stays counted until your node's record of it ends, and is then settled by itself.")
		case n > 0:
			g.releaseDone(r, hash, false, fmt.Sprintf("Your node has %d HTLC(s) of this payment out, so the money may still leave. It cannot be released until they resolve, and when they do the payment ends by itself.", n))
		case !held && u.GetCreationTimeNs() <= 0:
			g.releaseDone(r, hash, false, "Your node's record of this payment does not say when it was made, so the guard cannot tell how long it has stood. It cannot be released.")
		case age < need:
			g.releaseDone(r, hash, false, fmt.Sprintf("Your node's record says this payment is %s, with no HTLC out, and it is %s old. Such a payment is released only after %s: until then your node may still send it.", state, age.Round(time.Second), need))
		case quietFor < ReleaseQuiet:
			g.releaseDone(r, hash, false, fmt.Sprintf("Your node's record says this payment is %s, with no HTLC out. The guard has seen it so for %s, and releases it only after watching it for %s without anything being sent. Ask again after %s.", state, quietFor.Round(time.Second), ReleaseQuiet, time.Now().Add(ReleaseQuiet-quietFor).UTC().Format("15:04 UTC")))
		case nReleased >= maxReleased:
			g.releaseDone(r, hash, false, fmt.Sprintf("%d released payments are still being watched. No more are released until your node has finished with some of them.", nReleased))
		default:
			g.release(p, hash, at, failed("released by the operator: the node left this payment "+state+" with no HTLC out"))
			g.releaseDone(r, hash, true, "Your node's record says this payment is "+state+", with no HTLC out, and nothing has been sent under it while the guard watched. It is released on your word, and put down as failed. The guard goes on watching it: if your node pays it after all, it is counted as spent then.")
		}
	}
}

// release gives up what is held for a payment whose record has not ended,
// puts it down as failed, and keeps it to be watched. p is the payment if
// the guard holds one.
func (g *Guard) release(p *payment, hash string, at time.Time, res PayResult) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if p == nil || g.payments[hash] != p {
		if g.payments[hash] != nil {
			return
		}
		p = &payment{hash: hash, at: at, carried: true, done: make(chan struct{})}
		g.payments[hash] = p
	}
	p.released, p.was, p.msat = true, max(p.was, p.msat), 0
	g.setOutcomeLocked(hash, time.Now().UTC(), res)
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save state", "err", err)
	}
}

// htlcsOut counts the HTLCs of a payment that have left and not come back:
// in flight, or settled.
func htlcsOut(u *lnrpc.Payment) (n int) {
	for _, h := range u.GetHtlcs() {
		if h.GetStatus() != lnrpc.HTLCAttempt_FAILED {
			n++
		}
	}
	return n
}

// rememberOutcome records how a payment ended that the guard was not
// holding: one from before its record begins, vouched for by the operator.
// A success is counted as spent from now, unless the ledger has the payment
// already (an earlier version's entry, kept as it was).
func (g *Guard) rememberOutcome(hash string, res PayResult) {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	now := time.Now().UTC()
	if res.Status == PaySucceeded {
		counted := false
		for _, e := range g.state.Ledger {
			counted = counted || strings.EqualFold(e.Hash, hash)
		}
		if !counted {
			g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: now, Msat: max(res.ValueMsat+res.FeeMsat, 1), Hash: hash})
		}
	}
	g.setOutcomeLocked(hash, now, res)
	o := g.state.Outcomes[hash]
	o.Vouched = true
	g.state.Outcomes[hash] = o
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save state", "err", err)
	}
}

// releaseDone marks the request consumed and publishes what became of it.
func (g *Guard) releaseDone(r Release, hash string, released bool, result string) {
	g.stateMu.Lock()
	g.state.Applied = append(g.state.Applied, r.ID)
	if len(g.state.Applied) > 64 {
		g.state.Applied = g.state.Applied[len(g.state.Applied)-64:]
	}
	if err := g.saveStateLocked(); err != nil {
		g.log.Error("guard: save state", "err", err)
	}
	g.stateMu.Unlock()
	_ = os.Remove(g.releasePath())
	g.log.Warn("guard: the operator asked for a payment to be released", "id", r.ID, "hash", hash, "released", released, "result", result)
	g.update(func(s *Status) {
		s.LastRelease = &ReleaseOutcome{PaymentHash: hash, At: time.Now().UTC(), Released: released, Result: result}
	})
	g.refreshSpendStatus()
}
