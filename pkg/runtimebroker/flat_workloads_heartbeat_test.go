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

package runtimebroker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlatHeartbeat_ReportsConfiguredWorkloads(t *testing.T) {
	f := newFlatInstanceTestServer(t, flatInstanceOpts{hubInProcess: true})

	// Default nil workloads stay agent-only.
	hbDefault := f.srv.newHeartbeatService(&mockRuntimeBrokerService{}, f.identity.RuntimeBrokerID, f.srv.config.HubEndpoint, time.Hour).buildHeartbeat(context.Background())
	require.NotNil(t, hbDefault.Capabilities)
	assert.Equal(t, []string{"agents"}, hbDefault.Capabilities.SupportedWorkloads)
	assert.Equal(t, []string{"agents"}, hbDefault.Capabilities.EnabledWorkloads)

	// Opted-in flat instance propagates supported_workloads and enabled_workloads.
	f.srv.config.FlatInstance.Instance.SupportedWorkloads = []string{"agents", "desktops"}
	f.srv.config.FlatInstance.Instance.EnabledWorkloads = []string{"agents", "desktops"}
	hbOptIn := f.srv.newHeartbeatService(&mockRuntimeBrokerService{}, f.identity.RuntimeBrokerID, f.srv.config.HubEndpoint, time.Hour).buildHeartbeat(context.Background())
	require.NotNil(t, hbOptIn.Capabilities)
	assert.Equal(t, []string{"agents", "desktops"}, hbOptIn.Capabilities.SupportedWorkloads)
	assert.Equal(t, []string{"agents", "desktops"}, hbOptIn.Capabilities.EnabledWorkloads)

	// Explicit empty enabled_workloads is preserved (non-nil empty slice).
	f.srv.config.FlatInstance.Instance.EnabledWorkloads = []string{}
	hbEmpty := f.srv.newHeartbeatService(&mockRuntimeBrokerService{}, f.identity.RuntimeBrokerID, f.srv.config.HubEndpoint, time.Hour).buildHeartbeat(context.Background())
	require.NotNil(t, hbEmpty.Capabilities)
	require.NotNil(t, hbEmpty.Capabilities.EnabledWorkloads)
	assert.Empty(t, hbEmpty.Capabilities.EnabledWorkloads)
}
