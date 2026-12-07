package lnurl

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestMetadataHashStable(t *testing.T) {
	m := Metadata("alice@pay.example", "Alice")
	if m != `[["text/plain","Pay Alice (alice@pay.example)"],["text/identifier","alice@pay.example"]]` {
		t.Fatalf("metadata changed: %s", m)
	}
	if hex.EncodeToString(MetadataHash(m)) != hex.EncodeToString(MetadataHash(Metadata("alice@pay.example", "Alice"))) {
		t.Fatal("hash not deterministic")
	}
}

func TestBounds(t *testing.T) {
	min, max := ClampBounds(0, 0)
	if min != AbsoluteMinMsat || max != AbsoluteMaxMsat {
		t.Fatal("defaults")
	}
	min, max = ClampBounds(5000, 2000)
	if max != min {
		t.Fatal("inverted range not fixed")
	}
	min, max = ClampBounds(AbsoluteMaxMsat+1000, AbsoluteMaxMsat+2000)
	if min != AbsoluteMaxMsat || max != AbsoluteMaxMsat {
		t.Fatalf("legacy range above the ceiling was clamped to %d..%d", min, max)
	}
	if ValidateComment(0, "hi") == nil || ValidateComment(2, "hello") == nil || ValidateComment(5, "hello") != nil {
		t.Fatal("comment rules")
	}
	if _, err := ValidatePayerData(`{"name":"x"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePayerData(`[1]`); err == nil {
		t.Fatal("non-object payer data accepted")
	}
}

// The range an operator may give an identity: refused outside the floor and
// the ceiling, never quietly moved inside them.
func TestCheckBounds(t *testing.T) {
	for _, ok := range [][2]int64{{AbsoluteMinMsat, AbsoluteMaxMsat}, {AbsoluteMinMsat, AbsoluteMinMsat}, {21_000, 1_000_000_000}} {
		if err := CheckBounds(ok[0], ok[1]); err != nil {
			t.Errorf("%d..%d msat refused: %v", ok[0], ok[1], err)
		}
	}
	for _, c := range []struct {
		min, max int64
		want     string
	}{
		{AbsoluteMinMsat - 1, 1_000_000, "at least 1 sat"},
		{0, 1_000_000, "at least 1 sat"},
		{-1000, 1_000_000, "at least 1 sat"},
		{1000, AbsoluteMaxMsat + 1, "at most 10,000,000 sats"},
		{1000, AbsoluteMaxMsat + 1000, "at most 10,000,000 sats"},
		{5000, 4000, "below the minimum"},
		{1000, 0, "below the minimum"},
	} {
		err := CheckBounds(c.min, c.max)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%d..%d msat: got %v, want an error saying %q", c.min, c.max, err, c.want)
		}
	}
}
