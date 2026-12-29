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

package artifactpacks

import (
	"errors"
	"fmt"
	"strings"
)

// windowsDeviceNames lists reserved Windows DOS device basenames (case-insensitive,
// with or without an extension).
var windowsDeviceNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// ValidateRelativePath enforces the portable ASCII path contract from design.md:
//   - non-empty, <= MaxPathBytes (240)
//   - portable printable ASCII only (0x20..0x7E)
//   - no leading or trailing slash, no empty segments, no '.' or '..'
//   - no hidden segments (leading '.')
//   - no backslashes, colons, drive prefixes, or control characters
//   - no trailing spaces or trailing dots on any segment
//   - no Windows reserved device names (with or without extension)
//   - must round-trip cleanly through USTAR (name <= 100 or prefix <= 155 + "/" + name <= 100)
func ValidateRelativePath(p string) error {
	if p == "" {
		return errors.New("path is empty")
	}
	if len(p) > MaxPathBytes {
		return fmt.Errorf("path exceeds %d bytes", MaxPathBytes)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return errors.New("path must be relative without leading or trailing slash")
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c >= 0x7f {
			return fmt.Errorf("path contains non-portable or control byte 0x%02x", c)
		}
		if c == '\\' {
			return errors.New("path must not contain backslashes")
		}
		if c == ':' {
			return errors.New("path must not contain colons")
		}
	}

	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if seg == "" {
			return errors.New("path contains empty segment")
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("path contains forbidden dot segment %q", seg)
		}
		if seg[0] == '.' {
			return fmt.Errorf("path contains hidden segment %q", seg)
		}
		last := seg[len(seg)-1]
		if last == ' ' || last == '.' {
			return fmt.Errorf("path segment %q must not end with space or dot", seg)
		}
		base := seg
		if dot := strings.IndexByte(base, '.'); dot >= 0 {
			base = base[:dot]
		}
		if windowsDeviceNames[strings.ToUpper(base)] {
			return fmt.Errorf("path segment %q uses reserved Windows device name", seg)
		}
	}

	if !CanRoundTripUSTAR(p) {
		return errors.New("path cannot round-trip through USTAR header prefix/name fields")
	}
	return nil
}

// CanRoundTripUSTAR reports whether p fits into a POSIX USTAR header's 100-byte
// name field or (prefix <= 155) + "/" + (name <= 100) split.
func CanRoundTripUSTAR(p string) bool {
	if len(p) == 0 || len(p) > 256 {
		return false
	}
	if len(p) <= 100 {
		return true
	}
	// Find a '/' split where prefix is 1..155 bytes and name is 1..100 bytes.
	// Standard USTAR splits at a slash so prefix + "/" + name == p.
	minSlash := len(p) - 101 // ensures len(name) <= 100
	if minSlash < 1 {
		minSlash = 1
	}
	maxSlash := 155
	if maxSlash >= len(p)-1 {
		maxSlash = len(p) - 2
	}
	for i := maxSlash; i >= minSlash; i-- {
		if p[i] == '/' {
			return true
		}
	}
	return false
}

// SplitUSTARPath splits a validated path into USTAR (prefix, name) fields.
func SplitUSTARPath(p string) (prefix, name string, ok bool) {
	if len(p) <= 100 {
		return "", p, true
	}
	minSlash := len(p) - 101
	if minSlash < 1 {
		minSlash = 1
	}
	maxSlash := 155
	if maxSlash >= len(p)-1 {
		maxSlash = len(p) - 2
	}
	for i := maxSlash; i >= minSlash; i-- {
		if p[i] == '/' {
			return p[:i], p[i+1:], true
		}
	}
	return "", "", false
}
