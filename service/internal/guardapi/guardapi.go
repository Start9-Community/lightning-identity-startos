// Package guardapi is what core and the guard say to each other about a
// payment, over the guard's socket. It holds the two messages and nothing
// that acts on them, so that core can name them without linking the guard.
package guardapi

import "time"

// What a payment's state is called in an answer.
const (
	PayRefused   = "refused"   // nothing was started
	PaySucceeded = "succeeded" // LND's verdict
	PayFailed    = "failed"    // LND's verdict, or LND never started it
	PayInFlight  = "in_flight" // no verdict yet
	PayUnknown   = "unknown"   // not a payment the guard made
	// PayUnresolved: the guard held this payment, cannot follow it, and LND
	// has no record that is its own. It may never have begun; it may have
	// been made and its record deleted. Only the operator can say.
	PayUnresolved = "unresolved"
)

// PayRequest is all core may say about a payment it wants made.
type PayRequest struct {
	Invoice      string `json:"invoice"`
	AmtMsat      int64  `json:"amt_msat,omitempty"` // only for an invoice that names no amount
	FeeLimitMsat int64  `json:"fee_limit_msat"`
}

// PayResult answers `pay` and `payment`.
type PayResult struct {
	Status      string `json:"status"`
	PaymentHash string `json:"payment_hash,omitempty"`
	Preimage    string `json:"preimage,omitempty"`
	ValueMsat   int64  `json:"value_msat,omitempty"`
	FeeMsat     int64  `json:"fee_msat,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// RecordSince comes with "unknown": where the guard's record of the
	// payments it made begins. Of a payment begun after it, "unknown" means
	// the guard never made it; of an earlier one it means nothing.
	RecordSince *time.Time `json:"record_since,omitempty"`
}
