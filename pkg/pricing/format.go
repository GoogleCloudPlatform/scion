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

package pricing

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// FormatUSDMicros renders an integer micro-USD amount (1e-6 USD) as a
// human-readable USD string without floating-point accumulation:
//   - 0 -> "$0.00"
//   - sub-cent (<$0.01) -> 4 decimal places ("$0.0042"), or "<$0.0001" when < 50 micros
//   - >= $0.01 -> 2 decimal places with thousands separators ("$1,234.56")
func FormatUSDMicros(micros int64) string {
	if micros == 0 {
		return "$0.00"
	}
	neg := micros < 0
	var abs uint64
	if neg {
		if micros == math.MinInt64 {
			abs = 1 << 63
		} else {
			abs = uint64(-micros)
		}
	} else {
		abs = uint64(micros)
	}
	prefix := ""
	if neg {
		prefix = "-"
	}
	if abs < 10_000 {
		tenThousandths := (abs + 50) / 100
		if tenThousandths == 0 {
			return prefix + "<$0.0001"
		}
		if tenThousandths >= 100 {
			return prefix + "$0.01"
		}
		return fmt.Sprintf("%s$0.%04d", prefix, tenThousandths)
	}
	cents := abs / 10_000
	if abs%10_000 >= 5_000 {
		cents++
	}
	dollars := cents / 100
	remCents := cents % 100
	return fmt.Sprintf("%s$%s.%02d", prefix, formatCommaUint(dollars), remCents)
}

func formatCommaUint(n uint64) string {
	s := strconv.FormatUint(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + (len(s)-1)/3)
	rem := len(s) % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(s[:rem])
	for i := rem; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
