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

package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateHarnessConfigLogoPath_Valid(t *testing.T) {
	cases := []struct {
		raw      string
		wantPath string
		wantMIME string
	}{
		{"logo.svg", "logo.svg", "image/svg+xml"},
		{"logo.png", "logo.png", "image/png"},
		{"logo.webp", "logo.webp", "image/webp"},
		{"logo.jpg", "logo.jpg", "image/jpeg"},
		{"logo.jpeg", "logo.jpeg", "image/jpeg"},
		{"logo.gif", "logo.gif", "image/gif"},
		{"assets/badge.PNG", "assets/badge.PNG", "image/png"},
		{"nested/dir/icon.svg", "nested/dir/icon.svg", "image/svg+xml"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			p, mime, err := ValidateHarnessConfigLogoPath(tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPath, p)
			assert.Equal(t, tc.wantMIME, mime)
		})
	}
}

func TestValidateHarnessConfigLogoPath_Rejected(t *testing.T) {
	rejected := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"http URL", "http://example.com/logo.png"},
		{"https URL", "https://example.com/logo.svg"},
		{"HTTPS uppercase", "HTTPS://example.com/logo.svg"},
		{"file URI", "file:///etc/passwd.png"},
		{"gs URI", "gs://bucket/logo.png"},
		{"s3 URI", "s3://bucket/logo.png"},
		{"az URI", "az://container/logo.png"},
		{"data URI", "data:image/png;base64,iVBORw0KGgo="},
		{"javascript URI", "javascript:alert(1)"},
		{"custom scheme", "ftp://example.com/logo.png"},
		{"leading slash", "/logo.png"},
		{"absolute path", "/etc/logo.png"},
		{"dotdot root", "../logo.png"},
		{"dotdot nested", "assets/../../logo.png"},
		{"dot prefix", "./logo.png"},
		{"double slash", "assets//logo.png"},
		{"trailing slash", "assets/"},
		{"backslash", `assets\logo.png`},
		{"nul byte", "logo\x00.png"},
		{"space", "my logo.png"},
		{"newline", "logo.png\n"},
		{"unsupported ext txt", "logo.txt"},
		{"unsupported ext html", "logo.html"},
		{"unsupported ext ico", "logo.ico"},
		{"no extension", "logo"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ValidateHarnessConfigLogoPath(tc.raw)
			assert.Error(t, err, "expected error for %q", tc.raw)
		})
	}
}

func TestResolveBrandingWithDefaults_PrecedenceAndBudget(t *testing.T) {
	svgA := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6" fill="#111"/></svg>`
	svgB := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16" fill="#222"/></svg>`
	dataA := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svgA))
	dataB := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svgB))

	t.Run("package default resolves when no admin override", func(t *testing.T) {
		resolved, errs := ResolveBrandingWithDefaults(nil, map[string]string{
			"custom-h": dataA,
		})
		require.Empty(t, errs)
		require.NotNil(t, resolved)
		assert.Contains(t, resolved.HarnessIcons["custom-h"], "/brand/harness/custom-h?v=")
		assert.Equal(t, []byte(svgA), resolved.HarnessAssets["custom-h"].Data)
		// Pre-auth Public() must omit harnessIcons; PublicAuthenticated() includes it.
		assert.Nil(t, resolved.Public())
		pubAuth := resolved.PublicAuthenticated()
		require.NotNil(t, pubAuth)
		assert.Equal(t, resolved.HarnessIcons, pubAuth.HarnessIcons)
	})

	t.Run("admin override wins over package default", func(t *testing.T) {
		cfg := &BrandingConfig{
			HarnessIcons: map[string]string{
				"custom-h": dataB,
			},
		}
		resolved, errs := ResolveBrandingWithDefaults(cfg, map[string]string{
			"custom-h": dataA,
			"other-h":  dataA,
		})
		require.Empty(t, errs)
		assert.Equal(t, []byte(svgB), resolved.HarnessAssets["custom-h"].Data)
		assert.Equal(t, []byte(svgA), resolved.HarnessAssets["other-h"].Data)
	})

	t.Run("corrupt package default is skipped without failing admin branding", func(t *testing.T) {
		cfg := &BrandingConfig{
			Name: "Acme Hub",
			HarnessIcons: map[string]string{
				"admin-h": dataB,
			},
		}
		resolved, errs := ResolveBrandingWithDefaults(cfg, map[string]string{
			"bad key":  dataA,
			"bad-svg":  "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)),
			"good-pkg": dataA,
		})
		require.Empty(t, errs)
		assert.Equal(t, "Acme Hub", resolved.Name)
		assert.Contains(t, resolved.HarnessAssets, "admin-h")
		assert.Contains(t, resolved.HarnessAssets, "good-pkg")
		assert.NotContains(t, resolved.HarnessAssets, "bad key")
		assert.NotContains(t, resolved.HarnessAssets, "bad-svg")
	})

	t.Run("package defaults respect MaxBrandHarnessIcons cap without displacing admin overrides", func(t *testing.T) {
		cfg := &BrandingConfig{
			HarnessIcons: map[string]string{
				"z-admin": dataB,
			},
		}
		pkg := make(map[string]string, MaxBrandHarnessIcons+5)
		for i := 0; i < MaxBrandHarnessIcons+5; i++ {
			k := "pkg-" + strings.Repeat("a", 1) + "-" + string(rune('a'+(i/26))) + string(rune('a'+(i%26)))
			pkg[k] = dataA
		}
		resolved, errs := ResolveBrandingWithDefaults(cfg, pkg)
		require.Empty(t, errs)
		assert.Len(t, resolved.HarnessIcons, MaxBrandHarnessIcons)
		assert.Contains(t, resolved.HarnessIcons, "z-admin")
		assert.Equal(t, []byte(svgB), resolved.HarnessAssets["z-admin"].Data)
	})
}
