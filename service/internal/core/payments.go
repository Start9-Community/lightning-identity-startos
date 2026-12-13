package core

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/guardapi"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnd"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// Payment limits core applies before the guard ever sees a request. They are
// the soft layer: the guard's caps hold even if every line here is wrong.
const (
	// The default fee limit: 1 % of the amount, but at least 10 sats. The
	// first version had a 1-sat floor, and small zaps failed with "no
	// route" on any path of two hops or more. Operators change both in the
	// Admin UI.
	DefaultFeeLimitPPM     = 10_000
	DefaultFeeLimitMinMsat = 10_000
	MaxFeeLimitPPM         = 100_000   // 10 %
	MaxFeeLimitMinMsat     = 1_000_000 // 1000 sats
)

// How long PayInvoice waits before it tells the wallet that the payment is
// still in flight is the guard's to say: the guard waits that long for LND's
// verdict and publishes the figure in its status. defaultSendWait is what
// core goes by when the status does not say; SendWait, when set, is used
// instead of either (tests).
const defaultSendWait = 75 * time.Second

var SendWait time.Duration

// ErrSendingDisabled is returned while the guard has sending off.
var ErrSendingDisabled = errors.New("sending is not enabled on this service")

// ErrAmountOutOfRange is returned for an amount no payment can have: more
// than the bitcoin supply, or one whose total with its fee limit does not
// fit. Nothing is written and nothing is asked of LND or the guard.
var ErrAmountOutOfRange = errors.New("amount is out of range")

// ErrBudget is returned when a connection's own budget would be exceeded.
type ErrBudget struct{ Msg string }

func (e *ErrBudget) Error() string { return e.Msg }

// ErrInsufficientBalance is returned when the identity's own ledger balance
// cannot cover a payment plus its fee reserve.
type ErrInsufficientBalance struct{ Available, Need int64 }

func (e *ErrInsufficientBalance) Error() string {
	return fmt.Sprintf("insufficient balance: %d msat available, %d msat needed including the fee reserve", e.Available, e.Need)
}

// ErrConnectionEnded is returned when the connection a payment is asked on
// was revoked or expired after the request for it began.
var ErrConnectionEnded = errors.New("this connection has been revoked or has expired")

// ErrNotOurInvoice is returned for an invoice that carries the payment hash
// of one this service issued but is not that invoice.
var ErrNotOurInvoice = errors.New("this invoice has the payment hash of one issued here but is not that invoice; it is not paid")

// ErrSelfPayDisabled is returned for one of this node's own invoices while
// self-pay is off: LND cannot route to itself, so refusing early is kinder
// than a "no route" after a timeout.
var ErrSelfPayDisabled = errors.New("this invoice was issued by this node and cannot be paid over Lightning; enable self-pay in the Admin UI to settle it internally")

// ErrPaymentFailed carries LND's failure reason.
type ErrPaymentFailed struct{ Reason string }

func (e *ErrPaymentFailed) Error() string { return "payment failed: " + e.Reason }

var spendMu sync.Mutex

// SendingEnabled reports whether the owner has sending authorized, as the
// guard publishes it beside the credentials. Core holds nothing that can
// pay; this only decides what it offers to apps and asks of the guard.
func (s *Service) SendingEnabled() bool { return s.guardPublished().SendingEnabled }

// published is what the guard's status file says about sending.
type published struct {
	SendingEnabled bool      `json:"sending_enabled"`
	PayWaitSeconds int       `json:"pay_wait_seconds"`
	PaymentsSince  time.Time `json:"payments_since"`
}

// guardPublished reads it as it is right now; the zero value when it cannot
// be read.
func (s *Service) guardPublished() published {
	var st published
	raw, err := os.ReadFile(filepath.Join(s.cfg.CredentialsDir, "status.json"))
	if err != nil || json.Unmarshal(raw, &st) != nil {
		return published{}
	}
	return st
}

