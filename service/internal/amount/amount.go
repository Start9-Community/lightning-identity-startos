package amount

import "math"

const (
	MsatsPerSat = 1000
	SupplySats  = int64(21_000_000) * 100_000_000
	SupplyMsat  = SupplySats * MsatsPerSat
)

// Add and Sub are a + b and a - b that stop at the ends of int64 instead of
// wrapping round. Sums of amounts decide whether a payment may be made, and
// an amount is a number from outside: a sum that wrapped would turn "far
// too much" into "less than nothing". No real total comes near the ends, so
// a result there is still out of any range it is compared with.
func Add(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}

func Sub(a, b int64) int64 {
	switch {
	case b < 0 && a > math.MaxInt64+b:
		return math.MaxInt64
	case b > 0 && a < math.MinInt64+b:
		return math.MinInt64
	}
	return a - b
}
