package amount

import (
	"math"
	"testing"
)

func TestAddAndSubStopAtTheEnds(t *testing.T) {
	const max, min = math.MaxInt64, math.MinInt64
	for _, c := range []struct{ a, b, add, sub int64 }{
		{1, 2, 3, -1},
		{-5, 3, -2, -8},
		{max, 1, max, max - 1},
		{max - 5, 92233720368547758, max, max - 5 - 92233720368547758},
		{min, -1, min, min + 1},
		{min, 1, min + 1, min},
		{max, min, -1, max},
		{min, max, -1, min},
		{-2, max, max - 2, min},
		{0, min, min, max},
		{SupplyMsat, SupplyMsat, 2 * SupplyMsat, 0},
	} {
		if got := Add(c.a, c.b); got != c.add {
			t.Errorf("Add(%d, %d) = %d, want %d", c.a, c.b, got, c.add)
		}
		if got := Sub(c.a, c.b); got != c.sub {
			t.Errorf("Sub(%d, %d) = %d, want %d", c.a, c.b, got, c.sub)
		}
	}
}
