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

//go:build unix

package commands

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClampSignedRlimit(t *testing.T) {
	cases := []struct {
		name string
		in   uint64
		want int64
	}{
		{name: "zero", in: 0, want: 0},
		{name: "typical", in: 64 << 20, want: 64 << 20},
		{name: "max_int64", in: math.MaxInt64, want: math.MaxInt64},
		{name: "max_int64_plus_one", in: uint64(math.MaxInt64) + 1, want: math.MaxInt64},
		{name: "max_uint64", in: math.MaxUint64, want: math.MaxInt64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, clampSignedRlimit(tc.in))
		})
	}
}

func TestNewRlimit(t *testing.T) {
	lim := newRlimit(1024, 2048)
	require.NotNil(t, lim)
	require.Equal(t, uint64(1024), uint64(lim.Cur))
	require.Equal(t, uint64(2048), uint64(lim.Max))
}
