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
	"errors"
	"testing"
)

func TestDetectLocalIANA(t *testing.T) {
	noLink := func(string) (string, error) { return "", errors.New("not a symlink") }
	noFile := func(string) ([]byte, error) { return nil, errors.New("not found") }
	linkTo := func(target string) func(string) (string, error) {
		return func(string) (string, error) { return target, nil }
	}
	fileWith := func(content string) func(string) ([]byte, error) {
		return func(string) ([]byte, error) { return []byte(content), nil }
	}

	tests := []struct {
		name      string
		tzEnv     string
		readlink  func(string) (string, error)
		readfile  func(string) ([]byte, error)
		localName string
		want      string
	}{
		{
			name:     "valid TZ env wins over localtime",
			tzEnv:    "America/Los_Angeles",
			readlink: linkTo("/usr/share/zoneinfo/Europe/Berlin"),
			readfile: noFile,
			want:     "America/Los_Angeles",
		},
		{
			name:     "POSIX leading colon TZ env",
			tzEnv:    ":Europe/Berlin",
			readlink: noLink,
			readfile: noFile,
			want:     "Europe/Berlin",
		},
		{
			name:     "invalid TZ env returns empty without falling back to localtime",
			tzEnv:    "Not/A/Zone",
			readlink: linkTo("/usr/share/zoneinfo/Europe/Berlin"),
			readfile: fileWith("Europe/Berlin\n"),
			want:     "",
		},
		{
			name:     "non-portable TZ=Local returns empty",
			tzEnv:    "Local",
			readlink: linkTo("/usr/share/zoneinfo/Europe/Berlin"),
			readfile: noFile,
			want:     "",
		},
		{
			name:     "non-portable TZ=posix/Asia/Tokyo returns empty",
			tzEnv:    "posix/Asia/Tokyo",
			readlink: noLink,
			readfile: noFile,
			want:     "",
		},
		{
			name:     "localtime symlink Linux",
			readlink: linkTo("/usr/share/zoneinfo/America/New_York"),
			readfile: noFile,
			want:     "America/New_York",
		},
		{
			name:     "localtime symlink macOS",
			readlink: linkTo("/var/db/timezone/zoneinfo/Asia/Tokyo"),
			readfile: noFile,
			want:     "Asia/Tokyo",
		},
		{
			name:     "localtime symlink with posix prefix stripped",
			readlink: linkTo("/usr/share/zoneinfo/posix/Europe/London"),
			readfile: noFile,
			want:     "Europe/London",
		},
		{
			name:     "fallback to /etc/timezone",
			readlink: noLink,
			readfile: fileWith("Europe/Paris\n"),
			want:     "Europe/Paris",
		},
		{
			name:      "fallback to localName UTC",
			readlink:  noLink,
			readfile:  noFile,
			localName: "UTC",
			want:      "UTC",
		},
		{
			name:      "localName Local returns empty",
			readlink:  noLink,
			readfile:  noFile,
			localName: "Local",
			want:      "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(k string) string {
				if k == "TZ" {
					return tc.tzEnv
				}
				return ""
			}
			got := detectLocalIANA(getenv, tc.readlink, tc.readfile, tc.localName)
			if got != tc.want {
				t.Errorf("detectLocalIANA() = %q, want %q", got, tc.want)
			}
		})
	}
}
