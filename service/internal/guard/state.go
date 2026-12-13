package guard

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// State is the guard's persisted policy and its books: the latch, the two
// caps, the ledger that backs the rolling window, and the payments it is
// making. It lives in
// the guard-only directory, so nothing reachable from the network can write
// it; only the guard (lowering) and the StartOS action (raising, enabling)
// change it.
type State struct {
	SendingEnabled bool  `json:"sending_enabled"`
	MaxPaymentMsat int64 `json:"max_payment_msat"`
	Max24hMsat     int64 `json:"max_24h_msat"`
	// The two limits the operator set with the caps; zero is the default.
	PayWaitSeconds      int `json:"pay_wait_seconds,omitempty"`
	MaxPaymentsInFlight int `json:"max_payments_in_flight,omitempty"`
	// Committed spends (amount + fee) inside the rolling window.
	Ledger []LedgerEntry `json:"ledger"`
	// Payments the guard is making and has not seen the end of (pay.go).
	// They count against the window exactly like committed spends, and are
	// persisted so a guard restart cannot forget money that is still in
	// flight. Outcomes is how those it has made ended, by payment hash.
	Payments []SavedReservation `json:"payments,omitempty"`
	// Since is when this guard's record of the payments it made begins:
	// the first start of a version that makes them, or of a guard with no
	// state. Of a payment older than this, "the guard has no record of it"
	// says nothing about whether it was made.
	Since    time.Time          `json:"payments_since"`
	Outcomes map[string]Outcome `json:"outcomes,omitempty"`
	// Forgot is the time of the latest outcome let go of because there were
	// too many (pruneOutcomesLocked). The guard's record of the payments it
	// made begins no earlier than this.
	Forgot time.Time `json:"outcomes_since,omitzero"`
	// Reservations is where versions before 0.2.0:0 kept the payments they
	// had let through. Read once, at the first start after the update, and
	// carried over into Payments; never written again.
	Reservations []SavedReservation `json:"reservations,omitempty"`
	// Layout is which version's books these are: absent in a file written
	// before 0.2.0:0, stateLayout from then on. What an earlier version left
	// is taken over when the file is first read, and only then.
	Layout int `json:"layout,omitempty"`
	// Ids of authorizations already consumed, so a replayed file is inert.
	Applied   []string  `json:"applied_authorizations"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SavedReservation is one unresolved payment as written to disk. The fields
// after Hash are the payment's fields of those names (pay.go).
type SavedReservation struct {
	At       time.Time `json:"at"`
	Msat     int64     `json:"msat"`
	Hash     string    `json:"hash"`
	Carried  bool      `json:"carried,omitempty"`
	Booked   bool      `json:"booked,omitempty"`
	Released bool      `json:"released,omitempty"`
	Was      int64     `json:"was_msat,omitempty"`
	Before   *mark     `json:"before,omitempty"`
}

// stateLayout is the layout of the books a guard that makes payments keeps.
const stateLayout = 2

// LedgerEntry is one committed spend.
type LedgerEntry struct {
	At   time.Time `json:"at"`
	Msat int64     `json:"msat"`
	Hash string    `json:"payment_hash,omitempty"`
	// Unresolved: counted as spent because nothing shows that it was not
	// (shelvePayment), not because LND said it was paid.
	Unresolved bool `json:"unresolved,omitempty"`
}

// Authorization is what the StartOS action writes into the guard directory.
// Its authority comes from where it sits — a directory only the guard and the
// package runtime can reach — not from a signature.
type Authorization struct {
	ID             string    `json:"id"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Enabled        bool      `json:"enabled"`
	MaxPaymentMsat int64     `json:"max_payment_msat"`
	Max24hMsat     int64     `json:"max_24h_msat"`
	// The two limits (pay.go). Zero, or absent, is the default.
	PayWaitSeconds      int `json:"pay_wait_seconds,omitempty"`
	MaxPaymentsInFlight int `json:"max_payments_in_flight,omitempty"`
}

const (
	stateFile         = "state.json"
	authorizationFile = "authorization.json"
	window            = 24 * time.Hour
)

func (g *Guard) statePath() string { return filepath.Join(g.cfg.StateDir, stateFile) }
func (g *Guard) authPath() string  { return filepath.Join(g.cfg.StateDir, authorizationFile) }

