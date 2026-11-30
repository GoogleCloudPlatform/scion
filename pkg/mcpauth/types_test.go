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

package mcpauth

import "testing"

func TestNormalizeHTTPTransport(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"streamable-http", CanonicalHubTransport, true},
		{"STREAMABLE-HTTP", CanonicalHubTransport, true},
		{"http", CanonicalHubTransport, true},
		{"  HTTP  ", CanonicalHubTransport, true},
		{"sse", "", false},
		{"stdio", "", false},
		{"", "", false},
	}
	for _, tc := range tests {
		got, ok := NormalizeHTTPTransport(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeHTTPTransport(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestNativeClaudeTransport(t *testing.T) {
	if got := NativeClaudeTransport("streamable-http"); got != "http" {
		t.Errorf("got %q want http", got)
	}
	if got := NativeClaudeTransport("http"); got != "http" {
		t.Errorf("got %q want http", got)
	}
	if got := NativeClaudeTransport("sse"); got != "sse" {
		t.Errorf("got %q want sse", got)
	}
}

func TestNormalizeMCPAuthScope(t *testing.T) {
	for _, in := range []string{"", "global", " GLOBAL "} {
		hub, native, ok := NormalizeMCPAuthScope(in)
		if !ok || hub != CanonicalHubScope || native != NativeClaudeUserScope {
			t.Errorf("NormalizeMCPAuthScope(%q) = (%q, %q, %v), want (%q, %q, true)",
				in, hub, native, ok, CanonicalHubScope, NativeClaudeUserScope)
		}
	}
	for _, in := range []string{"project", "user", "local", "invalid"} {
		if _, _, ok := NormalizeMCPAuthScope(in); ok {
			t.Errorf("NormalizeMCPAuthScope(%q) = ok, want false", in)
		}
	}
}

func TestComputeConfigSHA256_NormalizesTransportAndTrailingSlash(t *testing.T) {
	a := ComputeConfigSHA256(ServerFingerprintInput{
		ServerName:   "auth-probe",
		Transport:    "streamable-http",
		URL:          "https://fixture.test/mcp",
		CallbackPort: 18541,
	})
	b := ComputeConfigSHA256(ServerFingerprintInput{
		ServerName:   "auth-probe",
		Transport:    "http",
		URL:          "https://fixture.test/mcp/",
		CallbackPort: 18541,
	})
	if a != b {
		t.Errorf("expected identical fingerprint across streamable-http and http: %s != %s", a, b)
	}
	c := ComputeConfigSHA256(ServerFingerprintInput{
		ServerName:   "auth-probe",
		Transport:    "streamable-http",
		URL:          "https://other.test/mcp",
		CallbackPort: 18541,
	})
	if a == c {
		t.Errorf("expected different fingerprint for different URL")
	}
}
