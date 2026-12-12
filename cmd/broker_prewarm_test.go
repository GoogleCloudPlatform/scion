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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerPrewarmCmdRegisteredAndGated(t *testing.T) {
	found := false
	for _, c := range brokerCmd.Commands() {
		if c.Name() == "prewarm" {
			found = true
			break
		}
	}
	assert.True(t, found, "prewarm should be registered under runtime-broker")
	assert.Contains(t, brokerCmd.Long, "prewarm")
	assert.NotNil(t, brokerPrewarmCmd.Flags().Lookup("pull"))
	assert.NotNil(t, brokerPrewarmCmd.Flags().Lookup("timeout"))
	assert.False(t, agentAllowed["runtime-broker.prewarm"], "prewarm must not be available in agent mode")
	assert.False(t, windowsAllowed["runtime-broker.prewarm"], "prewarm must stay gated off Windows")
	assert.False(t, commandRequiresProject(brokerPrewarmCmd), "prewarm must not require a local project")
}

func TestBrokerPrewarm_PersistentPreRunEOutsideProject(t *testing.T) {
	isolateRootHook(t)
	require.NoError(t, rootCmd.PersistentPreRunE(brokerPrewarmCmd, []string{"example.com/scion/agent:v1"}))
}

func TestRunBrokerPrewarmWithRuntime_ValidatesArgsUpfrontAcrossAllRuntimes(t *testing.T) {
	runtimes := []struct {
		name string
		rt   runtime.Runtime
	}{
		{name: "docker", rt: &runtime.DockerRuntime{Command: "docker"}},
		{name: "rootful-podman", rt: &runtime.PodmanRuntime{Command: "podman", Rootless: false}},
		{name: "single-uid-podman", rt: &runtime.PodmanRuntime{Command: "podman", Rootless: true, SingleUID: true}},
		{name: "rootless-podman", rt: &runtime.PodmanRuntime{Command: "podman", Rootless: true, SingleUID: false}},
	}

	for _, r := range runtimes {
		t.Run(r.name+"/non-positive-timeout", func(t *testing.T) {
			for _, badTimeout := range []time.Duration{0, -5 * time.Second} {
				var out bytes.Buffer
				cmd := &cobra.Command{}
				cmd.SetOut(&out)
				err := runBrokerPrewarmWithRuntime(context.Background(), cmd, r.rt, []string{"img:latest"}, false, badTimeout)
				require.Error(t, err)
				var ue *usageError
				assert.ErrorAs(t, err, &ue, "non-positive --timeout must return a usageError")
				assert.Contains(t, err.Error(), "--timeout")
			}
		})

		t.Run(r.name+"/invalid-image-refs", func(t *testing.T) {
			for _, badImg := range []string{"", " ", "-f", "--privileged", "bad image:v1", "img\nfoo", "img\x00bar"} {
				var out bytes.Buffer
				cmd := &cobra.Command{}
				cmd.SetOut(&out)
				err := runBrokerPrewarmWithRuntime(context.Background(), cmd, r.rt, []string{badImg}, false, time.Minute)
				require.Error(t, err, "expected validation error for %q", badImg)
				var ue *usageError
				assert.ErrorAs(t, err, &ue, "invalid image %q must return a usageError", badImg)
			}
		})
	}
}

func TestRunBrokerPrewarmWithRuntime_SkipsWhenUnneeded(t *testing.T) {
	cases := []struct {
		name       string
		rt         runtime.Runtime
		wantReason string
	}{
		{
			name:       "docker runtime",
			rt:         &runtime.DockerRuntime{Command: "docker"},
			wantReason: "does not use rootless Podman",
		},
		{
			name:       "rootful podman",
			rt:         &runtime.PodmanRuntime{Command: "podman", Rootless: false},
			wantReason: "rootful mode",
		},
		{
			name:       "rootless single-UID podman",
			rt:         &runtime.PodmanRuntime{Command: "podman", Rootless: true, SingleUID: true},
			wantReason: "single-UID mode",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origFormat := outputFormat
			outputFormat = "plain"
			t.Cleanup(func() { outputFormat = origFormat })

			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)

			err := runBrokerPrewarmWithRuntime(context.Background(), cmd, tc.rt, []string{"img:latest"}, false, time.Minute)
			require.NoError(t, err)
			assert.Contains(t, out.String(), "Skipped prewarm")
			assert.Contains(t, out.String(), tc.wantReason)
		})
	}
}

func TestRunBrokerPrewarmWithRuntime_RootlessMultiUID(t *testing.T) {
	dir := t.TempDir()
	mockPodman := filepath.Join(dir, "mock-podman")
	logFile := filepath.Join(dir, "calls.log")
	const tempID = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "create" ]; then
  echo %q
  exit 0
