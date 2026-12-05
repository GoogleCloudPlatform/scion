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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestValidatePublicIngressURL(t *testing.T) {
	got, err := ValidatePublicIngressURL("")
	require.NoError(t, err)
	assert.Empty(t, got)

	for _, tc := range []struct {
		raw, want string
	}{
		{"https://public.example.com", "https://public.example.com"},
		{"HTTPS://PUBLIC.EXAMPLE.COM:443/", "https://public.example.com"},
		{"https://public.example.com:8443", "https://public.example.com:8443"},
		{"http://localhost:8080", "http://localhost:8080"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080"},
	} {
		got, err := ValidatePublicIngressURL(tc.raw)
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.want, got, tc.raw)
	}

	for _, bad := range []string{
		"http://public.example.com",
		"https://public.example.com/path",
		"https://public.example.com?a=1",
		"https://public.example.com#frag",
		"https://user:pass@public.example.com",
		"https://[::1]:8443",
		"ftp://public.example.com",
		"public.example.com",
	} {
		_, err := ValidatePublicIngressURL(bad)
		require.Error(t, err, bad)
		assert.True(t, strings.HasPrefix(err.Error(), HubPublicIngressURLKey+": "), err.Error())
	}
}

func TestValidatePublicIngressDisabledCategories(t *testing.T) {
	require.NoError(t, ValidatePublicIngressDisabledCategories(nil))
	require.NoError(t, ValidatePublicIngressDisabledCategories([]string{"health", "oidc", "webhooks"}))

	err := ValidatePublicIngressDisabledCategories([]string{"oidc", "bogus"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), HubPublicIngressDisabledCategoriesKey)
}

func TestPublicIngress_V1YAMLRoundTripAndSchema(t *testing.T) {
	const sampleYAML = `schema_version: "1"
server:
  hub:
    public_ingress:
      url: https://public.example.com
      disabled_categories:
        - oidc
`
	errs, err := ValidateSettings([]byte(sampleYAML), "1")
	require.NoError(t, err)
	assert.Empty(t, errs)

	var v1 V1ServerConfig
	require.NoError(t, yaml.Unmarshal([]byte("hub:\n  public_ingress:\n    url: https://public.example.com\n    disabled_categories:\n      - oidc\n"), &v1))
	require.NotNil(t, v1.Hub)
	require.NotNil(t, v1.Hub.PublicIngress)
	assert.Equal(t, "https://public.example.com", v1.Hub.PublicIngress.URL)
	assert.Equal(t, []string{"oidc"}, v1.Hub.PublicIngress.DisabledCategories)

	gc := ConvertV1ServerToGlobalConfig(&v1)
	assert.Equal(t, "https://public.example.com", gc.Hub.PublicIngress.URL)
	assert.Equal(t, []string{"oidc"}, gc.Hub.PublicIngress.DisabledCategories)

	back := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, back.Hub)
	require.NotNil(t, back.Hub.PublicIngress)
	assert.Equal(t, "https://public.example.com", back.Hub.PublicIngress.URL)
	assert.Equal(t, []string{"oidc"}, back.Hub.PublicIngress.DisabledCategories)

	// Unset stays nil in V1.
	emptyGC := ConvertV1ServerToGlobalConfig(&V1ServerConfig{Hub: &V1ServerHubConfig{}})
	emptyBack := ConvertGlobalToV1ServerConfig(emptyGC)
	assert.Nil(t, emptyBack.Hub.PublicIngress)
}
