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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	validDigestA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validDigestB = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestParseDigestManifest_Valid(t *testing.T) {
	raw := `{
		"version": "1e823035",
		"digests": {
			"scion-claude": "` + validDigestA + `",
			"scion-base": "` + validDigestB + `"
		}
	}`
	m, err := ParseDigestManifest([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDigestManifest failed: %v", err)
	}
	if m.Version != "1e823035" {
		t.Errorf("Version = %q, want %q", m.Version, "1e823035")
	}
	if len(m.Digests) != 2 {
		t.Fatalf("len(Digests) = %d, want 2", len(m.Digests))
	}
	if m.Digests["scion-claude"] != validDigestA {
		t.Errorf("scion-claude digest = %q, want %q", m.Digests["scion-claude"], validDigestA)
	}
	if m.Digests["scion-base"] != validDigestB {
		t.Errorf("scion-base digest = %q, want %q", m.Digests["scion-base"], validDigestB)
	}

	cloned := m.CloneDigests()
	cloned["scion-claude"] = "mutated"
	if m.Digests["scion-claude"] != validDigestA {
		t.Fatal("CloneDigests did not isolate caller mutations")
	}
}

func TestParseDigestManifest_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "bad JSON",
			raw:     `{not json`,
			wantErr: "invalid JSON",
		},
		{
			name:    "trailing garbage",
			raw:     `{"version":"1","digests":{"scion-base":"` + validDigestA + `"}} trailing`,
			wantErr: "trailing data",
		},
		{
			name:    "empty object",
			raw:     `{}`,
			wantErr: "no digests",
		},
		{
			name:    "empty digests map",
			raw:     `{"version":"1e823035","digests":{}}`,
			wantErr: "no digests",
		},
		{
			name:    "empty image key",
			raw:     `{"version":"1","digests":{"":"` + validDigestA + `"}}`,
			wantErr: "invalid image key",
		},
		{
			name:    "whitespace image key",
			raw:     `{"version":"1","digests":{" scion-claude ":"` + validDigestA + `"}}`,
			wantErr: "invalid image key",
		},
		{
			name:    "image key with tag",
			raw:     `{"version":"1","digests":{"scion-claude:latest":"` + validDigestA + `"}}`,
			wantErr: "invalid image key",
		},
		{
			name:    "image key with registry slash",
			raw:     `{"version":"1","digests":{"ghcr.io/org/scion-claude":"` + validDigestA + `"}}`,
			wantErr: "invalid image key",
		},
		{
			name:    "uppercase image key",
			raw:     `{"version":"1","digests":{"SCION-CLAUDE":"` + validDigestA + `"}}`,
			wantErr: "invalid image key",
		},
		{
			name:    "digest missing sha256 prefix",
			raw:     `{"version":"1","digests":{"scion-claude":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest wrong algorithm",
			raw:     `{"version":"1","digests":{"scion-claude":"sha512:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest too short",
			raw:     `{"version":"1","digests":{"scion-claude":"sha256:0123456789abcdef"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest too long",
			raw:     `{"version":"1","digests":{"scion-claude":"` + validDigestA + `a"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest uppercase hex rejected",
			raw:     `{"version":"1","digests":{"scion-claude":"sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest non-hex rejected",
			raw:     `{"version":"1","digests":{"scion-claude":"sha256:g123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}`,
			wantErr: "invalid digest",
		},
		{
			name:    "digest with whitespace rejected",
			raw:     `{"version":"1","digests":{"scion-claude":" ` + validDigestA + ` "}}`,
			wantErr: "invalid digest",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDigestManifest([]byte(tc.raw))
			if err == nil {
				t.Fatalf("ParseDigestManifest(%s): expected error containing %q, got nil", tc.name, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseDigestManifest(%s): err = %q, want substring %q", tc.name, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestLoadDigestManifest_FileCases(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, err := LoadDigestManifest(filepath.Join(t.TempDir(), "does-not-exist.json"))
		if err == nil {
			t.Fatal("expected error for missing file")
		}
	})

	t.Run("empty path", func(t *testing.T) {
		_, err := LoadDigestManifest("   ")
		if err == nil {
			t.Fatal("expected error for empty path")
		}
	})

	t.Run("valid file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "digests.json")
		body := `{"version":"1e823035","digests":{"scion-claude":"` + validDigestA + `"}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := LoadDigestManifest(p)
		if err != nil {
			t.Fatalf("LoadDigestManifest failed: %v", err)
		}
		if m.Digests["scion-claude"] != validDigestA {
			t.Fatalf("got %q, want %q", m.Digests["scion-claude"], validDigestA)
		}
	})

	t.Run("invalid file content", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(p, []byte(`{"digests":{"scion-claude":"sha256:bad"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadDigestManifest(p); err == nil {
			t.Fatal("expected error for bad digest in file")
		}
	})

	t.Run("nil manifest CloneDigests", func(t *testing.T) {
		var nilM *DigestManifest
		if got := nilM.CloneDigests(); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
		if err := ValidateDigestManifest(nil); err == nil {
			t.Fatal("expected error for nil manifest")
		}
	})
}