fi
exit 0
`, logFile, tempID)
	require.NoError(t, os.WriteFile(mockPodman, []byte(script), 0o755))

	t.Run("plain output", func(t *testing.T) {
		origFormat := outputFormat
		outputFormat = "plain"
		t.Cleanup(func() { outputFormat = origFormat })

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		rt := &runtime.PodmanRuntime{Command: mockPodman, Rootless: true, SingleUID: false}
		err := runBrokerPrewarmWithRuntime(context.Background(), cmd, rt, []string{"example.com/scion/agent:v1"}, false, time.Minute)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "Prewarmed example.com/scion/agent:v1")

		raw, err := os.ReadFile(logFile)
		require.NoError(t, err)
		assert.Contains(t, string(raw), "--userns=keep-id:uid=1000,gid=1000")
		assert.Contains(t, string(raw), "--name scion-prewarm-")
		assert.Contains(t, string(raw), "rm -f -- scion-prewarm-")
	})

	t.Run("json output", func(t *testing.T) {
		origFormat := outputFormat
		outputFormat = "json"
		t.Cleanup(func() { outputFormat = origFormat })

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		rt := &runtime.PodmanRuntime{Command: mockPodman, Rootless: true, SingleUID: false}
		err := runBrokerPrewarmWithRuntime(context.Background(), cmd, rt, []string{"example.com/scion/agent:v2"}, false, time.Minute)
		require.NoError(t, err)

		var parsed brokerPrewarmOutput
		require.NoError(t, json.Unmarshal(out.Bytes(), &parsed))
		assert.Equal(t, "podman", parsed.Runtime)
		assert.Equal(t, "prewarmed", parsed.Status)
		require.Len(t, parsed.Images, 1)
		assert.Equal(t, "example.com/scion/agent:v2", parsed.Images[0].Image)
		assert.Equal(t, "prewarmed", parsed.Images[0].Status)
	})

	t.Run("pull flag pulls missing image then prewarms", func(t *testing.T) {
		pullDir := t.TempDir()
		pullMock := filepath.Join(pullDir, "mock-podman")
		pullLog := filepath.Join(pullDir, "calls.log")
		pullScript := fmt.Sprintf(`#!/bin/sh
echo "$1" >> %q
if [ "$1" = "image" ] && [ "$2" = "inspect" ]; then
  echo "Error: image not known" >&2
  exit 125
fi
if [ "$1" = "create" ]; then
  echo %q
  exit 0
fi
exit 0
`, pullLog, tempID)
		require.NoError(t, os.WriteFile(pullMock, []byte(pullScript), 0o755))

		origFormat := outputFormat
		outputFormat = "plain"
		t.Cleanup(func() { outputFormat = origFormat })

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		rt := &runtime.PodmanRuntime{Command: pullMock, Rootless: true, SingleUID: false}
		err := runBrokerPrewarmWithRuntime(context.Background(), cmd, rt, []string{"example.com/scion/agent:v3"}, true, time.Minute)
		require.NoError(t, err)

		raw, err := os.ReadFile(pullLog)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		assert.Equal(t, []string{"image", "pull", "create", "rm"}, lines)
	})

	t.Run("pull flag fails loudly when pull succeeds but keep-id prewarm fails", func(t *testing.T) {
		failDir := t.TempDir()
		failMock := filepath.Join(failDir, "mock-podman")
		failScript := `#!/bin/sh
if [ "$1" = "image" ] && [ "$2" = "inspect" ]; then
  echo "Error: image not known" >&2
  exit 125
fi
if [ "$1" = "pull" ]; then
  exit 0
fi
if [ "$1" = "create" ]; then
  echo "Error: simulated keep-id layer copy failure" >&2
  exit 125
fi
exit 0
`
		require.NoError(t, os.WriteFile(failMock, []byte(failScript), 0o755))

		origFormat := outputFormat
		outputFormat = "plain"
		t.Cleanup(func() { outputFormat = origFormat })

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		rt := &runtime.PodmanRuntime{Command: failMock, Rootless: true, SingleUID: false}
		err := runBrokerPrewarmWithRuntime(context.Background(), cmd, rt, []string{"example.com/scion/agent:v4"}, true, time.Minute)
		require.Error(t, err, "prewarm --pull must fail when podman create fails after a successful pull")
		assert.Contains(t, err.Error(), "simulated keep-id layer copy failure")
		assert.NotContains(t, out.String(), "Prewarmed")
	})
}
