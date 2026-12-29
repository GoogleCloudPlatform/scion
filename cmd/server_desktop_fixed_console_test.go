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

//go:build unix

package cmd

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
)

// Production wiring refuses a configured fixed console for both address
// forms, with no override. A listener probe proves nothing dials it.
func TestFixedConsoleEnvIsIgnoredAndNeverDialed(t *testing.T) {
	var dials atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()
	dir := t.TempDir()
	sock, err := net.Listen("unix", filepath.Join(dir, "v.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sock.Close() })
	go func() {
		for {
			c, err := sock.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()

	t.Setenv(envFixedInstance, "win")
	t.Setenv("SCION_DESKTOP_FIXED_CONSOLE_ID", "win-trial")
	t.Setenv("SCION_DESKTOP_FIXED_PROJECT_ID", "proj-1")
	t.Setenv("SCION_DESKTOP_FIXED_PASSWORD", "viewonly")
	t.Setenv("SCION_DESKTOP_FIXED_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("SCION_DESKTOP_ALLOW_UNVERIFIED_FIXED", "1")

	for name, kv := range map[string][2]string{
		"loopback": {"SCION_DESKTOP_FIXED_ADDR", ln.Addr().String()},
		"unix":     {"SCION_DESKTOP_FIXED_SOCKET", filepath.Join(dir, "v.sock")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(kv[0], kv[1])
			adapter := desktops.NewLocalBrokerAdapter()
			inst := config.V1RuntimeBrokerInstanceConfig{
				Key:                "win",
				SupportedWorkloads: []string{"agents", "desktops"},
				EnabledWorkloads:   []string{"agents", "desktops"},
			}
			mgr := registerFlatDesktopBroker(adapter, "broker-win", "docker:broker-win", inst, nil)
			require.NotNil(t, mgr)
			require.False(t, mgr.ExcludedFromAutoPlacement())
			require.False(t, mgr.HasIsolatedProvider())
			require.False(t, mgr.SourceVerified())
			require.Error(t, adapter.PlacementReady("broker-win"))

			_, err := adapter.CreateDesktop(context.Background(), "broker-win", "docker:broker-win", desktop.CreateSpec{OperationID: "op-dt-1", AllocationID: "alloc-dt-1", Incarnation: 1, ProjectID: "proj-1", DesktopID: "dt-1", Name: "D", SessionGen: 1, ControlGen: 1})
			require.ErrorIs(t, err, desktop.ErrIsolatedProviderRequired)
			used, _, _ := mgr.CapacitySnapshot()
			require.Zero(t, used)
		})
	}
	require.Zero(t, dials.Load(), "no dial attempts on an unverified fixed endpoint")
}
