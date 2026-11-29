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
	"os"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/limits"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

// detectAndApplyResourceLimits reads the container's effective cgroup CPU and
// memory limits, exports unset GOMAXPROCS/GOMEMLIMIT so child processes
// (harness, builds, tests, SSH sessions) size themselves to the cgroup rather
// than the host, logs the effective limits, and returns the startup banner
// line for display in the tmux agent window.
func detectAndApplyResourceLimits() string {
	return applyResourceLimits(limits.Detect, os.LookupEnv, os.Setenv)
}

func applyResourceLimits(
	detect func() (limits.Limits, error),
	lookupEnv func(string) (string, bool),
	setEnv func(string, string) error,
) string {
	lim, err := detect()
	if err != nil {
		log.Debug("Resource limits detection skipped: %v", err)
		return ""
	}

	derived := lim.GoRuntimeEnv(lookupEnv)
	if len(derived) > 0 {
		keys := make([]string, 0, len(derived))
		for k := range derived {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := setEnv(k, derived[k]); err != nil {
				log.Warn("Failed to set %s=%s from cgroup limits: %v", k, derived[k], err)
			} else {
				log.Info("Set %s=%s from effective cgroup limits", k, derived[k])
			}
		}
	}

	banner := lim.FormatBanner()
	log.Info("Effective %s", banner)
	return banner
}

// injectTmuxResourceBanner prepends a best-effort printf of the effective
// resource limits banner inside the tmux "agent" window before the harness
// starts. Leaves childArgs untouched if banner is empty or childArgs does not
// have an injectable inline tmux command shape.
func injectTmuxResourceBanner(childArgs []string, banner string) []string {
	if banner == "" || !canInjectTmuxNotice(childArgs) {
		return childArgs
	}
	idx := strings.Index(childArgs[2], tmuxAgentWindowShPrefix)
	insertAt := idx + len(tmuxAgentWindowShPrefix)
	escaped := escapeForDoubleQuotedInSingleQuotes(banner)
	prefix := `printf "%s\n" "` + escaped + `"; `

	out := make([]string, len(childArgs))
	copy(out, childArgs)
	out[2] = childArgs[2][:insertAt] + prefix + childArgs[2][insertAt:]
	return out
}
