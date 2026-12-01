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

package clitime

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// nonPortableIANANames matches pkg/hub/timezone_validate.go: entries that
// time.LoadLocation accepts from embedded tzdata but that do not name a
// portable, specific IANA zone.
var nonPortableIANANames = map[string]bool{
	"Local":      true,
	"localtime":  true,
	"posixrules": true,
	"Factory":    true,
}

func isValidPortableIANA(tz string) bool {
	if tz == "" || nonPortableIANANames[tz] {
		return false
	}
	if strings.HasPrefix(tz, "right/") || strings.HasPrefix(tz, "posix/") {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// DetectLocalIANA returns the host's local IANA time zone name (for example
// "America/Los_Angeles"), or "" when none can be determined.
//
// Resolution order:
//  1. The TZ environment variable (with optional POSIX leading ":"). If TZ is
//     set to a non-empty value that is not a valid portable IANA name, "" is
//     returned without falling back to the system zone.
//  2. The /etc/localtime symlink target (extracting the path after "zoneinfo/").
//  3. /etc/timezone (used on Debian/Ubuntu when /etc/localtime is not a symlink).
//  4. time.Local.String() if it names a portable IANA zone (for example "UTC").
func DetectLocalIANA() string {
	localName := ""
	if time.Local != nil {
		localName = time.Local.String()
	}
	return detectLocalIANA(os.Getenv, os.Readlink, os.ReadFile, localName)
}

func detectLocalIANA(
	getenv func(string) string,
	readlink func(string) (string, error),
	readfile func(string) ([]byte, error),
	localName string,
) string {
	if rawTZ := strings.TrimSpace(getenv("TZ")); rawTZ != "" {
		tz := strings.TrimPrefix(rawTZ, ":")
		if isValidPortableIANA(tz) {
			return tz
		}
		return ""
	}

	if target, err := readlink("/etc/localtime"); err == nil {
		if tz := extractZoneinfoName(target); isValidPortableIANA(tz) {
			return tz
		}
	}

	if data, err := readfile("/etc/timezone"); err == nil {
		if tz := strings.TrimSpace(string(data)); isValidPortableIANA(tz) {
			return tz
		}
	}

	if isValidPortableIANA(localName) {
		return localName
	}
	return ""
}

// extractZoneinfoName extracts the IANA zone name from a /etc/localtime
// symlink target such as "/usr/share/zoneinfo/America/Los_Angeles" or
// "/var/db/timezone/zoneinfo/Europe/Berlin".
func extractZoneinfoName(target string) string {
	normalized := filepath.ToSlash(target)
	const marker = "zoneinfo/"
	idx := strings.LastIndex(normalized, marker)
	if idx < 0 {
		return ""
	}
	tz := strings.TrimPrefix(normalized[idx+len(marker):], "/")
	tz = strings.TrimPrefix(tz, "posix/")
	tz = strings.TrimPrefix(tz, "right/")
	return tz
}
