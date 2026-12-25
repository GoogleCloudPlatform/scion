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
	"log/slog"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

type desktopBrokerAdapterCtxKey struct{}

// withDesktopBrokerAdapter attaches a LocalBrokerAdapter to ctx so
// initHubServer wires it into hub.ServerConfig.DesktopBrokerAdapter without
// altering the initHubServerFn test seam signature.
func withDesktopBrokerAdapter(ctx context.Context, adapter *desktops.LocalBrokerAdapter) context.Context {
	if adapter == nil {
		return ctx
	}
	return context.WithValue(ctx, desktopBrokerAdapterCtxKey{}, adapter)
}

func desktopBrokerAdapterFromContext(ctx context.Context) *desktops.LocalBrokerAdapter {
	if ctx == nil {
		return nil
	}
	adapter, _ := ctx.Value(desktopBrokerAdapterCtxKey{}).(*desktops.LocalBrokerAdapter)
	return adapter
}

// flatDesktopShutdownService implements brokerhost.Service so all registered
// local BrokerDesktopManager instances tear down their active desktop child
// process groups cleanly when the flat Runtime Broker host stops.
type flatDesktopShutdownService struct {
	mu       sync.Mutex
	managers []*desktop.BrokerDesktopManager
}

func (s *flatDesktopShutdownService) Add(mgr *desktop.BrokerDesktopManager) {
	if mgr == nil {
		return
	}
	s.mu.Lock()
	s.managers = append(s.managers, mgr)
	s.mu.Unlock()
}

func (s *flatDesktopShutdownService) Start(context.Context) error { return nil }

func (s *flatDesktopShutdownService) Stop(context.Context) {
	s.mu.Lock()
	mgrs := append([]*desktop.BrokerDesktopManager(nil), s.managers...)
	s.managers = nil
	s.mu.Unlock()
	for _, mgr := range mgrs {
		if err := mgr.Shutdown(); err != nil {
			slog.Warn("Failed to shut down broker desktop manager", "error", err)
		}
	}
}

// registerFlatDesktopBroker constructs and registers a local
// BrokerDesktopManager for an activated flat Runtime Broker instance using the
// real Linux Wayland/WayVNC SourceFactory (never a synthetic source).
//
// SupportedWorkloads and EnabledWorkloads are copied verbatim from inst
// (nil defaults to agent-only ["agents"]; an explicit empty slice enables no
// workloads) so CheckEligibility enforces SupportedWorkloads ∩ EnabledWorkloads.
func registerFlatDesktopBroker(
	adapter *desktops.LocalBrokerAdapter,
	brokerID, targetID string,
	inst config.V1RuntimeBrokerInstanceConfig,
	factory desktop.SourceFactory,
) *desktop.BrokerDesktopManager {
	if adapter == nil || brokerID == "" {
		return nil
	}
	if factory == nil {
		factory = desktop.NewLinuxWaylandSourceFactory(desktop.DefaultLinuxWaylandSessionConfig())
	}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           brokerID,
		TargetID:           targetID,
		SupportedWorkloads: cloneStringSlicePreserveEmpty(inst.SupportedWorkloads),
		EnabledWorkloads:   cloneStringSlicePreserveEmpty(inst.EnabledWorkloads),
		SourceFactory:      factory,
	})
	adapter.RegisterBroker(brokerID, mgr)
	if err := mgr.CheckEligibility(); err == nil {
		slog.Info("Registered co-located flat Runtime Broker desktop provider (desktops workload enabled)",
			logging.AttrBrokerID, brokerID, "instance", inst.Key, "target_id", targetID)
	} else {
		slog.Debug("Registered co-located flat Runtime Broker desktop provider (desktops workload not opted in; fail-closed)",
			logging.AttrBrokerID, brokerID, "instance", inst.Key)
	}
	return mgr
}

// registerLegacyAgentOnlyDesktopBroker registers an agent-only fail-closed
// BrokerDesktopManager for a legacy single-broker co-located server so desktop
// requests fail closed with ErrDesktopWorkloadUnsupported/Disabled and spawn
// zero desktop processes.
func registerLegacyAgentOnlyDesktopBroker(adapter *desktops.LocalBrokerAdapter, brokerID string) *desktop.BrokerDesktopManager {
	if adapter == nil || brokerID == "" {
		return nil
	}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           brokerID,
		TargetID:           brokerID,
		SupportedWorkloads: []string{store.BrokerWorkloadAgents},
		EnabledWorkloads:   []string{store.BrokerWorkloadAgents},
		SourceFactory:      desktop.NewLinuxWaylandSourceFactory(desktop.DefaultLinuxWaylandSessionConfig()),
	})
	adapter.RegisterBroker(brokerID, mgr)
	return mgr
}
