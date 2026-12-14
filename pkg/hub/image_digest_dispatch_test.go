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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const testPinDigestClaude = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func setImageDigestPinningExperiment(t *testing.T, ops *opsettings.Store, on bool) {
	t.Helper()
	doc := `{"overrides":{"` + experiments.ImageDigestPinning + `":false}}`
	if on {
		doc = `{"overrides":{"` + experiments.ImageDigestPinning + `":true}}`
	}
	_, err := ops.Save(context.Background(), opsettings.SectionExperiments, json.RawMessage(doc), "test")
	require.NoError(t, err)
}

// TestDispatch_ImageDigests_AllPaths verifies that when a digest provider is
// active, create, start, resume, and restart all send HubAgentDefaults.ImageDigests
// and rewrite bundled scion-* :latest/untagged explicit images to @sha256:<digest>;
// when inactive (nil), the wire carries no ImageDigests and images are untouched.
func TestDispatch_ImageDigests_AllPaths(t *testing.T) {
	ctx := context.Background()
	d, client, ag := autoExposeDispatchFixture(t)
	ag.AppliedConfig = &store.AgentAppliedConfig{
		CreateInputs: &store.AgentCreateInputs{
			InlineConfig: &api.ScionConfig{Image: "scion-claude:latest"},
		},
	}
	d.SetImageRegistryProvider(func(string, string) string { return "ghcr.io/org" })

	digests := map[string]string{"scion-claude": testPinDigestClaude}
	d.SetImageDigestsProvider(func() map[string]string { return digests })

	wantImage := "ghcr.io/org/scion-claude@" + testPinDigestClaude

	req, err := d.buildCreateRequest(ctx, ag, "test")
	require.NoError(t, err)
	require.NotNil(t, req.Config)
	assert.Equal(t, wantImage, req.Config.Image, "create")
	require.NotNil(t, req.Config.HubAgentDefaults)
	assert.Equal(t, digests, req.Config.HubAgentDefaults.ImageDigests)

	// Broker decodes the same ImageDigests map.
	blob, err := json.Marshal(req.Config)
	require.NoError(t, err)
	var got runtimebroker.CreateAgentConfig
	require.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, digests, got.HubAgentDefaults.ResolvedImageDigests(), "broker side: %s", blob)

	require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
	require.NotNil(t, client.lastStartExtras.HubAgentDefaults)
	assert.Equal(t, digests, client.lastStartExtras.HubAgentDefaults.ImageDigests, "start")
	assert.Equal(t, wantImage, client.lastStartExtras.Image, "start")

	require.NoError(t, d.DispatchAgentStart(ctx, ag, "", true))
	require.NotNil(t, client.lastStartExtras.HubAgentDefaults)
	assert.Equal(t, digests, client.lastStartExtras.HubAgentDefaults.ImageDigests, "resume")
	assert.Equal(t, wantImage, client.lastStartExtras.Image, "resume")

	require.NoError(t, d.DispatchAgentRestart(ctx, ag))
	require.NotNil(t, client.lastRestartExtras.HubAgentDefaults)
	assert.Equal(t, digests, client.lastRestartExtras.HubAgentDefaults.ImageDigests, "restart")
	assert.Equal(t, wantImage, client.lastRestartExtras.Image, "restart")

	// Experiment off (provider returns nil): no rewrite, no HubAgentDefaults on wire.
	digests = nil
	req, err = d.buildCreateRequest(ctx, ag, "test")
	require.NoError(t, err)
	assert.Equal(t, "ghcr.io/org/scion-claude:latest", req.Config.Image)
	assert.Nil(t, req.Config.HubAgentDefaults)
	require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
	assert.Nil(t, client.lastStartExtras.HubAgentDefaults)
	assert.Equal(t, "ghcr.io/org/scion-claude:latest", client.lastStartExtras.Image)
	require.NoError(t, d.DispatchAgentRestart(ctx, ag))
	assert.Nil(t, client.lastRestartExtras.HubAgentDefaults)
	assert.Equal(t, "ghcr.io/org/scion-claude:latest", client.lastRestartExtras.Image)
}

// TestDispatch_ImageDigestsProvider_ExperimentGated verifies that the server
// wires the digest provider and gates it on hub.image_digest_pinning (off by
// default).
func TestDispatch_ImageDigestsProvider_ExperimentGated(t *testing.T) {
	srv, _, ops := newTestDBServerWithStore(t, createTestStore(t))
	srv.config.ImageDigestManifest = &versionskew.DigestManifest{
		Version: "1e823035",
		Digests: map[string]string{"scion-claude": testPinDigestClaude},
	}

	d := srv.CreateAuthenticatedDispatcher()
	require.NotNil(t, d.imageDigestsProvider, "CreateAuthenticatedDispatcher did not install imageDigestsProvider")
	assert.Nil(t, d.ImageDigests(), "off by default: no digests returned")

	setImageDigestPinningExperiment(t, ops, true)
	assert.Equal(t, map[string]string{"scion-claude": testPinDigestClaude}, d.ImageDigests(), "enabled: returns manifest digests")

	setImageDigestPinningExperiment(t, ops, false)
	assert.Nil(t, d.ImageDigests(), "disabled again: returns nil")
}

// TestNewServer_ImageDigestsFileValidation verifies Hub startup loads a valid
// manifest and rejects an invalid or missing manifest file.
func TestNewServer_ImageDigestsFileValidation(t *testing.T) {
	t.Run("valid manifest file loads at startup", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "digests.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"version":"1e823035","digests":{"scion-claude":"`+testPinDigestClaude+`"}}`), 0o600))
		cfg := DefaultServerConfig()
		cfg.ImageDigestsFile = p
		srv, err := New(cfg, createTestStore(t))
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close() })
		require.NotNil(t, srv.config.ImageDigestManifest)
		assert.Equal(t, testPinDigestClaude, srv.config.ImageDigestManifest.Digests["scion-claude"])
	})

	t.Run("invalid digest fails Hub startup", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"version":"1","digests":{"scion-claude":"sha256:short"}}`), 0o600))
		cfg := DefaultServerConfig()
		cfg.ImageDigestsFile = p
		_, err := New(cfg, createTestStore(t))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid image digests manifest")
	})

	t.Run("missing file fails Hub startup", func(t *testing.T) {
		cfg := DefaultServerConfig()
		cfg.ImageDigestsFile = filepath.Join(t.TempDir(), "missing.json")
		_, err := New(cfg, createTestStore(t))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid image digests manifest")
	})
}
