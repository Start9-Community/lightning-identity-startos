package amount

import (
	"math"
	"math/bits"
)

const (
	MsatsPerSat = 1000
	SupplySats  = int64(21_000_000) * 100_000_000
	SupplyMsat  = SupplySats * MsatsPerSat
)

// Total is an exact sum of amounts. Sums of amounts decide whether a payment
// may be made, and an amount is a number from outside, so a sum must never
// wrap: that would turn "far too much" into "less than nothing". Stopping at
// the ends of int64 at every step prevents that and is still not right. A
// sum built that way can end up wrong even where the true result fits: a
// credit and a debit that each pass an end cancel in the true sum and do not
// in the stepped one, and which of them is lost depends on the order of the
// rows. So a sum over stored rows is kept whole here, in 128 bits, which no
// number of int64 terms a database can hold will fill, and brought back to
// int64 once, at the end.
type Total struct {
	hi int64
	lo uint64
}

// sign is the upper half of v as a 128-bit number.
func sign(v int64) int64 {
	if v < 0 {
		return -1
	}
	return 0
}

// Add adds v.
func (t *Total) Add(v int64) {
	lo, carry := bits.Add64(t.lo, uint64(v), 0)
	t.lo, t.hi = lo, t.hi+sign(v)+int64(carry)
}

// Sub takes v away.
func (t *Total) Sub(v int64) {
	lo, borrow := bits.Sub64(t.lo, uint64(v), 0)
	t.lo, t.hi = lo, t.hi-sign(v)-int64(borrow)
}

// Plus and Minus add and take away another total.
func (t *Total) Plus(o Total) {
	lo, carry := bits.Add64(t.lo, o.lo, 0)
	t.lo, t.hi = lo, t.hi+o.hi+int64(carry)
}

func (t *Total) Minus(o Total) {
	lo, borrow := bits.Sub64(t.lo, o.lo, 0)
	t.lo, t.hi = lo, t.hi-o.hi-int64(borrow)
}

// Int64 is the total if it fits, and the nearer end of int64 if it does
// not: far too much stays far too much, and never becomes less than nothing.
func (t Total) Int64() int64 {
	switch {
	case t.hi == 0 && t.lo <= math.MaxInt64, t.hi == -1 && t.lo > math.MaxInt64:
		return int64(t.lo)
	case t.hi >= 0:
		return math.MaxInt64
	}
	return math.MinInt64
}
