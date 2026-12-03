package pricing

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

var (
	bigOneMillion = big.NewRat(1_000_000, 1)
	bigOneBillion = big.NewInt(1_000_000_000)
	bigTen        = big.NewInt(10)
	bigTwo        = big.NewInt(2)
	bigFive       = big.NewInt(5)
	bigZero       = big.NewInt(0)
	bigOne        = big.NewInt(1)

	// strictDecimalPattern accepts only plain base-10 decimals with optional
	// bounded scientific exponent (rejecting hex floats, underscores, slashes,
	// and arbitrarily huge exponents before passing to big.Rat.SetString).
	strictDecimalPattern = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d{1,3})?$`)
)

// ParseDecimal parses a strict base-10 decimal string (including bounded
// scientific notation such as "3.75e-06") into an exact *big.Rat without
// passing through float64.
func ParseDecimal(s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("pricing: empty decimal string")
	}
	if !strictDecimalPattern.MatchString(s) {
		return nil, fmt.Errorf("pricing: invalid decimal %q", s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("pricing: invalid decimal %q", s)
	}
	return r, nil
}

// PerTokenToPer1M converts an exact decimal string representing USD per single
// token (such as LiteLLM's "3.75e-06") into a canonical decimal string
// representing USD per 1,000,000 tokens (e.g. "3.75"). It rejects negative,
// empty, or non-numeric inputs.
func PerTokenToPer1M(perToken string) (string, error) {
	r, err := ParseDecimal(perToken)
	if err != nil {
		return "", err
	}
	if r.Sign() < 0 {
		return "", fmt.Errorf("pricing: negative per-token rate %q", perToken)
	}
	per1M := new(big.Rat).Mul(r, bigOneMillion)
	return FormatExactDecimal(per1M)
}

// FormatExactDecimal formats an exact terminating decimal rational (whose
// reduced denominator has only factors of 2 and 5) as a plain non-scientific
// decimal string with trailing fractional zeros stripped (e.g. "3", "1.25",
// "0.075"). Returns an error if r is nil or non-terminating in base 10.
func FormatExactDecimal(r *big.Rat) (string, error) {
	if r == nil {
		return "", errors.New("pricing: nil rational")
	}
	if r.Sign() == 0 {
		return "0", nil
	}
	denom := new(big.Int).Set(r.Denom())
	twos := 0
	for {
		var rem big.Int
		q, _ := new(big.Int).QuoRem(denom, bigTwo, &rem)
		if rem.Sign() != 0 {
			break
		}
		denom = q
		twos++
	}
	fives := 0
	for {
		var rem big.Int
		q, _ := new(big.Int).QuoRem(denom, bigFive, &rem)
		if rem.Sign() != 0 {
			break
		}
		denom = q
		fives++
	}
	if denom.Cmp(big.NewInt(1)) != 0 {
		return "", fmt.Errorf("pricing: rational %s is not a terminating base-10 decimal", r.RatString())
	}
	scale := twos
	if fives > scale {
		scale = fives
	}
	return formatDecimalFixed(r, scale, true), nil
}

// FormatDecimalScale formats r as a plain decimal string rounded half-up to at
// most scale fractional digits, trimming trailing fractional zeros.
func FormatDecimalScale(r *big.Rat, scale int) string {
	if r == nil || r.Sign() == 0 {
		return "0"
	}
	if scale < 0 {
		scale = 0
	}
	return formatDecimalFixed(r, scale, true)
}

func formatDecimalFixed(r *big.Rat, scale int, trimTrailingZeros bool) string {
	neg := r.Sign() < 0
	absRat := new(big.Rat).Abs(r)

	pow10 := new(big.Int).Exp(bigTen, big.NewInt(int64(scale)), nil)
	scaledNum := new(big.Int).Mul(absRat.Num(), pow10)
	denom := absRat.Denom()

	var q, rem big.Int
	q.QuoRem(scaledNum, denom, &rem)

	// Round half-up: if 2*rem >= denom, increment q.
	twiceRem := new(big.Int).Lsh(&rem, 1)
	if twiceRem.Cmp(denom) >= 0 {
		q.Add(&q, big.NewInt(1))
	}

	if q.Cmp(bigZero) == 0 {
		return "0"
	}

	digits := q.String()
	var intPart, fracPart string
	if scale == 0 {
		intPart = digits
	} else if len(digits) <= scale {
		intPart = "0"
		fracPart = strings.Repeat("0", scale-len(digits)) + digits
	} else {
		intPart = digits[:len(digits)-scale]
		fracPart = digits[len(digits)-scale:]
	}

	if trimTrailingZeros && fracPart != "" {
		fracPart = strings.TrimRight(fracPart, "0")
	}

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(intPart)
	if fracPart != "" {
		b.WriteByte('.')
		b.WriteString(fracPart)
	}
	return b.String()
}

// RatToNanos converts a non-negative USD rational into integer nano-USD
// (1e-9 USD) using round-half-up. It returns (0, false) when r is nil,
// negative, or overflows int64 after rounding.
func RatToNanos(r *big.Rat) (int64, bool) {
	if r == nil || r.Sign() < 0 {
		return 0, false
	}
	if r.Sign() == 0 {
		return 0, true
	}

	scaledNum := new(big.Int).Mul(r.Num(), bigOneBillion)
	denom := r.Denom()

	var q, rem big.Int
	q.QuoRem(scaledNum, denom, &rem)

	// Round half-up: if 2*rem >= denom, increment q.
	twiceRem := new(big.Int).Lsh(&rem, 1)
	if twiceRem.Cmp(denom) >= 0 {
		q.Add(&q, bigOne)
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// NanosToMicros converts integer nano-USD (1e-9 USD) to integer micro-USD
// (1e-6 USD) using round-half-up (half away from zero for negative inputs).
func NanosToMicros(nanos int64) int64 {
	q := nanos / 1000
	rem := nanos % 1000
	if rem >= 500 {
		return q + 1
	}
	if rem <= -500 {
		return q - 1
	}
	return q
}
