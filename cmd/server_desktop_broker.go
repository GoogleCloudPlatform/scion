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
	"errors"
	"log/slog"
	"os"
	"strings"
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
// BrokerDesktopManager for an activated flat Runtime Broker instance. Only an
// operator-supplied fixed console can back it in production; otherwise it
// refuses every allocation (never a host-launched or synthetic source).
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
	var (
		binding     desktop.ProjectBinding
		maxDesktops int
	)
	if factory == nil {
		if fc, configured, err := fixedConsoleForInstance(inst.Key, os.Getenv); configured {
			// One fixed console: bound to one project, capacity one, never
			// auto-placed. A configuration error fails closed and never falls
			// back to any host-launched source.
			maxDesktops = 1
			if err != nil {
				slog.Error("Fixed desktop console configuration invalid; desktops disabled for this instance",
					"instance", inst.Key, "error", err)
				binding = deniedBinding{err: err}
				factory = func(context.Context, string, string) (desktop.CaptureSource, error) { return nil, err }
			} else {
				binding = fc
				factory = fc.SourceFactory()
			}
		}
		// Otherwise factory stays nil: with no isolated provider the manager
		// refuses every allocation. There is no host launcher to fall back to.
	}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           brokerID,
		TargetID:           targetID,
		SupportedWorkloads: cloneStringSlicePreserveEmpty(inst.SupportedWorkloads),
		EnabledWorkloads:   cloneStringSlicePreserveEmpty(inst.EnabledWorkloads),
		MaxDesktops:        maxDesktops,
		SourceFactory:      factory,
		Binding:            binding,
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
// zero desktop processes. It has no source provider.
func registerLegacyAgentOnlyDesktopBroker(adapter *desktops.LocalBrokerAdapter, brokerID string) *desktop.BrokerDesktopManager {
	if adapter == nil || brokerID == "" {
		return nil
	}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           brokerID,
		TargetID:           brokerID,
		SupportedWorkloads: []string{store.BrokerWorkloadAgents},
		EnabledWorkloads:   []string{store.BrokerWorkloadAgents},
	})
	adapter.RegisterBroker(brokerID, mgr)
	return mgr
}

// Broker environment for the fixed-console desktop source. It is read only
// from the broker process environment; no API request can set any of it.
const (
	envFixedInstance     = "SCION_DESKTOP_FIXED_INSTANCE"      // instance key the console belongs to
	envFixedConsoleID    = "SCION_DESKTOP_FIXED_CONSOLE_ID"    // binding identity for the retirement marker
	envFixedProjectID    = "SCION_DESKTOP_FIXED_PROJECT_ID"    // the one project allowed to attach
	envFixedSocket       = "SCION_DESKTOP_FIXED_SOCKET"        // absolute path of the private forward socket
	envFixedAddr         = "SCION_DESKTOP_FIXED_ADDR"          // loopback host:port alternative
	envFixedPasswordFile = "SCION_DESKTOP_FIXED_PASSWORD_FILE" // 0600 view-only credential file
	envFixedPassword     = "SCION_DESKTOP_FIXED_PASSWORD"      // view-only credential (env alternative)
	envFixedStateDir     = "SCION_DESKTOP_FIXED_STATE_DIR"     // 0700 dir for the retirement marker
)

// deniedBinding refuses every attach; it stands in for a fixed console whose
// configuration is invalid so the instance fails closed.
type deniedBinding struct{ err error }

func (b deniedBinding) Admit(string) error { return b.err }
func (deniedBinding) Retire() error        { return nil }

// fixedConsoleForInstance reports whether the broker environment designates
// instanceKey as the fixed-console instance and, if so, builds the console.
// Error messages never include the credential.
func fixedConsoleForInstance(instanceKey string, getenv func(string) string) (*desktop.FixedConsole, bool, error) {
	target := strings.TrimSpace(getenv(envFixedInstance))
	if target == "" || target != instanceKey {
		return nil, false, nil
	}
	addr := strings.TrimSpace(getenv(envFixedAddr))
	if sock := strings.TrimSpace(getenv(envFixedSocket)); sock != "" {
		if addr != "" {
			return nil, true, errors.New("set only one of the fixed console socket and address")
		}
		addr = "unix://" + sock
	}
	var password []byte
	switch file, env := strings.TrimSpace(getenv(envFixedPasswordFile)), getenv(envFixedPassword); {
	case file != "" && env != "":
		return nil, true, errors.New("set only one of the fixed console password file and password")
	case file != "":
		pw, err := desktop.LoadFixedConsolePassword(file)
		if err != nil {
			return nil, true, err
		}
		password = pw
	default:
		password = []byte(env)
	}
	fc, err := desktop.NewFixedConsole(desktop.FixedConsoleConfig{
		ConsoleID: strings.TrimSpace(getenv(envFixedConsoleID)),
		ProjectID: strings.TrimSpace(getenv(envFixedProjectID)),
		Address:   addr,
		Password:  password,
		StateDir:  strings.TrimSpace(getenv(envFixedStateDir)),
	})
	return fc, true, err
}
