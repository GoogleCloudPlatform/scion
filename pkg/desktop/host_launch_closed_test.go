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

package desktop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostLaunchClosed_NoProviderRefusesBeforeReserve asserts a manager with no
// isolated provider refuses with the stable error and charges nothing.
func TestHostLaunchClosed_NoProviderRefusesBeforeReserve(t *testing.T) {
	t.Setenv("SCION_DESKTOP_ALLOW_HOST_LAUNCH", "1")
	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "b",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        1,
	})
	assert.False(t, mgr.HasIsolatedProvider())
	alloc, err := mgr.ReserveAndCreate(context.Background(), "p", "d", "n", 1, 1)
	assert.Nil(t, alloc)
	require.ErrorIs(t, err, ErrIsolatedProviderRequired)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Zero(t, releases)
}

// TestHostLaunchClosed_NoHostExecInProductionSources asserts no production
// source in the desktop packages, the server wiring, or the Hub desktops
// package can spawn a host graphical session.
func TestHostLaunchClosed_NoHostExecInProductionSources(t *testing.T) {
	dirs := []string{".", "../hub/desktops", "../../cmd"}
	banned := []string{"exec.Command", "NewLinuxWaylandSourceFactory", "startLinuxWaylandSession", `"sway"`, `"wayvnc"`, "NewSyntheticCaptureSource(nil)"}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(filepath.Join(dir, name))
			require.NoError(t, err)
			if dir == "../../cmd" && !strings.Contains(name, "desktop") && name != "server_flat_host.go" {
				continue
			}
			for _, b := range banned {
				assert.NotContains(t, string(src), b, "%s/%s", dir, name)
			}
		}
	}
}