// sendWait is how long the guard waits for LND's verdict on a payment.
func (s *Service) sendWait() time.Duration {
	if SendWait > 0 {
		return SendWait
	}
	// Bounded here as well: a figure core cannot make sense of is not
	// waited on.
	if n := s.guardPublished().PayWaitSeconds; n > 0 && n <= 3600 {
		return time.Duration(n) * time.Second
	}
	return defaultSendWait
}

// MaxMetadata limits the size in bytes of serialized NWC metadata.
const MaxMetadata = 4096

// PayInvoice pays bolt11 for a connection. metadata is the paying app's own
// note about the payment (a JSON object, or empty); it is stored with the
// payment and plays no part in paying it.
func (s *Service) PayInvoice(ctx context.Context, id *store.Identity, conn *store.Connection, bolt11 string, amountMsat int64, metadata string) (*store.Payment, error) {
	if strings.TrimSpace(bolt11) == "" {
		return nil, errors.New("invoice is required")
	}
	bolt11, err := lnd.NormalizeBolt11(bolt11)
	if err != nil {
		return nil, errors.New("that is not a lightning invoice")
	}
	if amountMsat < 0 {
		return nil, errors.New("amount cannot be negative")
	}
	if !s.SendingEnabled() {
		return nil, ErrSendingDisabled
	}
	// Decoding is a pure function of the invoice, and the receive credential
	// carries it. Core holds nothing that can pay: it asks the guard.
	cli, err := s.LND()
	if err != nil {
		return nil, err
	}
	pr, err := cli.DecodePayReq(ctx, bolt11)
	if err != nil {
		return nil, fmt.Errorf("invoice could not be decoded: %w", err)
	}
	amount := int64(pr.NumMsat)
	if amount == 0 {
		amount = amountMsat
	} else if amountMsat != 0 && amountMsat != amount {
		return nil, errors.New("amount does not match the invoice")
	}
	if amount <= 0 {
		return nil, errors.New("the invoice has no amount; pass one")
	}
	// An amount is a number from outside, the app's or the invoice's, and
	// everything below adds to it. One near the top of int64 made amount
	// plus fee limit wrap round to a negative total, which every check
	// passed; and the pending row then wrapped the identity's balance and
	// the connection's spending the same way for as long as it was pending,
	// so that a second payment in that time was checked against nothing.
	// More than there is bitcoin is refused here, before any sum and before
	// anything is written.
	if amount > MaxLedgerMsat {
		return nil, ErrAmountOutOfRange
	}
	if int64(pr.Timestamp)+int64(pr.Expiry) < time.Now().Unix() {
		return nil, errors.New("the invoice has expired")
	}
	// One of our own? Then Lightning cannot carry it (a node has no route to
	// itself) and the ledger settles it instead, if the operator allows.
	if own, err := s.store.GetInvoice(pr.PaymentHash); err == nil {
		// A payment hash is public, and anyone can sign another invoice
		// around it with whatever amount and destination they like. Only
		// the invoice this service issued is its invoice: anything else
		// with that hash is paid neither in the ledger nor over Lightning.
		if issued, nerr := lnd.NormalizeBolt11(own.Bolt11); nerr != nil || issued != bolt11 {
			return nil, ErrNotOurInvoice
		}
		if !s.Settings().SelfPay {
			return nil, ErrSelfPayDisabled
		}
		return s.payInternal(ctx, id, conn, own, pr, amount, metadata)
	}
	feeLimit := FeeLimit(amount, s.Settings())
	total := amount + feeLimit
	if feeLimit < 0 || total < amount {
		return nil, ErrAmountOutOfRange
	}

	// Soft limits: the identity's balance, then the connection's own limits,
	// under a lock so two concurrent requests cannot both squeeze under
	// either. (The guard's caps are the hard layer behind all of this.)
	spendMu.Lock()
	// The connection as it is now, not as it was when the request began.
	conn, err = s.liveConnection(conn)
	if err != nil {
		spendMu.Unlock()
		return nil, err
	}
	// One payment per invoice: a row that is pending or settled is final
	// until LND says otherwise. Only a failed attempt may be retried.
	if existing, err := s.store.GetPayment(pr.PaymentHash); err == nil && existing.State != store.PaymentFailed {
		spendMu.Unlock()
		if existing.State == store.PaymentPending {
			return nil, errors.New("this invoice is already being paid: the earlier payment is still in flight")
		}
		return nil, errors.New("this invoice has already been paid")
	}
	bal, err := s.store.IdentityBalance(id.ID)
	if err != nil {
		spendMu.Unlock()
		return nil, err
	}
	if bal.Available < total {
		spendMu.Unlock()
		return nil, &ErrInsufficientBalance{Available: bal.Available, Need: total}
	}
	if err := s.withinConnectionLimits(conn, total, " (with fee reserve)"); err != nil {
		spendMu.Unlock()
		return nil, err
	}
	p := &store.Payment{
		PaymentHash:  pr.PaymentHash,
		IdentityID:   id.ID,
		ConnectionID: conn.ID,
		AmountMsat:   amount,
		FeeLimitMsat: feeLimit,
		Bolt11:       bolt11,
		Description:  pr.Description,
		Destination:  pr.Destination,
		State:        store.PaymentPending,
		CreatedAt:    time.Now().UTC(),
		Metadata:     metadata,
	}
	if err := s.store.PutPayment(p); err != nil {
		spendMu.Unlock()
		return nil, err
	}
	spendMu.Unlock()

	req := guardPay{Invoice: bolt11, FeeLimitMsat: feeLimit}
	if int64(pr.NumMsat) == 0 {
		req.AmtMsat = amount
	}
	// The row is pending and holds the balance from here on. The payment
	// runs on the guard's clock: the caller going away (a wallet
	// disconnecting, the NWC subscription restarting) must not cut the wait
	// short, and nothing about the caller decides how the payment is booked.
	s.markSending(p.PaymentHash, true)
	defer s.markSending(p.PaymentHash, false)
	wait := s.sendWait() + GuardSlack
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	var res guardPayment
	if err := s.guard.CallWithin(pctx, wait, "pay", req, &res); err != nil {
		// The guard did not answer. It may have taken the request all the
		// same, so nothing is assumed: the payment stays pending and the
		// guard's own record of it decides (ReconcilePayments).
		s.log.Warn("the guard did not answer a payment request; it stays pending", "hash", p.PaymentHash, "err", err)
		return p, ErrPaymentPending
	}
	switch s.applyGuardVerdict(p, res) {
	case store.PaymentSettled:
		return p, nil
	case store.PaymentFailed:
		if res.Status == guardapi.PayRefused && strings.Contains(res.Reason, "sending is disabled") {
			return p, ErrSendingDisabled
		}
		return p, &ErrPaymentFailed{Reason: p.FailureReason}
	default:
		return p, ErrPaymentPending
	}
}

