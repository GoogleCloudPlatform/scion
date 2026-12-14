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

package storage

import "testing"

type stubProviderStorage struct {
	Storage
	provider Provider
}

func (s *stubProviderStorage) Provider() Provider { return s.provider }

func TestParseProvider(t *testing.T) {
	tests := []struct {
		raw  string
		want Provider
	}{
		{"", ""},
		{"   \t\n ", ""},
		{"gcs", ProviderGCS},
		{"  GCS  ", ProviderGCS},
		{"S3", ProviderS3},
		{" s3\n", ProviderS3},
		{"local", ProviderLocal},
		{"Azure", ProviderAzure},
		{"custom", Provider("custom")},
	}
	for _, tt := range tests {
		if got := ParseProvider(tt.raw); got != tt.want {
			t.Errorf("ParseProvider(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestIsRemoteObjectProvider(t *testing.T) {
	tests := []struct {
		p    Provider
		want bool
	}{
		{ProviderGCS, true},
		{ProviderS3, true},
		{ProviderLocal, false},
		{ProviderAzure, false},
		{"", false},
		{Provider("unknown"), false},
	}
	for _, tt := range tests {
		if got := IsRemoteObjectProvider(tt.p); got != tt.want {
			t.Errorf("IsRemoteObjectProvider(%q) = %v, want %v", tt.p, got, tt.want)
		}
	}
}

func TestIsHAEligibleProvider(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{"gcs", true},
		{"  GCS ", true},
		{"s3", true},
		{" S3\t", true},
		{"local", false},
		{"azure", false},
		{"", false},
		{"   ", false},
		{"other", false},
	}
	for _, tt := range tests {
		if got := IsHAEligibleProvider(tt.raw); got != tt.want {
			t.Errorf("IsHAEligibleProvider(%q) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

func TestSupportsRemoteSignedURLs(t *testing.T) {
	tests := []struct {
		name string
		stor Storage
		want bool
	}{
		{"nil storage", nil, false},
		{"gcs", &stubProviderStorage{provider: ProviderGCS}, true},
		{"s3", &stubProviderStorage{provider: ProviderS3}, true},
		{"local", &stubProviderStorage{provider: ProviderLocal}, false},
		{"azure", &stubProviderStorage{provider: ProviderAzure}, false},
		{"empty provider", &stubProviderStorage{provider: ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SupportsRemoteSignedURLs(tt.stor); got != tt.want {
				t.Errorf("SupportsRemoteSignedURLs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestURIScheme(t *testing.T) {
	tests := []struct {
		p    Provider
		want string
	}{
		{ProviderGCS, "gs"},
		{ProviderS3, "s3"},
		{ProviderLocal, "file"},
		{ProviderAzure, "az"},
		{"", "gs"},
		{Provider("unknown"), "gs"},
	}
	for _, tt := range tests {
		if got := URIScheme(tt.p); got != tt.want {
			t.Errorf("URIScheme(%q) = %q, want %q", tt.p, got, tt.want)
		}
	}
}
