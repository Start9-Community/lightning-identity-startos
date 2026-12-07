package core

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// An identity is given a range the service will use as written, or none:
// out-of-range amounts are refused, not clamped. What an earlier build
// stored stays usable until it is next changed.
func TestIdentityAmountsAreRefusedOutsideTheLimits(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	for _, c := range []struct {
		min, max int64
		want     string
	}{
		{0, 1_000_000, "at least 1 sat"},
		{1000, 10_000_000_001, "at most 10,000,000 sats"},
		{2000, 1000, "below the minimum"},
	} {
		if id, err := s.NewIdentity("pay.example", "x", "", "", false, c.min, c.max, 0, nil, ""); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("new identity with %d..%d msat: got %v (created: %v), want %q", c.min, c.max, err, id != nil, c.want)
		}
	}
	if ids, _ := s.Store().ListIdentities(); len(ids) != 0 {
		t.Fatalf("a refused identity was stored: %d", len(ids))
	}

	// The limits themselves are allowed.
	id, err := s.NewIdentity("pay.example", "alice", "", "", false, 1000, 10_000_000_000, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	id.MaxSendableMsat = 10_000_000_001
	if err := s.UpdateIdentity(id); err == nil || !strings.Contains(err.Error(), "at most 10,000,000 sats") {
		t.Fatalf("an edit past the ceiling: %v", err)
	}
	if got, _ := s.Store().GetIdentity(id.ID); got.MaxSendableMsat != 10_000_000_000 {
		t.Fatalf("the refused edit was stored: %d", got.MaxSendableMsat)
	}

	// A range from before the check, written straight to the store as an
	// earlier build would have: the identity still works, and changes that
	// leave the range alone go through (a key rotation is one).
	old, _ := s.Store().GetIdentity(id.ID)
	old.MaxSendableMsat = 21_000_000_000
	if err := s.Store().PutIdentity(old); err != nil {
		t.Fatal(err)
	}
	was := old.ZapPubkey
	if err := s.RotateZapKey(old); err != nil {
		t.Fatalf("rotating a key of an identity with an old range: %v", err)
	}
	if got, _ := s.Store().GetIdentity(id.ID); got.ZapPubkey == was {
		t.Fatal("the key was not rotated")
	}
	// Changing that range to another one outside the limits is refused.
	old.MaxSendableMsat = 15_000_000_000
	if err := s.UpdateIdentity(old); err == nil {
		t.Fatal("an old range was changed to another one past the ceiling")
	}
}

// Core holds an invoice to the identity's own range, whoever asks: edge
// checks the amount first, but core is the one that creates the invoice.
func TestInvoiceAmountOutsideTheIdentitysRangeIsRefused(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	if _, err := s.NewIdentity("pay.example", "alice", "", "", false, 5_000, 50_000, 0, nil, ""); err != nil {
		t.Fatal(err)
	}
	for _, msat := range []int64{4_000, 51_000} {
		_, err := s.CreateInvoice(context.Background(), CreateInvoiceParams{Identity: "alice", Domain: "pay.example", AmountMsat: msat, Source: "lnurl"})
		if err == nil || !strings.Contains(err.Error(), "amount must be between 5000 and 50000 msat") {
			t.Errorf("an invoice for %d msat on a 5000..50000 identity: %v", msat, err)
		}
	}
}

func TestAdjustmentsStayWithinTheLedgerBound(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	id := newOn(t, s, "pay.example", "alice")
	for _, msat := range []int64{MaxLedgerMsat + 1, -MaxLedgerMsat - 1, 9_223_372_036_854_775_807} {
		if _, err := s.Adjust(id, msat, ""); err == nil {
			t.Errorf("an adjustment of %d msat was accepted", msat)
		}
	}
	if _, err := s.Adjust(id, MaxLedgerMsat, ""); err != nil {
		t.Fatalf("the largest adjustment: %v", err)
	}
	if _, err := s.Adjust(id, 1000, ""); err == nil {
		t.Fatal("adjustments were allowed to add up past the bound")
	}
	// Back down is always possible.
	if _, err := s.Adjust(id, -MaxLedgerMsat, ""); err != nil {
		t.Fatal(err)
	}
	if bal, _ := s.Balance(id.ID); bal.Adjusted != 0 || bal.Available != 0 {
		t.Fatalf("balance after a credit and its debit: %+v", bal)
	}
}

func TestLegacyAdjustmentTotalsCanBeCorrectedInSteps(t *testing.T) {
	s := domainsCore(t, t.TempDir(), "", "https://pay.example")
	defer s.Close()
	for _, tc := range []struct {
		name string
		sign int64
	}{{"credit", 1}, {"debit", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			id := newOn(t, s, "pay.example", tc.name)
			legacy := tc.sign * (math.MaxInt64 / 1000 * 1000)
			if err := s.Store().PutAdjustment(&store.Adjustment{ID: newID(), IdentityID: id.ID, AmountMsat: legacy, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			step := tc.sign * MaxLedgerMsat
			if _, err := s.Adjust(id, step, ""); err == nil {
				t.Fatal("an adjustment farther from the limit was accepted")
			}
			for range 4 {
				if _, err := s.Adjust(id, -step, ""); err != nil {
					t.Fatalf("a step toward the limit was refused: %v", err)
				}
			}
			if bal, err := s.Balance(id.ID); err != nil || bal.Adjusted != legacy-4*step {
				t.Fatalf("balance after legacy correction: %+v, %v", bal, err)
			}
			if _, err := s.Adjust(id, step, ""); err == nil {
				t.Fatal("the restored limit did not hold")
			}
		})
	}
}