// ErrPaymentPending is returned when a payment is still in flight after the
// wait: not failed, not settled, balance still held.
var ErrPaymentPending = errors.New("the payment is still in flight on the node; it has not failed, the amount stays reserved, and it will be booked as sent or released when the node resolves it")

func (s *Service) markSending(hash string, on bool) {
	s.sendingMu.Lock()
	defer s.sendingMu.Unlock()
	if s.sending == nil {
		s.sending = map[string]bool{}
	}
	if on {
		s.sending[hash] = true
	} else {
		delete(s.sending, hash)
	}
}

func (s *Service) isSending(hash string) bool {
	s.sendingMu.Lock()
	defer s.sendingMu.Unlock()
	return s.sending[hash]
}

func (s *Service) settlePayment(p *store.Payment, res *lnd.Payment) {
	p.State = store.PaymentSettled
	// What is booked is bounded by what the row was holding: a payment made
	// for it cannot have cost more than its amount and its fee limit, so a
	// result that says otherwise is not taken at its word.
	fee, value := int64(res.FeeMsat), int64(res.ValueMsat)
	if fee < 0 || fee > p.FeeLimitMsat || value < 0 || value > p.AmountMsat {
		s.log.Warn("a payment's result is outside what was asked for; it is booked within it", "hash", p.PaymentHash,
			"value_msat", value, "amount_msat", p.AmountMsat, "fee_msat", fee, "fee_limit_msat", p.FeeLimitMsat)
	}
	p.FeeMsat = min(max(fee, 0), max(p.FeeLimitMsat, 0))
	if value > 0 && value < p.AmountMsat {
		p.AmountMsat = value
	}
	p.FailureReason = ""
	p.SettledAt = time.Now().UTC()
	if pre, err := hex.DecodeString(res.PaymentPreimage); err == nil && len(pre) == 32 {
		if enc, err := s.sealer.Seal(pre); err == nil {
			p.PreimageEnc = enc
		}
	}
	if err := s.store.PutPayment(p); err != nil {
		s.log.Error("store settled payment", "hash", p.PaymentHash, "err", err)
	}
	s.log.Info("payment settled", "hash", p.PaymentHash, "msat", p.AmountMsat, "fee_msat", p.FeeMsat, "connection", p.ConnectionID)
}

