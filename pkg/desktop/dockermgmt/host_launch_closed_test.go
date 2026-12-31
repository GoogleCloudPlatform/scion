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

package dockermgmt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostLaunchClosed_NoHostExecInDockerMgmtProductionSources explicitly
// extends host-launch regression coverage to pkg/desktop/dockermgmt (since
// pkg/desktop/host_launch_closed_test.go skips subdirectories).
func TestHostLaunchClosed_NoHostExecInDockerMgmtProductionSources(t *testing.T) {
	banned := []string{
		"exec.Command",
		"os/exec",
		"NewLinuxWaylandSourceFactory",
		"startLinuxWaylandSession",
		`"sway"`,
		`"wayvnc"`,
		"NewSyntheticCaptureSource(nil)",
	}
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(".", name))
		require.NoError(t, err)
		checked++
		for _, b := range banned {
			assert.NotContains(t, string(src), b, "pkg/desktop/dockermgmt/%s", name)
		}
	}
	assert.GreaterOrEqual(t, checked, 3, "expected production Go files in pkg/desktop/dockermgmt")
}
