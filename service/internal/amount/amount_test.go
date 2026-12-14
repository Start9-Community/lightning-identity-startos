package amount

import (
	"math"
	"math/big"
	"math/rand"
	"testing"
)

// A Total is the true sum, whatever the terms and whatever their order, and
// what it gives back is that sum if it fits in int64 and the nearer end if
// it does not. Checked against arbitrary-precision arithmetic.
func TestTotalIsTheTrueSum(t *testing.T) {
	const max, min = math.MaxInt64, math.MinInt64
	clamp := func(b *big.Int) int64 {
		switch {
		case b.Cmp(big.NewInt(max)) > 0:
			return max
		case b.Cmp(big.NewInt(min)) < 0:
			return min
		}
		return b.Int64()
	}
	check := func(name string, terms []int64, subtract []bool) {
		t.Helper()
		var got Total
		want := new(big.Int)
		for i, v := range terms {
			if subtract[i] {
				got.Sub(v)
				want.Sub(want, big.NewInt(v))
			} else {
				got.Add(v)
				want.Add(want, big.NewInt(v))
			}
			if got.Int64() != clamp(want) {
				t.Fatalf("%s: after %d terms the total reads %d, the true sum is %s", name, i+1, got.Int64(), want)
			}
		}
	}
	adds := func(n int) []bool { return make([]bool, n) }
	// Where stopping at each step goes wrong: the same four terms in two
	// orders, both of which come to nothing.
	check("debits first", []int64{-max, -max, max, max}, adds(4))
	check("credits first", []int64{max, max, -max, -max}, adds(4))
	check("the ends", []int64{max, 1, min, min, -1, max, max, max}, adds(8))
	check("taking away the least int64", []int64{0, min, min, max}, []bool{false, true, true, true})
	check("supply", []int64{SupplyMsat, SupplyMsat, -SupplyMsat}, adds(3))
	rnd := rand.New(rand.NewSource(1))
	pick := func() int64 {
		switch rnd.Intn(6) {
		case 0:
			return max - rnd.Int63n(3)
		case 1:
			return min + rnd.Int63n(3)
		case 2:
			return rnd.Int63n(2001) - 1000
		case 3:
			return -rnd.Int63()
		}
		return rnd.Int63()
	}
	for run := 0; run < 500; run++ {
		n := 1 + rnd.Intn(40)
		terms, subtract := make([]int64, n), make([]bool, n)
		for i := range terms {
			terms[i], subtract[i] = pick(), rnd.Intn(3) == 0
		}
		check("random", terms, subtract)
	}
	// Totals of totals, as a balance is made of four.
	for run := 0; run < 500; run++ {
		var a, b, sum, diff Total
		wa, wb := new(big.Int), new(big.Int)
		for i := 0; i < 1+rnd.Intn(20); i++ {
			v, w := pick(), pick()
			a.Add(v)
			b.Add(w)
			wa.Add(wa, big.NewInt(v))
			wb.Add(wb, big.NewInt(w))
		}
		sum, diff = a, a
		sum.Plus(b)
		diff.Minus(b)
		if sum.Int64() != clamp(new(big.Int).Add(wa, wb)) || diff.Int64() != clamp(new(big.Int).Sub(wa, wb)) {
			t.Fatalf("totals of %s and %s: sum reads %d, difference %d", wa, wb, sum.Int64(), diff.Int64())
		}
	}
}
