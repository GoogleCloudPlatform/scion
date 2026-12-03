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
	"math"
	"testing"
)

func TestFormatUSDMicros(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "$0.00"},
		{1, "<$0.0001"},
		{49, "<$0.0001"},
		{50, "$0.0001"},
		{4_200, "$0.0042"},
		{9_950, "$0.01"},
		{10_000, "$0.01"},
		{1_250_000, "$1.25"},
		{8_000_000, "$8.00"},
		{1_234_560_000, "$1,234.56"},
		{-1_250_000, "-$1.25"},
		{-1, "-<$0.0001"},
		{math.MaxInt64, "$9,223,372,036,854.78"},
		{math.MinInt64, "-$9,223,372,036,854.78"},
	}
	for _, tc := range cases {
		if got := FormatUSDMicros(tc.in); got != tc.want {
			t.Errorf("FormatUSDMicros(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
