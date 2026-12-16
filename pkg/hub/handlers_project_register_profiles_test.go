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
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Capabilities on the deprecated embedded-broker register path
// (POST /api/v1/projects/register with a "broker" object): a re-register that
// sends none keeps the stored capabilities, and capabilities it sends replace
// them.

func TestProjectRegisterEmbeddedBroker_ReregisterWithoutCapabilitiesKeepsStored(t *testing.T) {
	srv, s := testServer(t)
	owner := newHubMemberUser(t, s, "register-caps-owner-e")
	broker := registerBrokerTestExistingBroker(t, s, "register-caps-name-e", owner.ID)
	broker.Capabilities = &store.BrokerCapabilities{WebPTY: true, Sync: true, Attach: true}
	require.NoError(t, s.UpdateRuntimeBroker(context.Background(), broker))

	rec := doRequestAsUserLoopback(t, srv, owner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name: "register-caps-project-e",
		Broker: &RegisterProjectBrokerInfo{
			ID:      broker.ID,
			Name:    broker.Name,
			Version: "2.0.0-nocaps",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "re-register should succeed; got: %s", rec.Body.String())

	updated, err := s.GetRuntimeBroker(context.Background(), broker.ID)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0-nocaps", updated.Version, "the re-register is applied")
	require.NotNil(t, updated.Capabilities, "a re-register without capabilities keeps the stored capabilities")
	assert.True(t, updated.Capabilities.WebPTY)
	assert.True(t, updated.Capabilities.Sync)
	assert.True(t, updated.Capabilities.Attach)
}

func TestProjectRegisterEmbeddedBroker_ReregisterWithCapabilitiesReplaces(t *testing.T) {
	srv, s := testServer(t)
	owner := newHubMemberUser(t, s, "register-caps-owner-f")
	broker := registerBrokerTestExistingBroker(t, s, "register-caps-name-f", owner.ID)
	// Stored Sync is true and the request leaves it out (false), so a
	// merge instead of a replace would keep it true.
	broker.Capabilities = &store.BrokerCapabilities{WebPTY: false, Sync: true, Attach: false}
	require.NoError(t, s.UpdateRuntimeBroker(context.Background(), broker))

	rec := doRequestAsUserLoopback(t, srv, owner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name: "register-caps-project-f",
		Broker: &RegisterProjectBrokerInfo{
			ID:           broker.ID,
			Name:         broker.Name,
			Version:      "2.0.0-caps",
			Capabilities: &store.BrokerCapabilities{WebPTY: true, Attach: true},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "re-register should succeed; got: %s", rec.Body.String())

	updated, err := s.GetRuntimeBroker(context.Background(), broker.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.Capabilities)
	assert.True(t, updated.Capabilities.WebPTY, "capabilities sent on a re-register replace the stored ones")
	assert.True(t, updated.Capabilities.Attach)
	assert.False(t, updated.Capabilities.Sync, "the stored capabilities are replaced, not merged")
}
