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

package commands

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/limits"
)

func TestApplyResourceLimits(t *testing.T) {
	t.Run("sets unset GOMAXPROCS and GOMEMLIMIT and returns banner", func(t *testing.T) {
		env := map[string]string{}
		banner := applyResourceLimits(
			func() (limits.Limits, error) {
				return limits.Limits{
					CPUCores:    2,
					MemoryBytes: 8 << 30,
					HostCPUs:    32,
				}, nil
			},
			func(k string) (string, bool) { v, ok := env[k]; return v, ok },
			func(k, v string) error { env[k] = v; return nil },
		)

		assert.Equal(t, "2", env["GOMAXPROCS"])
		assert.Equal(t, "7372MiB", env["GOMEMLIMIT"])
		assert.Equal(t, "Resources: CPU 2 (host: 32 CPUs) | Memory 8 GiB", banner)
	})

	t.Run("preserves existing GOMAXPROCS and GOMEMLIMIT=off", func(t *testing.T) {
		env := map[string]string{
			"GOMAXPROCS": "8",
			"GOMEMLIMIT": "off",
		}
		banner := applyResourceLimits(
			func() (limits.Limits, error) {
				return limits.Limits{
					CPUCores:             2,
					HostCPUs:             32,
					HostMemoryTotalBytes: 64 << 30,
					HostMemoryAvailBytes: 12 << 30,
				}, nil
			},
			func(k string) (string, bool) { v, ok := env[k]; return v, ok },
			func(k, v string) error { env[k] = v; return nil },
		)

		assert.Equal(t, "8", env["GOMAXPROCS"])
		assert.Equal(t, "off", env["GOMEMLIMIT"])
		assert.Equal(t, "Resources: CPU 2 (host: 32 CPUs) | Memory unlimited (host: 64 GiB, 12 GiB avail)", banner)
	})

	t.Run("unsupported platform returns empty banner without setting env", func(t *testing.T) {
		env := map[string]string{}
		banner := applyResourceLimits(
			func() (limits.Limits, error) { return limits.Limits{}, errors.ErrUnsupported },
			func(k string) (string, bool) { v, ok := env[k]; return v, ok },
			func(k, v string) error { env[k] = v; return nil },
		)

		assert.Empty(t, banner)
		assert.Empty(t, env)
	})
}

func TestInjectTmuxResourceBanner(t *testing.T) {
	banner := "Resources: CPU 2 (host: 32 CPUs) | Memory unlimited (host: 64 GiB, 10 GiB avail)"

	t.Run("injects printf before harness inside tmux agent window", func(t *testing.T) {
		orig := []string{
			"sh", "-c",
			"tmux new-session -d -s scion -n agent sh -c 'claude --no-chrome; scion_hrc=$?; echo $scion_hrc > /tmp/scion-harness-exit-code' \\; attach-session -t scion",
		}
		got := injectTmuxResourceBanner(orig, banner)
		require.Len(t, got, 3)
		assert.Equal(t, "sh", got[0])
		assert.Equal(t, "-c", got[1])
		assert.Contains(t, got[2], `tmux new-session -d -s scion -n agent sh -c 'printf "%s\n" "`+banner+`"; claude --no-chrome;`)
		// Original slice must not be mutated.
		assert.False(t, strings.Contains(orig[2], "Resources:"))
	})

	t.Run("injects printf before harness inside guarded tmux.conf agent window", func(t *testing.T) {
		orig := []string{
			"sh", "-c",
			`if [ -n "${HOME:-}" ] && [ -f "$HOME/.tmux.conf" ] && [ -r "$HOME/.tmux.conf" ]; then set -- -f "$HOME/.tmux.conf"; elif [ -n "${HOME:-}" ] && [ -e "$HOME/.tmux.conf" ]; then set -- -f /dev/null; else set --; fi; tmux "$@" new-session -d -s scion -n agent sh -c 'claude --no-chrome; scion_hrc=$?; echo $scion_hrc > /tmp/scion-harness-exit-code' \; attach-session -t scion`,
		}
		got := injectTmuxResourceBanner(orig, banner)
		require.Len(t, got, 3)
		assert.Contains(t, got[2], `tmux "$@" new-session -d -s scion -n agent sh -c 'printf "%s\n" "`+banner+`"; claude --no-chrome;`)
		assert.False(t, strings.Contains(orig[2], "Resources:"))
	})

	t.Run("rolling-upgrade legacy prefix is not shadowed by guarded prefix in task payload", func(t *testing.T) {
		payload := `tmux "$@" new-session -d -s scion -n agent sh -c 'injected'`
		orig := []string{
			"sh", "-c",
			"tmux new-session -d -s scion -n agent sh -c 'claude --task \"" + payload + "\"' \\; attach-session -t scion",
		}
		got := injectTmuxResourceBanner(orig, banner)
		require.Len(t, got, 3)
		wantPrefix := `tmux new-session -d -s scion -n agent sh -c 'printf "%s\n" "` + banner + `"; claude --task "` + payload + `"'`
		assert.True(t, strings.HasPrefix(got[2], wantPrefix), "expected injection at legacy offset 0, got: %s", got[2])
	})

	t.Run("non-tmux sh -c mentioning either prefix is rejected", func(t *testing.T) {
		for _, body := range []string{
			`echo "tmux new-session -d -s scion -n agent sh -c 'foo'"`,
			`echo 'if [ -n "${HOME:-}" ] && [ -f "$HOME/.tmux.conf" ] && [ -r "$HOME/.tmux.conf" ]; then set -- -f "$HOME/.tmux.conf"; elif [ -n "${HOME:-}" ] && [ -e "$HOME/.tmux.conf" ]; then set -- -f /dev/null; else set --; fi; tmux "$@" new-session -d -s scion -n agent sh -c '\''foo'\'''`,
		} {
			orig := []string{"sh", "-c", body}
			assert.Equal(t, orig, injectTmuxResourceBanner(orig, banner))
		}
	})

	t.Run("leaves non-tmux command untouched", func(t *testing.T) {
		orig := []string{"claude", "--no-chrome"}
		got := injectTmuxResourceBanner(orig, banner)
		assert.Equal(t, orig, got)
	})

	t.Run("leaves command untouched when banner is empty", func(t *testing.T) {
		orig := []string{"sh", "-c", "tmux new-session -d -s scion -n agent sh -c 'claude'"}
		got := injectTmuxResourceBanner(orig, "")
		assert.Equal(t, orig, got)
	})
}