func (s *Service) failPayment(p *store.Payment, reason string) {
	p.State = store.PaymentFailed
	p.FailureReason = reason
	if err := s.store.PutPayment(p); err != nil {
		s.log.Error("store failed payment", "hash", p.PaymentHash, "err", err)
	}
	s.log.Warn("payment failed", "hash", p.PaymentHash, "reason", reason)
}

// GuardSlack is how much longer core waits for the guard's answer to a
// payment request than the guard waits for LND's verdict. A var so tests
// can shorten it.
var GuardSlack = 15 * time.Second

// UnknownAfter is how old a pending payment must be before "the guard has no
// record of it" is taken to mean that the guard never took the request. A
// request the guard had not yet read when core stopped waiting could still
// be read and acted on a moment later.
var UnknownAfter = 2 * time.Minute

// guardPay and guardPayment are the guard's `pay` request and its answer
// (guardapi.PayRequest, guardapi.PayResult).
type guardPay = guardapi.PayRequest
type guardPayment = guardapi.PayResult

// applyGuardVerdict books what the guard says of a payment and returns the
// row's state. Only the guard's word moves a payment out of "pending":
// succeeded settles it, failed or refused gives the balance back, in flight
// changes nothing.
//
// "Unknown" means the guard has no record of the payment. Of a payment
// begun since the guard's record began, that says it was never made, and it
// is believed once the row is UnknownAfter old. Of an older one it says
// nothing: a version before 0.2.0:0 may have let it through, and it may be
// in flight on the node now. Such a payment stays pending, with its amount
// held, until the operator has the guard look at the node's record of it
// (the Release Payment action); the guard then has an answer.
func (s *Service) applyGuardVerdict(p *store.Payment, res guardPayment) string {
	switch res.Status {
	case guardapi.PaySucceeded:
		s.settlePayment(p, &lnd.Payment{PaymentHash: p.PaymentHash, PaymentPreimage: res.Preimage, ValueMsat: lnd.Int64(res.ValueMsat), FeeMsat: lnd.Int64(res.FeeMsat), Status: "SUCCEEDED"})
	case guardapi.PayFailed, guardapi.PayRefused:
		reason := res.Reason
		if reason == "" {
			reason = "the payment failed"
		}
		s.failPayment(p, reason)
	case guardapi.PayUnknown:
		if !s.guardRemembers(p, res.RecordSince) {
			s.sendingMu.Lock()
			said := s.awaiting[p.PaymentHash]
			if s.awaiting == nil {
				s.awaiting = map[string]bool{}
			}
			s.awaiting[p.PaymentHash] = true
			s.sendingMu.Unlock()
			if !said {
				s.log.Warn("a pending payment is older than the guard's record of payments; it stays pending until the operator settles it with the Release Payment action", "hash", p.PaymentHash, "created_at", p.CreatedAt)
			}
			break
		}
		if time.Since(p.CreatedAt) >= UnknownAfter {
			s.failPayment(p, "the guard has no record of this payment; it was never started")
		}
	case guardapi.PayUnresolved:
		// The guard held the payment and cannot say how it ended. It stays
		// pending, with its amount held, until the operator settles it.
		s.sendingMu.Lock()
		said := s.awaiting[p.PaymentHash]
		if s.awaiting == nil {
			s.awaiting = map[string]bool{}
		}
		s.awaiting[p.PaymentHash] = true
		s.sendingMu.Unlock()
		if !said {
			s.log.Warn("the guard cannot say how a payment ended: the node has no record of it; it stays pending until the operator settles it with the Release Payment action", "hash", p.PaymentHash, "created_at", p.CreatedAt)
		}
	default:
		s.log.Info("payment still in flight", "hash", p.PaymentHash)
	}
	return p.State
}