func (g *Guard) loadState() error {
	raw, err := os.ReadFile(g.statePath())
	if errors.Is(err, os.ErrNotExist) {
		g.state = State{Layout: stateLayout}
		return nil
	}
	if err != nil {
		return err
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("guard state is corrupt: %w", err)
	}
	g.state = st
	// The guard's own payments come back with no stream following them:
	// LND's record of each says how it ended (resolvePayments).
	for _, r := range st.Payments {
		g.restore(r)
	}
	if st.Layout >= stateLayout {
		return nil
	}
	// The file is an earlier version's, read for the first time. Versions
	// before 0.2.0:0 did not make payments; they let core's through. What
	// they held for one is under "reservations", by the number LND gave the
	// request. And what they had booked as spent is in the ledger with its
	// hash: payments that succeeded, and payments still in flight after
	// fifteen minutes, which were booked without waiting for their end.
	// Core may still be waiting to hear of any of these, so each becomes a
	// payment the guard follows by its hash until LND says how it ended;
	// the guard can then answer for it.
	//
	// This is done once. From here on a ledger entry is a spend and nothing
	// else, whatever is or is not written beside it: an entry taken up
	// again at a later start would be given whatever record LND then had
	// of its hash, and a spend that should stand could be undone by a
	// payment made since.
	var old []SavedReservation
	for _, r := range st.Reservations {
		r.Carried = true
		old = append(old, r)
	}
	ledger := g.state.Ledger[:0:0]
	for _, e := range g.state.Ledger {
		if _, ended := g.state.Outcomes[strings.ToLower(e.Hash)]; !ended && e.Msat > 0 && isPaymentHash(e.Hash) {
			old = append(old, SavedReservation{At: e.At, Msat: e.Msat, Hash: e.Hash, Carried: true, Booked: true})
			continue
		}
		ledger = append(ledger, e)
	}
	g.state.Ledger, g.state.Reservations = ledger, nil
	// One payment per hash is followed: the last written down. An earlier
	// entry for the same hash is of an earlier attempt at the invoice; it
	// stays counted, as a spend at its own time.
	sort.SliceStable(old, func(i, j int) bool { return old[i].At.After(old[j].At) })
	for _, r := range old {
		g.restore(r)
	}
	g.state.Layout = stateLayout
	return nil
}

// restore takes up a payment written down by an earlier run. Nothing that
// was held is dropped on the way: where the hash is already followed, and
// where there is no usable hash, which LND could never be asked about, what
// was held is counted as spent from the time written down, and ages out of
// the window like any other spend.
func (g *Guard) restore(r SavedReservation) {
	hash := strings.ToLower(strings.TrimSpace(r.Hash))
	if r.Released && isPaymentHash(hash) && g.payments[hash] == nil {
		g.payments[hash] = &payment{hash: hash, at: r.At, released: true, was: r.Was, carried: r.Carried, done: make(chan struct{})}
		return
	}
	if r.Msat <= 0 {
		return
	}
	if !isPaymentHash(hash) || g.payments[hash] != nil {
		g.state.Ledger = append(g.state.Ledger, LedgerEntry{At: r.At, Msat: min(r.Msat, maxMsat), Hash: r.Hash})
		return
	}
	p := &payment{hash: hash, msat: min(r.Msat, maxMsat), at: r.At, carried: r.Carried, booked: r.Booked, done: make(chan struct{})}
	if r.Before != nil {
		p.before = *r.Before
	}
	g.payments[hash] = p
}

// isPaymentHash reports whether s is 32 bytes of hex.
func isPaymentHash(s string) bool {
	raw, err := hex.DecodeString(strings.TrimSpace(s))
	return err == nil && len(raw) == 32
}

