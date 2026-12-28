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
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestDesktopBrokerStartupWiring_FlatOptInAndDefaultAgentOnly(t *testing.T) {
	adapter := desktops.NewLocalBrokerAdapter()

	// 1. Default flat instance (nil SupportedWorkloads/EnabledWorkloads) stays
	// agent-only and fails closed without invoking the SourceFactory.
	var defaultFactoryCalls atomic.Int32
	defaultInst := config.V1RuntimeBrokerInstanceConfig{
		Key:  "default-agent-only",
		Name: "Default Agent Only",
	}
	defaultCaps := flatInstanceCapabilitiesForInstance(runtime.NewDockerRuntime(), defaultInst)
	assert.Equal(t, []string{store.BrokerWorkloadAgents}, defaultCaps.SupportedWorkloads)
	assert.Equal(t, []string{store.BrokerWorkloadAgents}, defaultCaps.EnabledWorkloads)
	assert.False(t, defaultCaps.WorkloadEligible(store.BrokerWorkloadDesktops))

	defaultMgr := registerFlatDesktopBroker(adapter, "broker-default", "docker:broker-default", defaultInst, func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
		defaultFactoryCalls.Add(1)
		return nil, assert.AnError
	})
	require.NotNil(t, defaultMgr)
	assert.ErrorIs(t, defaultMgr.CheckEligibility(), desktop.ErrDesktopWorkloadUnsupported)
	_, err := adapter.CreateDesktop(context.Background(), "broker-default", "docker:broker-default", desktop.CreateSpec{OperationID: "op-" + "dt-1", AllocationID: "alloc-" + "dt-1", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-1", Name: "Blocked", SessionGen: 1, ControlGen: 1})
	assert.ErrorIs(t, err, desktop.ErrDesktopWorkloadUnsupported)
	assert.Equal(t, int32(0), defaultFactoryCalls.Load(), "agent-only broker must spawn zero desktop sessions")

	// 2. Supported but NOT opted in (enabled_workloads omits desktops) fails
	// closed with ErrDesktopWorkloadDisabled and zero factory calls.
	var disabledFactoryCalls atomic.Int32
	disabledInst := config.V1RuntimeBrokerInstanceConfig{
		Key:                "supported-not-opted-in",
		Name:               "Supported Not Opted In",
		SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadAgents},
	}
	disabledCaps := flatInstanceCapabilitiesForInstance(runtime.NewDockerRuntime(), disabledInst)
	assert.Equal(t, []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops}, disabledCaps.SupportedWorkloads)
	assert.Equal(t, []string{store.BrokerWorkloadAgents}, disabledCaps.EnabledWorkloads)
	assert.False(t, disabledCaps.WorkloadEligible(store.BrokerWorkloadDesktops))

	disabledMgr := registerFlatDesktopBroker(adapter, "broker-disabled", "docker:broker-disabled", disabledInst, func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
		disabledFactoryCalls.Add(1)
		return nil, assert.AnError
	})
	require.NotNil(t, disabledMgr)
	assert.ErrorIs(t, disabledMgr.CheckEligibility(), desktop.ErrDesktopWorkloadDisabled)
	_, err = adapter.CreateDesktop(context.Background(), "broker-disabled", "docker:broker-disabled", desktop.CreateSpec{OperationID: "op-" + "dt-2", AllocationID: "alloc-" + "dt-2", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-2", Name: "Blocked", SessionGen: 1, ControlGen: 1})
	assert.ErrorIs(t, err, desktop.ErrDesktopWorkloadDisabled)
	assert.Equal(t, int32(0), disabledFactoryCalls.Load())

	// 3. Explicit empty EnabledWorkloads preserves empty slice (enables none).
	emptyInst := config.V1RuntimeBrokerInstanceConfig{
		Key:                "explicit-empty",
		Name:               "Explicit Empty",
		SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{},
	}
	emptyCaps := flatInstanceCapabilitiesForInstance(runtime.NewDockerRuntime(), emptyInst)
	require.NotNil(t, emptyCaps.EnabledWorkloads)
	assert.Empty(t, emptyCaps.EnabledWorkloads)
	assert.False(t, emptyCaps.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, emptyCaps.WorkloadEligible(store.BrokerWorkloadDesktops))

	// 4. Opted-in flat instance registers cleanly and invokes the configured
	// factory on CreateDesktop, and flatDesktopShutdownService tears it down.
	var optedInFactoryCalls atomic.Int32
	optedInInst := config.V1RuntimeBrokerInstanceConfig{
		Key:                "opted-in-desktops",
		Name:               "Opted In Desktops",
		SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
	}
	optedInCaps := flatInstanceCapabilitiesForInstance(runtime.NewDockerRuntime(), optedInInst)
	assert.True(t, optedInCaps.WorkloadEligible(store.BrokerWorkloadDesktops))

	optedInMgr := registerFlatDesktopBroker(adapter, "broker-opted-in", "docker:broker-opted-in", optedInInst, func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
		optedInFactoryCalls.Add(1)
		return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(64, 48, 1, 0x55)), nil
	})
	require.NotNil(t, optedInMgr)
	require.NoError(t, optedInMgr.CheckEligibility())

	shutdownSvc := &flatDesktopShutdownService{}
	shutdownSvc.Add(defaultMgr)
	shutdownSvc.Add(disabledMgr)
	shutdownSvc.Add(optedInMgr)

	allocID, err := adapter.CreateDesktop(context.Background(), "broker-opted-in", "docker:broker-opted-in", desktop.CreateSpec{OperationID: "op-" + "dt-live", AllocationID: "alloc-" + "dt-live", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-live", Name: "Live", SessionGen: 1, ControlGen: 1})
	require.NoError(t, err)
	assert.NotEmpty(t, allocID)
	assert.Equal(t, int32(1), optedInFactoryCalls.Load())

	used, _, releases := optedInMgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Equal(t, 0, releases)

	shutdownSvc.Stop(context.Background())

	used, _, releases = optedInMgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases)

	_, err = adapter.CreateDesktop(context.Background(), "broker-opted-in", "docker:broker-opted-in", desktop.CreateSpec{OperationID: "op-" + "dt-after-stop", AllocationID: "alloc-" + "dt-after-stop", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-after-stop", Name: "After Stop", SessionGen: 1, ControlGen: 1})
	assert.ErrorIs(t, err, desktop.ErrBrokerDesktopManagerClosed)
}

func TestDesktopBrokerStartupWiring_LegacyAgentOnlyFailsClosed(t *testing.T) {
	adapter := desktops.NewLocalBrokerAdapter()
	mgr := registerLegacyAgentOnlyDesktopBroker(adapter, "legacy-broker")
	require.NotNil(t, mgr)
	assert.ErrorIs(t, mgr.CheckEligibility(), desktop.ErrDesktopWorkloadUnsupported)
	_, err := adapter.CreateDesktop(context.Background(), "legacy-broker", "legacy-broker", desktop.CreateSpec{OperationID: "op-" + "dt-legacy", AllocationID: "alloc-" + "dt-legacy", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-legacy", Name: "Legacy", SessionGen: 1, ControlGen: 1})
	assert.ErrorIs(t, err, desktop.ErrDesktopWorkloadUnsupported)
}

func TestDesktopBrokerStartupWiring_ContextCarriesAdapterToHubServerConfig(t *testing.T) {
	adapter := desktops.NewLocalBrokerAdapter()
	ctx := withDesktopBrokerAdapter(context.Background(), adapter)
	assert.Same(t, adapter, desktopBrokerAdapterFromContext(ctx))
	assert.Nil(t, desktopBrokerAdapterFromContext(context.Background()))

	// Verify initHubServer passes the context-bound adapter into hub.ServerConfig.DesktopBrokerAdapter.
	var capturedCfg hub.ServerConfig
	origHubNew := hubNewFn
	t.Cleanup(func() { hubNewFn = origHubNew })
	hubNewFn = func(cfg hub.ServerConfig, s store.Store) (*hub.Server, error) {
		capturedCfg = cfg
		return nil, assert.AnError
	}

	var stubStore struct{ store.Store }
	_, err := initHubServer(ctx, &config.GlobalConfig{}, &stubStore, nil, hub.HubEndpoints{}, "", nil, false, "", nil, nil, nil, "", nil, nil)
	require.Error(t, err)
	assert.Same(t, adapter, capturedCfg.DesktopBrokerAdapter)
}

// Default production wiring (no injected factory, no fixed console) must
// refuse an opted-in desktop broker with the stable error, charging nothing
// and spawning no process, regardless of environment.
func TestDesktopBrokerProductionWiring_RefusesInfrastructureHost(t *testing.T) {
	t.Setenv("SCION_DESKTOP_ALLOW_HOST_LAUNCH", "1")
	adapter := desktops.NewLocalBrokerAdapter()
	inst := config.V1RuntimeBrokerInstanceConfig{
		Key:                "default",
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents", "desktops"},
	}
	mgr := registerFlatDesktopBroker(adapter, "broker-prod", "docker:broker-prod", inst, nil)
	require.NotNil(t, mgr)
	require.NoError(t, mgr.CheckEligibility())
	assert.Error(t, adapter.PlacementReady("broker-prod"))

	_, err := adapter.CreateDesktop(context.Background(), "broker-prod", "docker:broker-prod", desktop.CreateSpec{OperationID: "op-" + "dt-1", AllocationID: "alloc-" + "dt-1", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-1", Name: "D", SessionGen: 1, ControlGen: 1})
	assert.ErrorIs(t, err, desktop.ErrIsolatedProviderRequired)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Zero(t, releases)

	legacy := registerLegacyAgentOnlyDesktopBroker(adapter, "legacy-prod")
	assert.False(t, legacy.HasIsolatedProvider())
	assert.Error(t, adapter.PlacementReady("legacy-prod"))
	assert.Error(t, adapter.PlacementReady("remote-unregistered"))
}
