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

package analyticsexport

import (
	"crypto/rand"
	"fmt"
	"io"
	"time"
)

const crockfordBase32 = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID generates a 26-character Crockford Base32 ULID encoding t's UTC
// millisecond timestamp (48 bits) and 80 bits of cryptographic randomness.
func NewULID(t time.Time) (string, error) {
	return newULID(t, rand.Reader)
}

func newULID(t time.Time, entropy io.Reader) (string, error) {
	ms := t.UTC().UnixMilli()
	if ms < 0 {
		return "", fmt.Errorf("ulid: negative timestamp %s", t.UTC().Format(time.RFC3339))
	}
	var b [16]byte
	// 48-bit big-endian millisecond timestamp in bytes 0..5.
	u := uint64(ms)
	b[0] = byte(u >> 40)
	b[1] = byte(u >> 32)
	b[2] = byte(u >> 24)
	b[3] = byte(u >> 16)
	b[4] = byte(u >> 8)
	b[5] = byte(u)

	// 80-bit randomness in bytes 6..15.
	if _, err := io.ReadFull(entropy, b[6:]); err != nil {
		return "", fmt.Errorf("ulid: read entropy: %w", err)
	}

	var out [26]byte
	// 10 timestamp characters (48 bits -> 2 leading zero bits + 48 bits = 50 bits).
	out[0] = crockfordBase32[(b[0]&224)>>5]
	out[1] = crockfordBase32[b[0]&31]
	out[2] = crockfordBase32[(b[1]&248)>>3]
	out[3] = crockfordBase32[((b[1]&7)<<2)|((b[2]&192)>>6)]
	out[4] = crockfordBase32[(b[2]&62)>>1]
	out[5] = crockfordBase32[((b[2]&1)<<4)|((b[3]&240)>>4)]
	out[6] = crockfordBase32[((b[3]&15)<<1)|((b[4]&128)>>7)]
	out[7] = crockfordBase32[(b[4]&124)>>2]
	out[8] = crockfordBase32[((b[4]&3)<<3)|((b[5]&224)>>5)]
	out[9] = crockfordBase32[b[5]&31]

	// 16 randomness characters (80 bits = 16 * 5 bits).
	out[10] = crockfordBase32[(b[6]&248)>>3]
	out[11] = crockfordBase32[((b[6]&7)<<2)|((b[7]&192)>>6)]
	out[12] = crockfordBase32[(b[7]&62)>>1]
	out[13] = crockfordBase32[((b[7]&1)<<4)|((b[8]&240)>>4)]
	out[14] = crockfordBase32[((b[8]&15)<<1)|((b[9]&128)>>7)]
	out[15] = crockfordBase32[(b[9]&124)>>2]
	out[16] = crockfordBase32[((b[9]&3)<<3)|((b[10]&224)>>5)]
	out[17] = crockfordBase32[b[10]&31]
	out[18] = crockfordBase32[(b[11]&248)>>3]
	out[19] = crockfordBase32[((b[11]&7)<<2)|((b[12]&192)>>6)]
	out[20] = crockfordBase32[(b[12]&62)>>1]
	out[21] = crockfordBase32[((b[12]&1)<<4)|((b[13]&240)>>4)]
	out[22] = crockfordBase32[((b[13]&15)<<1)|((b[14]&128)>>7)]
	out[23] = crockfordBase32[(b[14]&124)>>2]
	out[24] = crockfordBase32[((b[14]&3)<<3)|((b[15]&224)>>5)]
	out[25] = crockfordBase32[b[15]&31]

	return string(out[:]), nil
}

// IsValidULID reports whether s is a valid 26-character canonical Crockford
// Base32 ULID string.
func IsValidULID(s string) bool {
	if len(s) != 26 {
		return false
	}
	// First character encodes top 3 bits (max '7') to prevent 48-bit overflow.
	if s[0] > '7' || s[0] < '0' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		valid := (c >= '0' && c <= '9') ||
			(c >= 'A' && c <= 'Z' && c != 'I' && c != 'L' && c != 'O' && c != 'U')
		if !valid {
			return false
		}
	}
	return true
}
