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

package scm

import (
	"slices"
	"testing"

	"golang.org/x/crypto/ssh"
)

// TestBundledKnownHosts_PublishedFingerprints verifies that every bundled host
// key parses cleanly as a known_hosts entry and that its SHA256 fingerprint
// matches the provider's independently published documentation.
func TestBundledKnownHosts_PublishedFingerprints(t *testing.T) {
	// Published SHA256 fingerprints copied directly from provider docs,
	// separate from the public key blobs in known_hosts.go.
	cases := []struct {
		host       string
		port       int
		wantHost   string
		wantSHA256 map[string]string // keyType -> SHA256 fingerprint
	}{
		{
			host:     "github.com",
			port:     22,
			wantHost: "github.com",
			wantSHA256: map[string]string{
				"ssh-ed25519":         "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU",
				"ecdsa-sha2-nistp256": "SHA256:p2QAMXNIC1TJYWeIOttrVc98/R1BUFWu3/LiyKgUfQM",
				"ssh-rsa":             "SHA256:uNiVztksCsDhcc0u9e8BujQXVUpKZIDTMczCvj3tD2s",
			},
		},
		{
			host:     "gitlab.com",
			port:     22,
			wantHost: "gitlab.com",
			wantSHA256: map[string]string{
				"ssh-ed25519":         "SHA256:eUXGGm1YGsMAS7vkcx6JOJdOGHPem5gQp4taiCfCLB8",
				"ecdsa-sha2-nistp256": "SHA256:HbW3g8zUjNSksFbqTiUWPWg2Bq1x8xdGUrliXFzSnUw",
				"ssh-rsa":             "SHA256:ROQFvPThGrW4RuWLoL9tq9I9zJ42fK4XywyRtbOz/EQ",
			},
		},
		{
			host:     "altssh.gitlab.com",
			port:     443,
			wantHost: "[altssh.gitlab.com]:443",
			wantSHA256: map[string]string{
				"ssh-ed25519":         "SHA256:eUXGGm1YGsMAS7vkcx6JOJdOGHPem5gQp4taiCfCLB8",
				"ecdsa-sha2-nistp256": "SHA256:HbW3g8zUjNSksFbqTiUWPWg2Bq1x8xdGUrliXFzSnUw",
				"ssh-rsa":             "SHA256:ROQFvPThGrW4RuWLoL9tq9I9zJ42fK4XywyRtbOz/EQ",
			},
		},
		{
			host:     "bitbucket.org",
			port:     22,
			wantHost: "bitbucket.org",
			wantSHA256: map[string]string{
				"ssh-ed25519":         "SHA256:ybgmFkzwOSotHTHLJgHO0QN8L0xErw6vd0VhFA9m3SM",
				"ecdsa-sha2-nistp256": "SHA256:FC73VB6C4OQLSCrjEayhMp9UMxS97caD/Yyi2bhW/J0",
				"ssh-rsa":             "SHA256:46OSHA1Rmj8E8ERTC6xkNcmGOw9oFxYr0WF6zWW8l1E",
			},
		},
		{
			host:     "altssh.bitbucket.org",
			port:     443,
			wantHost: "[altssh.bitbucket.org]:443",
			wantSHA256: map[string]string{
				"ssh-ed25519":         "SHA256:ybgmFkzwOSotHTHLJgHO0QN8L0xErw6vd0VhFA9m3SM",
				"ecdsa-sha2-nistp256": "SHA256:FC73VB6C4OQLSCrjEayhMp9UMxS97caD/Yyi2bhW/J0",
				"ssh-rsa":             "SHA256:46OSHA1Rmj8E8ERTC6xkNcmGOw9oFxYr0WF6zWW8l1E",
			},
		},
		{
			host:     "ssh.dev.azure.com",
			port:     22,
			wantHost: "ssh.dev.azure.com",
			wantSHA256: map[string]string{
				"ssh-rsa": "SHA256:ohD8VZEXGWo6Ez8GSEJQ9WpafgLFsOfLOtGGQCQo6Og",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.wantHost, func(t *testing.T) {
			lines, ok := BundledKnownHosts(tc.host, tc.port)
			if !ok {
				t.Fatalf("BundledKnownHosts(%q, %d) returned ok=false, want true", tc.host, tc.port)
			}
			if len(lines) != len(tc.wantSHA256) {
				t.Fatalf("BundledKnownHosts(%q, %d) returned %d lines, want %d", tc.host, tc.port, len(lines), len(tc.wantSHA256))
			}

			seen := make(map[string]bool, len(lines))
			for _, line := range lines {
				_, hosts, pubKey, _, _, err := ssh.ParseKnownHosts([]byte(line))
				if err != nil {
					t.Fatalf("ParseKnownHosts(%q) error: %v", line, err)
				}
				if !slices.Equal(hosts, []string{tc.wantHost}) {
					t.Errorf("hosts = %q, want [%q]", hosts, tc.wantHost)
				}
				keyType := pubKey.Type()
				wantFP, exists := tc.wantSHA256[keyType]
				if !exists {
					t.Errorf("unexpected key type %q for %s", keyType, tc.wantHost)
					continue
				}
				if seen[keyType] {
					t.Errorf("duplicate key type %q for %s", keyType, tc.wantHost)
				}
				seen[keyType] = true
				gotFP := ssh.FingerprintSHA256(pubKey)
				if gotFP != wantFP {
					t.Errorf("%s %s fingerprint = %q, want %q", tc.wantHost, keyType, gotFP, wantFP)
				}
			}
		})
	}
}

func TestBundledKnownHosts_LookupBehavior(t *testing.T) {
	// Port 0 defaults to 22; host lookup is case-insensitive and trims whitespace.
	lines22, ok := BundledKnownHosts("github.com", 22)
	if !ok || len(lines22) == 0 {
		t.Fatalf("github.com:22 not found")
	}
	lines0, ok := BundledKnownHosts("  GitHub.COM  ", 0)
	if !ok || !slices.Equal(lines0, lines22) {
		t.Errorf("default port/case mismatch: got %v (ok=%v), want %v", lines0, ok, lines22)
	}

	// Unbundled hosts and mismatched ports return ok=false.
	misses := []struct {
		host string
		port int
	}{
		{"", 22},
		{"example.com", 22},
		{"github.com", 443},
		{"github.com", 2222},
		{"github.com", -1},
		{"github.com", 70000},
		{"gitlab.com", 443},
		{"altssh.gitlab.com", 22},
		{"altssh.gitlab.com", 0},
		{"bitbucket.org", 443},
		{"altssh.bitbucket.org", 22},
		{"altssh.bitbucket.org", 0},
		{"ssh.dev.azure.com", 443},
		{"dev.azure.com", 22},
	}
	for _, tc := range misses {
		lines, ok := BundledKnownHosts(tc.host, tc.port)
		if ok || len(lines) != 0 {
			t.Errorf("BundledKnownHosts(%q, %d) = (%v, %v), want (nil, false)", tc.host, tc.port, lines, ok)
		}
	}
}
