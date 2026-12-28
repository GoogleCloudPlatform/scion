// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package budget

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

// Quantity parsing for the free-form CPU and memory strings of an agent
// ResourceSpec (pkg/api ResourceList): the Kubernetes quantity subset in use
// by templates. Amounts are exact (math/big) and round upward to whole
// millicores or MiB, so a request is never under-charged by rounding.

var (
	bigMilli    = big.NewRat(1, 1000)
	bigMiB      = big.NewRat(1<<20, 1)
	bigMaxInt64 = new(big.Rat).SetInt64(math.MaxInt64)
)

var memorySuffixes = []struct {
	suffix string
	mult   *big.Rat
}{
	{"Ei", big.NewRat(1<<60, 1)},
	{"Pi", big.NewRat(1<<50, 1)},
	{"Ti", big.NewRat(1<<40, 1)},
	{"Gi", big.NewRat(1<<30, 1)},
	{"Mi", big.NewRat(1<<20, 1)},
	{"Ki", big.NewRat(1<<10, 1)},
	{"E", new(big.Rat).SetInt64(1e18)},
	{"P", new(big.Rat).SetInt64(1e15)},
	{"T", new(big.Rat).SetInt64(1e12)},
	{"G", new(big.Rat).SetInt64(1e9)},
	{"M", new(big.Rat).SetInt64(1e6)},
	{"k", new(big.Rat).SetInt64(1e3)},
	{"K", new(big.Rat).SetInt64(1e3)},
	{"m", bigMilli},
}

// MaxQuantityLen bounds the length of a quantity string. Longer input is
// refused before parsing and never echoed in the error.
const MaxQuantityLen = 64

// checkQuantityLen refuses quantities longer than MaxQuantityLen.
func checkQuantityLen(s string) error {
	if len(s) > MaxQuantityLen {
		return fmt.Errorf("%w: quantity longer than %d characters", ErrInvalidRequest, MaxQuantityLen)
	}
	return nil
}

// ParseCPUMillis parses a CPU quantity into millicores, rounding up: "500m"
// is 500, "1" is 1000, "1.5" is 1500, "0.0001" is 1. An empty string is 0
// (unspecified). Negative, non-numeric, malformed, overflowing or over-long
// (MaxQuantityLen) values are ErrInvalidRequest.
func ParseCPUMillis(s string) (int64, error) {
	if err := checkQuantityLen(s); err != nil {
		return 0, err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	num, mult := s, big.NewRat(1000, 1)
	if strings.HasSuffix(s, "m") {
		num, mult = strings.TrimSuffix(s, "m"), big.NewRat(1, 1)
	}
	return parseQuantity(s, num, mult)
}

// ParseMemoryMiB parses a memory quantity into MiB, rounding up: "2Gi" is
// 2048, "1.5Gi" is 1536, "100M" is 96, "1" (one byte) is 1. An empty string
// is 0 (unspecified). Negative, non-numeric, malformed, overflowing or
// over-long (MaxQuantityLen) values are ErrInvalidRequest.
func ParseMemoryMiB(s string) (int64, error) {
	if err := checkQuantityLen(s); err != nil {
		return 0, err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	num, mult := s, big.NewRat(1, 1)
	for _, suf := range memorySuffixes {
		if strings.HasSuffix(s, suf.suffix) {
			num, mult = strings.TrimSuffix(s, suf.suffix), suf.mult
			break
		}
	}
	return parseQuantity(s, num, new(big.Rat).Quo(mult, bigMiB))
}

// ParseRequest parses an agent ResourceSpec's requests into a Request. Both
// strings may be empty.
func ParseRequest(cpu, memory string) (Request, error) {
	c, err := ParseCPUMillis(cpu)
	if err != nil {
		return Request{}, err
	}
	m, err := ParseMemoryMiB(memory)
	if err != nil {
		return Request{}, err
	}
	return Request{CPUMillis: c, MemoryMiB: m}, nil
}

// isUnsignedDecimal reports whether s is digits with at most one decimal
// point and at least one digit ("1", "1.5", ".5", "2.").
func isUnsignedDecimal(s string) bool {
	digits, points := 0, 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			points++
		default:
			return false
		}
	}
	return digits > 0 && points <= 1
}

// parseQuantity parses the decimal num of quantity orig, scales it by mult
// and rounds up to an int64.
func parseQuantity(orig, num string, mult *big.Rat) (int64, error) {
	// Only an unsigned decimal with at most one point: big.Rat.SetString
	// would also accept signs, exponents, base prefixes and fractions.
	if !isUnsignedDecimal(num) {
		return 0, fmt.Errorf("%w: malformed quantity %q", ErrInvalidRequest, orig)
	}
	r, ok := new(big.Rat).SetString(num)
	if !ok {
		return 0, fmt.Errorf("%w: malformed quantity %q", ErrInvalidRequest, orig)
	}
	r.Mul(r, mult)
	if r.Cmp(bigMaxInt64) > 0 {
		return 0, fmt.Errorf("%w: quantity %q overflows", ErrInvalidRequest, orig)
	}
	// Ceiling division of numerator by denominator.
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("%w: quantity %q overflows", ErrInvalidRequest, orig)
	}
	return q.Int64(), nil
}