// saveState persists under the state lock (callers hold it).
func (g *Guard) saveStateLocked() error {
	g.state.UpdatedAt = time.Now().UTC()
	g.pruneLedgerLocked(time.Now())
	g.state.Payments = g.state.Payments[:0]
	for _, p := range g.payments {
		r := SavedReservation{At: p.at, Msat: p.msat, Hash: p.hash, Carried: p.carried, Booked: p.booked, Released: p.released, Was: p.was}
		if p.before != (mark{}) {
			before := p.before
			r.Before = &before
		}
		g.state.Payments = append(g.state.Payments, r)
	}
	sort.Slice(g.state.Payments, func(i, j int) bool { return g.state.Payments[i].At.Before(g.state.Payments[j].At) })
	g.pruneOutcomesLocked(time.Now())
	raw, err := json.MarshalIndent(g.state, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(g.statePath(), raw, 0o600)
}

func (g *Guard) pruneLedgerLocked(now time.Time) {
	kept := g.state.Ledger[:0]
	for _, e := range g.state.Ledger {
		if now.Sub(e.At) < window {
			kept = append(kept, e)
		}
	}
	g.state.Ledger = kept
}

// spentLocked is the committed total inside the window.
func (g *Guard) spentLocked(now time.Time) int64 {
	var sum int64
	for _, e := range g.state.Ledger {
		if now.Sub(e.At) < window {
			sum += e.Msat
		}
	}
	return sum
}

// applyAuthorization consumes guard/authorization.json if it is fresh and
// unseen: it is the only path that enables sending or raises a cap.
func (g *Guard) applyAuthorization() {
	raw, err := os.ReadFile(g.authPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		g.fail(fmt.Errorf("read authorization: %w", err))
		return
	}
	var a Authorization
	if err := json.Unmarshal(raw, &a); err != nil {
		g.fail(fmt.Errorf("authorization is not valid JSON; ignoring it: %w", err))
		_ = os.Remove(g.authPath())
		return
	}
	now := time.Now()
	g.stateMu.Lock()
	defer func() {
		g.stateMu.Unlock()
		g.refreshSpendStatus()
	}()
	for _, id := range g.state.Applied {
		if id == a.ID {
			_ = os.Remove(g.authPath())
			return
		}
	}
	if a.ID == "" || now.After(a.ExpiresAt) {
		g.log.Warn("guard: authorization ignored", "id", a.ID, "expired", now.After(a.ExpiresAt))
		_ = os.Remove(g.authPath())
		return
	}
	if a.MaxPaymentMsat < 0 || a.Max24hMsat < 0 || a.MaxPaymentMsat > a.Max24hMsat {
		g.log.Warn("guard: authorization refused: per-payment cap must be ≤ 24h cap and both ≥ 0", "id", a.ID)
		_ = os.Remove(g.authPath())
		return
	}
	if w := time.Duration(a.PayWaitSeconds) * time.Second; a.PayWaitSeconds != 0 && (w < MinPayWait || w > MaxPayWait) {
		g.log.Warn("guard: authorization refused: the wait for a payment is out of range", "id", a.ID, "pay_wait_seconds", a.PayWaitSeconds, "min", MinPayWait.String(), "max", MaxPayWait.String())
		_ = os.Remove(g.authPath())
		return
	}
	if n := a.MaxPaymentsInFlight; n < 0 || n > MaxPaymentsInFlight {
		g.log.Warn("guard: authorization refused: the number of payments in flight is out of range", "id", a.ID, "max_payments_in_flight", n, "max", MaxPaymentsInFlight)
		_ = os.Remove(g.authPath())
		return
	}
	g.state.SendingEnabled = a.Enabled
	g.state.MaxPaymentMsat = a.MaxPaymentMsat
	g.state.Max24hMsat = a.Max24hMsat
	g.state.PayWaitSeconds = a.PayWaitSeconds
	g.state.MaxPaymentsInFlight = a.MaxPaymentsInFlight
	g.state.Applied = append(g.state.Applied, a.ID)
	if len(g.state.Applied) > 64 {
		g.state.Applied = g.state.Applied[len(g.state.Applied)-64:]
	}
	if err := g.saveStateLocked(); err != nil {
		g.fail(err)
		return
	}
	_ = os.Remove(g.authPath())
	g.log.Info("guard: authorization applied", "id", a.ID, "enabled", a.Enabled, "max_payment_msat", a.MaxPaymentMsat, "max_24h_msat", a.Max24hMsat,
		"pay_wait", g.payWaitLocked().String(), "max_payments_in_flight", g.maxPaymentsInFlightLocked())
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// LowerCaps is the socket path for tightening: each cap may only go down.
func (g *Guard) LowerCaps(maxPayment, max24h int64) error {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	if maxPayment < 0 || max24h < 0 {
		return errors.New("caps must be ≥ 0")
	}
	if maxPayment > g.state.MaxPaymentMsat || max24h > g.state.Max24hMsat {
		return errors.New("caps can only be lowered here; raise them with the Authorize Sending action in StartOS")
	}
	if maxPayment > max24h {
		return errors.New("per-payment cap must be ≤ the 24-hour cap")
	}
	was, was24 := g.state.MaxPaymentMsat, g.state.Max24hMsat
	g.state.MaxPaymentMsat, g.state.Max24hMsat = maxPayment, max24h
	// Whatever changes what the guard will pay is in its log, whoever asked.
	g.log.Info("guard: caps lowered over the socket", "max_payment_msat", maxPayment, "max_24h_msat", max24h, "was_max_payment_msat", was, "was_max_24h_msat", was24)
	return g.saveStateLocked()
}

// DisableSending flips the latch off: the guard starts no new payment from
// here on. It is the free direction: anyone who can reach the guard socket
// may do it. Payments already in flight run to their end and are followed.
func (g *Guard) DisableSending() error {
	g.stateMu.Lock()
	was := g.state.SendingEnabled
	g.state.SendingEnabled = false
	err := g.saveStateLocked()
	inFlight := len(g.payments)
	g.stateMu.Unlock()
	g.log.Info("guard: sending disabled over the socket", "was_enabled", was, "payments_in_flight", inFlight)
	g.refreshSpendStatus()
	return err
}
