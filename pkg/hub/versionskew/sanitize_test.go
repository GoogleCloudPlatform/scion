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

package versionskew

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestBoundedPrintable(t *testing.T) {
	if got := BoundedPrintable("v1.2.3\x00\n\t\x7f-rc1", 64); got != "v1.2.3-rc1" {
		t.Fatalf("BoundedPrintable stripped control chars = %q, want %q", got, "v1.2.3-rc1")
	}
	long := strings.Repeat("a", 100)
	if got := BoundedPrintable(long, 64); len(got) != 64 {
		t.Fatalf("BoundedPrintable len = %d, want 64", len(got))
	}
	if got := BoundedPrintable("abc", 0); got != "" {
		t.Fatalf("BoundedPrintable max=0 = %q, want empty", got)
	}
}

func TestSanitizeReportedRuntime(t *testing.T) {
	if got := SanitizeReportedRuntime(nil); got != nil {
		t.Fatalf("SanitizeReportedRuntime(nil) = %+v, want nil", got)
	}
	if got := SanitizeReportedRuntime(&api.AgentReportedRuntime{
		ImageVersion: "\x00\n   ",
		Capabilities: []string{"INVALID", "-leading-dash", "has space"},
	}); got != nil {
		t.Fatalf("all-invalid runtime = %+v, want nil", got)
	}

	// Build 40 valid capabilities plus invalid & duplicate ones.
	rawCaps := []string{"netns-setup", "netns-setup", "BAD_UPPER", "_bad", "cap.dot", strings.Repeat("x", 49)}
	for i := 0; i < 40; i++ {
		rawCaps = append(rawCaps, fmt.Sprintf("cap_%02d", i))
	}
	maxCap := strings.Repeat("a", 48) // exactly 48 chars: valid
	rawCaps = append([]string{maxCap}, rawCaps...)

	got := SanitizeReportedRuntime(&api.AgentReportedRuntime{
		ImageVersion:     "  " + strings.Repeat("v", 80) + "\n",
		ImageRevision:    "1e823035\x1b[31m",
		SciontoolVersion: "v0.12.0\t",
		Capabilities:     rawCaps,
	})
	if got == nil {
		t.Fatal("SanitizeReportedRuntime returned nil, want non-nil")
	}
	if len(got.ImageVersion) != 62 { // 2 leading spaces counted in 64-byte slice, then trimmed
		t.Fatalf("ImageVersion len = %d (%q), want 62", len(got.ImageVersion), got.ImageVersion)
	}
	if got.ImageRevision != "1e823035[31m" {
		t.Fatalf("ImageRevision = %q, want %q", got.ImageRevision, "1e823035[31m")
	}
	if got.SciontoolVersion != "v0.12.0" {
		t.Fatalf("SciontoolVersion = %q, want %q", got.SciontoolVersion, "v0.12.0")
	}
	if len(got.Capabilities) != MaxReportedCapabilities {
		t.Fatalf("len(Capabilities) = %d, want %d", len(got.Capabilities), MaxReportedCapabilities)
	}
	if got.Capabilities[0] != maxCap || got.Capabilities[1] != "netns-setup" || got.Capabilities[2] != "cap_00" {
		t.Fatalf("unexpected Capabilities prefix: %v", got.Capabilities[:3])
	}
}

func TestSanitizeStartupWarnings(t *testing.T) {
	if got := SanitizeStartupWarnings(nil); got != nil {
		t.Fatalf("SanitizeStartupWarnings(nil) = %v, want nil", got)
	}
	if got := SanitizeStartupWarnings([]string{"", "   \n\t\x00"}); got != nil {
		t.Fatalf("all-empty warnings = %v, want nil", got)
	}

	in := make([]string, 0, 15)
	in = append(in, "  \x00skip-me-empty\n") // becomes "skip-me-empty"
	in = append(in, "\x00\n  ")              // skipped
	for i := 0; i < 12; i++ {
		in = append(in, fmt.Sprintf("warn-%02d-%s", i, strings.Repeat("z", 300)))
	}
	got := SanitizeStartupWarnings(in)
	if len(got) != MaxStartupWarnings {
		t.Fatalf("len(got) = %d, want %d", len(got), MaxStartupWarnings)
	}
	if got[0] != "skip-me-empty" {
		t.Fatalf("got[0] = %q, want %q", got[0], "skip-me-empty")
	}
	if len(got[1]) != MaxStartupWarningBytes {
		t.Fatalf("len(got[1]) = %d, want %d", len(got[1]), MaxStartupWarningBytes)
	}
}

func TestSanitizeImageDigest(t *testing.T) {
	valid := "sha256:" + strings.Repeat("0123456789abcdef", 4)
	if got := SanitizeImageDigest("  " + valid + "\n"); got != valid {
		t.Fatalf("SanitizeImageDigest(valid) = %q, want %q", got, valid)
	}
	invalid := []string{
		"",
		"sha256:short",
		"sha256:" + strings.Repeat("A", 64), // uppercase hex rejected
		"sha512:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("a", 65),
		"sha256:" + strings.Repeat("g", 64),
		"repo@sha256:" + strings.Repeat("a", 64),
	}
	for _, raw := range invalid {
		if got := SanitizeImageDigest(raw); got != "" {
			t.Errorf("SanitizeImageDigest(%q) = %q, want empty", raw, got)
		}
	}
}
