package core

import (
	"strings"
	"testing"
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
