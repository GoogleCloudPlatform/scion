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
	"crypto/des" //nolint:gosec // RFC 6143 §7.2.2 mandates DES for VNC Authentication.
	"errors"
)

// vncAuthChallengeLen is the VNC Authentication challenge and response size.
const vncAuthChallengeLen = 16

// maxVNCAuthPasswordLen is the number of significant password bytes in RFB
// VNC Authentication; longer passwords are truncated by the protocol.
const maxVNCAuthPasswordLen = 8

var errVNCAuthEmptyPassword = errors.New("RFB VNC authentication password is empty")

// vncAuthResponse computes the RFC 6143 §7.2.2 VNC Authentication response:
// the 16-byte challenge encrypted as two DES-ECB blocks under a key made of
// the first 8 password bytes (zero padded) with the bits of every key byte
// reversed. The password never appears in a returned error.
func vncAuthResponse(challenge [vncAuthChallengeLen]byte, password []byte) ([vncAuthChallengeLen]byte, error) {
	var out [vncAuthChallengeLen]byte
	if len(password) == 0 {
		return out, errVNCAuthEmptyPassword
	}
	var key [maxVNCAuthPasswordLen]byte
	copy(key[:], password)
	for i, b := range key {
		key[i] = reverseBits(b)
	}
	block, err := des.NewCipher(key[:]) //nolint:gosec // RFC 6143 §7.2.2 mandates DES.
	for i := range key {
		key[i] = 0
	}
	if err != nil {
		return out, errors.New("RFB VNC authentication key setup failed")
	}
	block.Encrypt(out[0:8], challenge[0:8])
	block.Encrypt(out[8:16], challenge[8:16])
	return out, nil
}

func reverseBits(b byte) byte {
	var r byte
	for i := 0; i < 8; i++ {
		r = r<<1 | b&1
		b >>= 1
	}
	return r
}
