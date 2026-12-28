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
	"errors"
	"strings"
	"testing"
)

func TestValidateGuestImageRef(t *testing.T) {
	hex := strings.Repeat("ab12", 16)
	cases := []struct {
		name string
		ref  string
		ok   bool
	}{
		{"digest pinned", "ghcr.io/org/scion-desktop-linux@sha256:" + hex, true},
		{"registry with port", "localhost:5000/scion-desktop-linux@sha256:" + hex, true},
		{"floating tag", "ghcr.io/org/scion-desktop-linux:latest", false},
		{"tag and digest", "ghcr.io/org/scion-desktop-linux:v1@sha256:" + hex, false},
		{"no tag no digest", "ghcr.io/org/scion-desktop-linux", false},
		{"empty", "", false},
		{"short digest", "ghcr.io/org/x@sha256:" + hex[:63], false},
		{"long digest", "ghcr.io/org/x@sha256:" + hex + "0", false},
		{"uppercase hex", "ghcr.io/org/x@sha256:" + strings.ToUpper(hex), false},
		{"non hex", "ghcr.io/org/x@sha256:" + strings.Repeat("g", 64), false},
		{"other algorithm", "ghcr.io/org/x@sha512:" + hex, false},
		{"digest only", "@sha256:" + hex, false},
		{"no repository path", "x@sha256:" + hex, false},
		{"whitespace", " ghcr.io/org/x@sha256:" + hex, false},
		{"trailing newline", "ghcr.io/org/x@sha256:" + hex + "\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGuestImageRef(tc.ref)
			if tc.ok && err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("want rejected: %q", tc.ref)
			}
		})
	}
}

func TestResolveGuestImageFailsClosedWhenUnpinned(t *testing.T) {
	if _, err := resolveGuestImage(""); !errors.Is(err, ErrGuestImageNotPinned) {
		t.Fatalf("want ErrGuestImageNotPinned, got %v", err)
	}
	if _, err := resolveGuestImage("ghcr.io/org/x:latest"); err == nil || errors.Is(err, ErrGuestImageNotPinned) {
		t.Fatalf("floating tag must be rejected as invalid, got %v", err)
	}
	ref := "ghcr.io/org/x@sha256:" + strings.Repeat("0", 64)
	if got, err := resolveGuestImage(ref); err != nil || got != ref {
		t.Fatalf("got %q, %v", got, err)
	}
}

// The shipped constant must be either the unpublished placeholder or a valid
// digest pin; never a tag.
func TestShippedGuestImageRefIsPlaceholderOrDigest(t *testing.T) {
	if GuestImageRef == "" {
		if _, err := GuestImage(); !errors.Is(err, ErrGuestImageNotPinned) {
			t.Fatalf("placeholder must fail closed, got %v", err)
		}
		return
	}
	if err := ValidateGuestImageRef(GuestImageRef); err != nil {
		t.Fatalf("GuestImageRef must be a digest pin: %v", err)
	}
}
