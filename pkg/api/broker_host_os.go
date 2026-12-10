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

package api

import "strings"

// MaxBrokerHostOSLen is the maximum length in bytes of a normalised Runtime
// Broker host OS token (e.g. "linux", "darwin", "windows"). Any longer input
// is rejected to empty rather than truncated.
const MaxBrokerHostOSLen = 32

// NormalizeBrokerHostOS validates and normalises a Runtime Broker reported
// host OS string (runtime.GOOS) into a bounded lowercase ASCII token.
//
// Host OS is self-reported compatibility and operational metadata only. It
// must never be used as a security or isolation boundary, and no authorization
// decision may depend on it.
//
// Rules:
//   - Leading and trailing ASCII whitespace (' ', '\t', '\r', '\n') is trimmed.
//   - ASCII uppercase letters ('A'-'Z') are folded to lowercase ('a'-'z').
//   - The resulting token must be 1..MaxBrokerHostOSLen bytes long, start with
//     an ASCII lowercase letter ('a'-'z'), and contain only ASCII lowercase
//     letters, digits, '-' or '_' ([a-z][a-z0-9_-]*).
//   - The literal placeholder "unknown" normalises to "".
//   - Any input that violates these rules (empty, oversized, non-ASCII,
//     control characters, internal whitespace, punctuation) returns "".
func NormalizeBrokerHostOS(raw string) string {
	s := strings.Trim(raw, " \t\r\n")
	if len(s) == 0 || len(s) > MaxBrokerHostOSLen {
		return ""
	}
	var buf [MaxBrokerHostOSLen]byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if i == 0 {
			if c < 'a' || c > 'z' {
				return ""
			}
		} else {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return ""
			}
		}
		buf[i] = c
	}
	out := string(buf[:len(s)])
	if out == "unknown" {
		return ""
	}
	return out
}

// BrokerHostOSCompatible reports whether a broker's reported host OS matches
// one of the allowed OS tokens. It fails closed: an empty, unknown, or
// malformed reported value always returns false (treated as not known
// compatible), as does an empty allowed list.
//
// Host OS is compatibility metadata only; never use this helper as a security,
// isolation, or authorization gate.
func BrokerHostOSCompatible(reported string, allowed ...string) bool {
	norm := NormalizeBrokerHostOS(reported)
	if norm == "" {
		return false
	}
	for _, a := range allowed {
		if want := NormalizeBrokerHostOS(a); want != "" && norm == want {
			return true
		}
	}
	return false
}