// guardRemembers reports whether p was begun after the guard's record of
// the payments it made begins, so that the guard's having no record of it
// means something. The guard says where its record begins with every
// "unknown" (since); without one, what it last published is used. Where it
// says nothing, nothing is assumed.
func (s *Service) guardRemembers(p *store.Payment, since *time.Time) bool {
	if since == nil {
		published := s.guardPublished().PaymentsSince
		since = &published
	}
	return !since.IsZero() && p.CreatedAt.After(*since)
}

// PaymentsAwaitingOperator are the pending payments the guard cannot answer
// for: older than its record, and not among those it is following (inFlight,
// the hashes in its status). Each holds its amount until the operator has
// the guard look at the node's record of it.
func (s *Service) PaymentsAwaitingOperator(inFlight map[string]bool) []*store.Payment {
	pend, err := s.store.PendingPayments()
	if err != nil {
		return nil
	}
	var out []*store.Payment
	for _, p := range pend {
		if !p.Internal && !s.isSending(p.PaymentHash) && !inFlight[p.PaymentHash] && !s.guardRemembers(p, nil) {
			out = append(out, p)
		}
	}
	return out
}

// resolvePayment asks the guard how a pending payment ended.
func (s *Service) resolvePayment(ctx context.Context, p *store.Payment) string {
	var res guardPayment
	if err := s.guard.Call(ctx, "payment", map[string]string{"payment_hash": p.PaymentHash}, &res); err != nil {
		s.log.Warn("payment still unresolved: the guard could not be asked", "hash", p.PaymentHash, "err", err)
		return p.State
	}
	return s.applyGuardVerdict(p, res)
}

// ReconcileInterval is how often pending payments are checked against LND.
// A var so tests can shorten it.
var ReconcileInterval = 30 * time.Second

