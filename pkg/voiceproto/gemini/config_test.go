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

package gemini

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

func TestValidateModel(t *testing.T) {
	valid := []string{
		"",
		"   ",
		DefaultModel,
		"gemini-2.5-flash-live",
		"gemini-4-live:preview_01",
	}
	for _, m := range valid {
		if err := ValidateModel(m); err != nil {
			t.Errorf("ValidateModel(%q) unexpected error: %v", m, err)
		}
	}

	invalid := []string{
		"models/gemini-4-live",
		"gemini-4-live?key=secret",
		"gemini-4-live\r\nX-Injected: 1",
		"gemini 4 live",
		strings.Repeat("a", MaxModelLength+1),
	}
	for _, m := range invalid {
		if err := ValidateModel(m); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("ValidateModel(%q) = %v, want ErrInvalidConfig", m, err)
		}
	}
}

func TestValidateVoiceName(t *testing.T) {
	valid := []string{
		"",
		"   ",
		"Aoede",
		"Puck",
		"en-US_voice.01",
		strings.Repeat("v", MaxVoiceNameLength),
	}
	for _, v := range valid {
		if err := ValidateVoiceName(v); err != nil {
			t.Errorf("ValidateVoiceName(%q) unexpected error: %v", v, err)
		}
	}

	invalid := []string{
		"voices/Aoede",
		"Aoede?key=secret",
		"Aoede\r\n",
		"Aoede\x00",
		"Aoede Kore",
		"<script>",
		"Aoede:v1",
		strings.Repeat("v", MaxVoiceNameLength+1),
	}
	for _, v := range invalid {
		if err := ValidateVoiceName(v); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("ValidateVoiceName(%q) = %v, want ErrInvalidConfig", v, err)
		}
	}

	// Config.normalized() validates VoiceName and rejects invalid values.
	if _, err := NewAdapter(Config{
		VoiceName:        "voices/Aoede",
		CredentialLookup: StaticCredentialLookup("test-key"),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("NewAdapter(invalid VoiceName) = %v, want ErrInvalidConfig", err)
	}
}

func TestIsCanonicalEndpointURL(t *testing.T) {
	if !IsCanonicalEndpointURL("") {
		t.Fatal("empty URL should be canonical (uses DefaultEndpointURL)")
	}
	if !IsCanonicalEndpointURL(DefaultEndpointURL) {
		t.Fatal("DefaultEndpointURL should be canonical")
	}
	rejected := []string{
		"ws://generativelanguage.googleapis.com/ws/foo",
		"wss://evil.example.com/ws/foo",
		"wss://generativelanguage.googleapis.com.evil.example/ws/foo",
		"wss://user:pass@generativelanguage.googleapis.com/ws/foo",
		"wss://generativelanguage.googleapis.com/ws/foo?key=secret",
		"wss://generativelanguage.googleapis.com/ws/foo?KEY=secret",
		"wss://generativelanguage.googleapis.com/ws/foo?api_key=secret",
		"wss://generativelanguage.googleapis.com/ws/foo?API_KEY=secret",
		"https://generativelanguage.googleapis.com/ws/foo",
	}
	for _, u := range rejected {
		if IsCanonicalEndpointURL(u) {
			t.Errorf("IsCanonicalEndpointURL(%q) = true, want false", u)
		}
	}
}

func TestConfigNormalized_RequireTLS_BlocksPrivateLoopbackMetadata(t *testing.T) {
	blocked := []string{
		"ws://127.0.0.1:8080/ws",
		"wss://localhost/ws",
		"wss://sub.localhost/ws",
		"wss://127.0.0.1/ws",
		"wss://[::1]/ws",
		"wss://169.254.169.254/latest/meta-data",
		"wss://10.0.0.1/ws",
		"wss://172.16.0.5/ws",
		"wss://192.168.1.10/ws",
		"wss://100.64.0.1/ws",
		"wss://[fc00::1]/ws",
		"wss://[fe80::1]/ws",
		"wss://user:secret@generativelanguage.googleapis.com/ws",
		"wss://generativelanguage.googleapis.com/ws?key=abc",
		"wss://generativelanguage.googleapis.com/ws?KEY=abc",
		"wss://generativelanguage.googleapis.com/ws?api_key=abc",
		"wss://generativelanguage.googleapis.com/ws?API_KEY=abc",
	}
	for _, u := range blocked {
		_, err := NewAdapter(Config{
			EndpointURL:      u,
			RequireTLS:       true,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("NewAdapter(RequireTLS=true, EndpointURL=%q) err = %v, want ErrInvalidConfig", u, err)
		}
	}
}

type staticResolver struct {
	ips []net.IPAddr
}

func (r staticResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	return r.ips, nil
}

func TestNewAdapter_RequireTLS_DialTimeSSRFProtection(t *testing.T) {
	a, err := NewAdapter(Config{
		EndpointURL:      DefaultEndpointURL,
		RequireTLS:       true,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter(DefaultEndpointURL, RequireTLS=true) failed: %v", err)
	}
	if a.dialer.NetDialContext == nil {
		t.Fatal("expected NetDialContext SSRF dialer to be configured when RequireTLS is true")
	}
	if a.dialer.Proxy != nil {
		t.Fatal("expected Proxy to be nil when RequireTLS is true")
	}

	// Verify SSRF transport blocks DNS resolution to metadata IP (DNS rebinding protection).
	tr := ssrfclient.NewTransport(ssrfclient.Config{
		Resolver: staticResolver{
			ips: []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}},
		},
	})
	a.dialer.NetDialContext = tr.DialContext
	err = a.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), ssrfclient.ErrBlockedAddress.Error()) {
		t.Fatalf("Connect() to metadata-resolved host = %v, want %v", err, ssrfclient.ErrBlockedAddress)
	}
}
