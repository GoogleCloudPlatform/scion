package pricing

import (
	"math/big"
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