// ReconcilePayments resolves pending payments — ones that outlived the
// wallet's wait, or a restart — from LND's record, for as long as ctx lives.
// There is no timeout after which a pending payment is assumed failed: a
// hold invoice can stay in flight for days, and assuming is how balances get
// spent twice.
func (s *Service) ReconcilePayments(ctx context.Context) {
	t := time.NewTicker(ReconcileInterval)
	defer t.Stop()
	for {
		s.ReconcilePaymentsOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReconcilePaymentsOnce makes one pass over the pending payments, asking the
// guard about each. It needs no credential, so a payment in flight when
// sending is disabled is still followed to its end.
func (s *Service) ReconcilePaymentsOnce(ctx context.Context) {
	pend, err := s.store.PendingPayments()
	if err != nil || len(pend) == 0 {
		return
	}
	for _, p := range pend {
		if s.isSending(p.PaymentHash) || p.Internal {
			continue // a live PayInvoice owns this row
		}
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		state := s.resolvePayment(rctx, p)
		cancel()
		if state == store.PaymentSettled && s.nwc != nil {
			s.nwc.PaymentSettled(p)
		}
	}
}

// Preimage unseals a settled payment's preimage as hex.
func (s *Service) Preimage(enc []byte) string {
	if len(enc) == 0 {
		return ""
	}
	pre, err := s.sealer.Open(enc)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(pre)
}

// Balance is the identity's ledger position.
func (s *Service) Balance(identityID string) (store.Balance, error) {
	return s.store.IdentityBalance(identityID)
}

// MaxLedgerMsat bounds each adjustment, an identity's net adjustment total,
// and the amount of a payment.
const MaxLedgerMsat = amount.SupplyMsat

// withinConnectionLimits checks what a payment would cost against the limits
// the owner gave the connection: the most it may pay at once, and its budget
// for the period. A payment over Lightning and a self-payment are held to
// the same two, by this one check; cost is what each holds against them (the
// amount with its fee reserve, or the amount alone), and note says which in
// the refusal. The caller holds spendMu.
//
// The budget is compared as "spent > budget - cost", which cannot wrap:
// a budget is not negative and a cost is positive. What has been spent is a
// sum over stored rows and can be any number, the top of int64 included.
func (s *Service) withinConnectionLimits(conn *store.Connection, cost int64, note string) error {
	if conn.MaxPayMsat > 0 && cost > conn.MaxPayMsat {
		return &ErrBudget{fmt.Sprintf("payment of %d msat%s exceeds this connection's per-payment limit of %d msat", cost, note, conn.MaxPayMsat)}
	}
	if conn.BudgetMsat <= 0 {
		return nil
	}
	spent, err := s.store.ConnectionSpent(conn.ID, store.PeriodStart(conn.BudgetPeriod, time.Now()))
	if err != nil {
		return err
	}
	if spent > conn.BudgetMsat-cost {
		return &ErrBudget{fmt.Sprintf("payment of %d msat would exceed this connection's budget (%d of %d msat used)", cost, spent, conn.BudgetMsat)}
	}
	return nil
}

// Adjust credits or debits an identity's balance without moving funds on LND.
// It serializes with payment balance checks. A representable legacy
// adjustment total outside the limit may only move toward it.
func (s *Service) Adjust(id *store.Identity, amountMsat int64, note string) (*store.Adjustment, error) {
	if amountMsat == 0 {
		return nil, errors.New("amount must not be zero")
	}
	if amountMsat > MaxLedgerMsat || amountMsat < -MaxLedgerMsat {
		return nil, errors.New("that is more bitcoin than exists")
	}
	note = strings.TrimSpace(note)
	if len(note) > 200 {
		return nil, errors.New("note is too long (200 characters)")
	}
	a := &store.Adjustment{ID: newID(), IdentityID: id.ID, AmountMsat: amountMsat, Note: note, CreatedAt: time.Now().UTC()}
	spendMu.Lock()
	defer spendMu.Unlock()
	bal, err := s.store.IdentityBalance(id.ID)
	if err != nil {
		return nil, err
	}
	if amountMsat > 0 && bal.Adjusted > MaxLedgerMsat-amountMsat ||
		amountMsat < 0 && bal.Adjusted < -MaxLedgerMsat-amountMsat {
		return nil, errors.New("this identity's adjustments would add up to more bitcoin than exists")
	}
	if err := s.store.PutAdjustment(a); err != nil {
		return nil, err
	}
	s.log.Info("balance adjusted", "identity", id.Address(), "msat", amountMsat, "note", note)
	return a, nil
}

// liveConnection reads a connection again and refuses one that has ended. A
// request holds the copy it loaded when it began, and decoding an invoice or
// waiting for the lock can take long enough for the owner to have revoked
// the connection since: the limits applied are the stored ones, and no
// payment starts for a connection that is no longer active.
func (s *Service) liveConnection(conn *store.Connection) (*store.Connection, error) {
	cur, err := s.store.GetConnection(conn.ID)
	if err != nil || cur.IdentityID != conn.IdentityID || !cur.Active(time.Now()) {
		return nil, ErrConnectionEnded
	}
	return cur, nil
}

// payInternal settles one of this node's own invoices without a Lightning
// payment: the payer's identity is debited, the payee's invoice is settled
// in the ledger with the real preimage (LND returns it for its own
// invoices), and the LND invoice is cancelled first so it can never also be
// paid over the network. No fee, no route, no guard involvement — nothing
// leaves the node. Budgets and balances apply exactly as for a real payment.
func (s *Service) payInternal(ctx context.Context, id *store.Identity, conn *store.Connection, inv *store.Invoice, pr *lnd.PayReq, amount int64, metadata string) (*store.Payment, error) {
	if inv.State != store.InvoiceOpen {
		return nil, fmt.Errorf("this invoice is already %s", inv.State)
	}
	if time.Now().After(inv.ExpiresAt) {
		return nil, errors.New("the invoice has expired")
	}
	recv, err := s.LND()
	if err != nil {
		return nil, err
	}
	li, err := recv.LookupInvoice(ctx, inv.PaymentHash)
	if err != nil {
		return nil, fmt.Errorf("look up own invoice: %w", err)
	}
	if li.State != "OPEN" {
		return nil, fmt.Errorf("this invoice is %s on the node", strings.ToLower(li.State))
	}
	if len(li.RPreimage) != 32 {
		return nil, errors.New("the node did not return the invoice preimage")
	}
	// The caller has checked that the invoice submitted is the one issued,
	// so this cannot differ; it is what the payee is credited, so it is
	// checked where the credit is made as well.
	if inv.AmountMsat > 0 && amount != inv.AmountMsat {
		return nil, ErrNotOurInvoice
	}

	spendMu.Lock()
	conn, err = s.liveConnection(conn)
	if err != nil {
		spendMu.Unlock()
		return nil, err
	}
	bal, err := s.store.IdentityBalance(id.ID)
	if err != nil {
		spendMu.Unlock()
		return nil, err
	}
	if bal.Available < amount {
		spendMu.Unlock()
		return nil, &ErrInsufficientBalance{Available: bal.Available, Need: amount}
	}
	if err := s.withinConnectionLimits(conn, amount, ""); err != nil {
		spendMu.Unlock()
		return nil, err
	}
	if existing, err := s.store.GetPayment(pr.PaymentHash); err == nil && existing.State != store.PaymentFailed {
		spendMu.Unlock()
		return nil, errors.New("this invoice is already being paid")
	}
	// Reserve the invoice on the node before touching the ledger: if it was
	// settled over Lightning a moment ago, CancelInvoice fails and so do we.
	if err := recv.CancelInvoice(ctx, li.RHash); err != nil {
		spendMu.Unlock()
		return nil, fmt.Errorf("could not reserve the invoice on the node: %w", err)
	}
	now := time.Now().UTC()
	p := &store.Payment{
		PaymentHash:  pr.PaymentHash,
		IdentityID:   id.ID,
		ConnectionID: conn.ID,
		AmountMsat:   amount,
		Bolt11:       inv.Bolt11,
		Description:  pr.Description,
		Destination:  pr.Destination,
		State:        store.PaymentSettled,
		CreatedAt:    now,
		SettledAt:    now,
		Internal:     true,
		Metadata:     metadata,
	}
	if enc, err := s.sealer.Seal(li.RPreimage); err == nil {
		p.PreimageEnc = enc
	}
	if err := s.store.PutPayment(p); err != nil {
		spendMu.Unlock()
		return nil, err
	}
	spendMu.Unlock()
	// Settle the payee's side outside the lock: it publishes the receipt and
	// NWC notifications. Nothing can race it — the invoice is cancelled on
	// the node and the payer's row is written.
	if cur, err := s.store.GetInvoice(inv.PaymentHash); err == nil {
		inv = cur
	}
	s.settleInvoice(ctx, inv, li.RPreimage, amount, now, "internal")
	s.log.Info("self-payment settled", "hash", p.PaymentHash, "msat", amount, "from", id.Address(), "to_identity", inv.IdentityID, "connection", conn.ID)
	return p, nil
}
