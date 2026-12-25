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

package cmd

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/cliupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveUpdateHubSource_Precedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_HUB_PROFILE", "")
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")

	origHubEndpoint := hubEndpoint
	origHubProfile := hubProfileFlag
	t.Cleanup(func() {
		hubEndpoint = origHubEndpoint
		hubProfileFlag = origHubProfile
	})
	hubEndpoint = ""
	hubProfileFlag = ""

	// 1. Fails closed when nothing is configured.
	_, err := resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source: hub")
	assert.Contains(t, err.Error(), "--source github")

	// 2. Environment variable fallback (SCION_HUB_URL and SCION_HUB_ENDPOINT)
	// works when context.yaml has no current_hub.
	t.Setenv("SCION_HUB_URL", "http://127.0.0.1:9100")
	src, err := resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub}, "")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9100", src.(*cliupdate.HubSource).BaseURL)

	t.Setenv("SCION_HUB_ENDPOINT", "http://127.0.0.1:9101")
	src, err = resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub}, "")
	require.NoError(t, err)
	hubSrc, ok := src.(*cliupdate.HubSource)
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:9101", hubSrc.BaseURL)

	// 3. context.yaml current_hub overrides SCION_HUB_ENDPOINT.
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		c.CurrentHub = "primary"
		c.Hubs = map[string]*config.HubEntry{
			"primary": {Endpoint: "http://127.0.0.1:9102"},
			"corp":    {Endpoint: "http://127.0.0.1:9103"},
		}
		return nil
	}))

	src, err = resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub}, "")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9102", src.(*cliupdate.HubSource).BaseURL)

	// 4. cli.update.hub nickname overrides current_hub.
	src, err = resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub, Hub: "corp"}, "")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9103", src.(*cliupdate.HubSource).BaseURL)

	// Unknown cli.update.hub nickname fails closed (never falls back to current_hub or github).
	_, err = resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub, Hub: "nonexistent"}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonexistent")
	assert.Contains(t, err.Error(), "--source github")

	// 5. Explicit --hub-endpoint flag overrides cli.update.hub.
	src, err = resolveUpdateHubSource(&cliupdate.EffectiveConfig{Source: cliupdate.SourceHub, Hub: "corp"}, "http://127.0.0.1:9104")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9104", src.(*cliupdate.HubSource).BaseURL)
}
