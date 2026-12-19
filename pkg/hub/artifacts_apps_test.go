//go:build !no_sqlite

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

package hub

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactApp_HubWiringAndSigningKey(t *testing.T) {
	srv, _ := testServer(t)

	// Dedicated app binding signing key is initialized and distinct from
	// SecretKeyArtifactViewKey.
	require.True(t, srv.artifactAppBindingKeys.configured(), "artifactAppBindingKeys must be initialized")
	require.True(t, srv.artifactViewKeys.configured(), "artifactViewKeys must be initialized")
	assert.NotEqual(t, fixedKeyBytes(srv.artifactViewKeys), fixedKeyBytes(srv.artifactAppBindingKeys),
		"app binding key must never reuse artifact view signing key")

	// Signing with app binding key cannot verify under view key.
	appHost := newArtifactAppHost(srv)
	tok, _, err := artifacts.SignAppBinding(appHost.AppBindingKeys(), artifacts.AppBindingClaims{
		ViewerID:       "user-ada",
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ArtifactID:     "00000000-0000-4000-8000-000000000001",
		VersionID:      "00000000-0000-4000-8000-000000000002",
		Seq:            1,
		ManifestDigest: "digest-1",
		MountID:        "mount-1",
		Surface:        artifacts.AppSurfaceWeb,
	})
	require.NoError(t, err)
	viewAsApp := artifacts.AppBindingKeys{
		Ring:    srv.artifactViewKeys.ring,
		Purpose: srv.artifactViewKeys.purpose,
	}
	_, verr := artifacts.VerifyAppBinding(viewAsApp, tok)
	assert.ErrorIs(t, verr, artifacts.ErrAppBindingInvalid)

	// Dispatcher is wired and accepts a custom AppReferenceTransport.
	require.NotNil(t, srv.ArtifactAppDispatcher())
	srv.SetArtifactAppTransport(artifactapps.UnconfiguredTransport{})

	// Evaluate-only message policy seam returns nil when hub.message_policies is off.
	require.NoError(t, evaluateAppInputMessagePolicies(
		context.Background(), srv, "proj-1", "user-ada", "agent-1", "analyst", "explainVariance", `{"quarter":"Q4"}`,
	))
}
