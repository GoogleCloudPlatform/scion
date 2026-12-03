package pricing

import (
	"math"
	"math/big"
	"math/rand/v2"
	"testing"
)

func TestPerTokenToPer1M_ExactDecimalNoFloatArtefacts(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"0", "0"},
		{"0.0", "0"},
		{"1e-06", "1"},
		{"3e-06", "3"},
		{"3.75e-06", "3.75"},
		{"1.25e-07", "0.125"},
		{"1.4e-05", "14"},
		{"1.15e-06", "1.15"},
		{"0.0000003", "0.3"},
		{"2.5e-08", "0.025"},
		{"5e-09", "0.005"},
		{"6.25e-06", "6.25"},
		{"0.000168", "168"},
		{"1.3e-07", "0.13"},
	}

	for _, tc := range cases {
		got, err := PerTokenToPer1M(tc.in)
		if err != nil {
			t.Errorf("PerTokenToPer1M(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("PerTokenToPer1M(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPerTokenToPer1M_RejectsInvalid(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"-1e-06",
		"-0.01",
		"NaN",
		"Inf",
		"-Inf",
		"1/3",
		"0x1p2",
		"1_000",
		"1e100000",
		"abc",
	}
	for _, in := range bad {
		if got, err := PerTokenToPer1M(in); err == nil {
			t.Errorf("PerTokenToPer1M(%q) = %q, want error", in, got)
		}
	}
}

func TestFormatDecimalScale(t *testing.T) {
	oneThird := big.NewRat(1, 3)
	if got := FormatDecimalScale(oneThird, 6); got != "0.333333" {
		t.Errorf("1/3 at scale 6 = %q, want 0.333333", got)
	}
	twoThirds := big.NewRat(2, 3)
	if got := FormatDecimalScale(twoThirds, 6); got != "0.666667" {
		t.Errorf("2/3 at scale 6 = %q, want 0.666667", got)
	}
	half := big.NewRat(1, 200)
	if got := FormatDecimalScale(half, 6); got != "0.005" {
		t.Errorf("1/200 at scale 6 = %q, want 0.005", got)
	}
}

func TestRatToNanos(t *testing.T) {
	cases := []struct {
		name   string
		rat    *big.Rat
		want   int64
		wantOK bool
	}{
		{"nil", nil, 0, false},
		{"negative", big.NewRat(-1, 1_000_000_000), 0, false},
		{"zero", big.NewRat(0, 1), 0, true},
		{"exact_1_usd", big.NewRat(1, 1), 1_000_000_000, true},
		{"exact_1_nano", big.NewRat(1, 1_000_000_000), 1, true},
		{"half_nano_rounds_up", big.NewRat(1, 2_000_000_000), 1, true},
		{"just_below_half_nano_rounds_down", big.NewRat(499, 1_000_000_000_000), 0, true},
		{"one_and_half_nano_rounds_up", big.NewRat(3, 2_000_000_000), 2, true},
		{"two_and_half_nano_rounds_up", big.NewRat(5, 2_000_000_000), 3, true},
		{"one_third_nano_rounds_down", big.NewRat(1, 3_000_000_000), 0, true},
		{"two_thirds_nano_rounds_up", big.NewRat(2, 3_000_000_000), 1, true},
		{"max_int64_exact", new(big.Rat).SetFrac(big.NewInt(math.MaxInt64), big.NewInt(1_000_000_000)), math.MaxInt64, true},
		{"max_int64_plus_half_overflows", func() *big.Rat {
			// (MaxInt64 + 0.5) / 1e9 -> rounds up to MaxInt64 + 1 -> overflow
			num := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(2))
			num.Add(num, big.NewInt(1))
			return new(big.Rat).SetFrac(num, big.NewInt(2_000_000_000))
		}(), 0, false},
		{"huge_overflow", big.NewRat(10_000_000_000, 1), 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := RatToNanos(tc.rat)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("RatToNanos(%v) = (%d, %v), want (%d, %v)", tc.rat, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestNanosToMicros(t *testing.T) {
	cases := []struct {
		nanos int64
		want  int64
	}{
		{0, 0},
		{499, 0},
		{500, 1},
		{501, 1},
		{1000, 1},
		{1499, 1},
		{1500, 2},
		{2500, 3},
		{-499, 0},
		{-500, -1},
		{-1500, -2},
		{math.MaxInt64, 9_223_372_036_854_776},
	}
	for _, tc := range cases {
		if got := NanosToMicros(tc.nanos); got != tc.want {
			t.Errorf("NanosToMicros(%d) = %d, want %d", tc.nanos, got, tc.want)
		}
	}
}

func TestRatToNanos_SumRoundingBoundProperty(t *testing.T) {
	// Property: for N random non-negative rational USD costs,
	// |sum(RatToNanos(r_i)) - (sum(r_i) * 1e9)| <= 0.5 * N.
	rng := rand.New(rand.NewPCG(20261203, 9266))
	oneBillionRat := big.NewRat(1_000_000_000, 1)

	for trial := range 50 {
		const n = 100
		var sumNanos int64
		exactSum := new(big.Rat)

		for range n {
			// Generate random per-token-like costs: tokens * rate / 1e6, plus fractional denominators.
			num := rng.Int64N(50_000_000) // up to 50M
			denom := rng.Int64N(1_000_000_000) + 1
			r := big.NewRat(num, denom)

			nanos, ok := RatToNanos(r)
			if !ok {
				t.Fatalf("trial %d: unexpected overflow for %s", trial, r.RatString())
			}
			sumNanos += nanos
			exactSum.Add(exactSum, r)
		}

		exactNanos := new(big.Rat).Mul(exactSum, oneBillionRat)
		diff := new(big.Rat).Sub(big.NewRat(sumNanos, 1), exactNanos)
		diff.Abs(diff)

		maxErr := big.NewRat(n, 2) // 0.5 * N
		if diff.Cmp(maxErr) > 0 {
			t.Fatalf("trial %d: |sumNanos - exactSumNanos| = %s > %s",
				trial, FormatDecimalScale(diff, 6), FormatDecimalScale(maxErr, 6))
		}
	}
}
