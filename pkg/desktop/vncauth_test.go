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

package desktop

import (
	"encoding/hex"
	"testing"
)

// The expected value is produced by an independent implementation: OpenSSL
// DES-ECB (no padding) under the bit-reversed, zero-padded key
// cea6c64ea62e0000 derived from "secret", applied to challenge 00..0f.
func TestVNCAuthKnownAnswer(t *testing.T) {
	var ch [16]byte
	for i := range ch {
		ch[i] = byte(i)
	}
	got, err := vncAuthResponse(ch, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "ee22539f33a5983ec12f9c2edbc995dd"
	if hex.EncodeToString(got[:]) != want {
		t.Fatalf("response = %x, want %s", got, want)
	}
	// Passwords longer than 8 bytes use only the first 8.
	long, err := vncAuthResponse(ch, []byte("secretXYZ-ignored"))
	if err != nil {
		t.Fatal(err)
	}
	short, _ := vncAuthResponse(ch, []byte("secretXY"))
	if long != short {
		t.Fatal("password bytes beyond 8 must not affect the response")
	}
}

func TestVNCAuthRejectsEmptyPassword(t *testing.T) {
	if _, err := vncAuthResponse([16]byte{}, nil); err == nil {
		t.Fatal("empty password must be rejected")
	}
}
