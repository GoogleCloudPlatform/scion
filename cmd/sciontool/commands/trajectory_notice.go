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
	"context"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// trajectoryNoticeFetchTimeout strictly bounds the best-effort Hub GET used
// to display the first-line tmux capture notice so startup never blocks on a
// slow or unreachable Hub.
const trajectoryNoticeFetchTimeout = 2 * time.Second

// tmuxAgentWindowShPrefixes are the canonical full command prefixes built by
// pkg/runtime.buildTmuxStartCmd when wrapping the harness in the "agent"
// window: the current form guards `-f "$HOME/.tmux.conf"` via positional
// parameters (`"$@"`), while the legacy form invokes `tmux new-session`
// directly (preserved for rolling upgrades where an older runtime launches a
// newer sciontool binary).
var tmuxAgentWindowShPrefixes = []string{
	`if [ -n "${HOME:-}" ] && [ -f "$HOME/.tmux.conf" ] && [ -r "$HOME/.tmux.conf" ]; then set -- -f "$HOME/.tmux.conf"; elif [ -n "${HOME:-}" ] && [ -e "$HOME/.tmux.conf" ]; then set -- -f /dev/null; else set --; fi; tmux "$@" new-session -d -s scion -n agent sh -c '`,
	`tmux new-session -d -s scion -n agent sh -c '`,
}

// tmuxAgentWindowShInsertOffset returns the byte offset immediately after the
// opening single quote of the tmux "agent" window's `sh -c '...'` command.
// Matching is anchored at offset 0 via strings.HasPrefix so an arbitrary task
// payload or non-tmux shell command containing either substring can never
// shadow the real prefix or break out of single quotes.
func tmuxAgentWindowShInsertOffset(cmd string) (int, bool) {
	for _, prefix := range tmuxAgentWindowShPrefixes {
		if strings.HasPrefix(cmd, prefix) {
			return len(prefix), true
		}
	}
	return 0, false
}

type trajectoryPolicyFetcher interface {
	IsConfigured() bool
	GetTrajectoryCapturePolicy(ctx context.Context) (*telemetrycontract.TrajectoryCapturePolicyStatus, error)
}

// fetchTrajectoryCaptureNotice performs a time-bounded best-effort fetch of
// the agent's effective Track 2 capture policy and returns the canonical notice
// string when capture is effective ("full" or "metadata_only"). Returns "" on
// any error, timeout, unconfigured client, experiment-off response, or "off"
// policy.
func fetchTrajectoryCaptureNotice(ctx context.Context, client trajectoryPolicyFetcher, timeout time.Duration) string {
	if client == nil || !client.IsConfigured() {
		return ""
	}
	if timeout <= 0 {
		timeout = trajectoryNoticeFetchTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	status, err := client.GetTrajectoryCapturePolicy(fetchCtx)
	if err != nil {
		log.Debug("Trajectory capture notice fetch skipped: %v", err)
		return ""
	}
	if status == nil || !telemetrycontract.IsTrajectoryCaptureEffective(status.Policy) {
		return ""
	}
	return telemetrycontract.TrajectoryCaptureNotice(*status)
}

// escapeForDoubleQuotedInSingleQuotes escapes notice so it can be placed inside
// double quotes within an outer single-quoted sh -c '...' argument.
func escapeForDoubleQuotedInSingleQuotes(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
		`'`, ``,
		"\n", " ",
		"\r", "",
	)
	return r.Replace(s)
}

// canInjectTmuxNotice reports whether childArgs has the literal inline tmux
// agent-window command shape that injectTmuxTrajectoryNotice and
// injectTmuxResourceBanner can safely rewrite (anchored at offset 0 of
// childArgs[2]):
//
//	sh -c "if [ -n \"${HOME:-}\" ] && [ -f \"$HOME/.tmux.conf\" ] && [ -r \"$HOME/.tmux.conf\" ]; then set -- -f \"$HOME/.tmux.conf\"; elif [ -n \"${HOME:-}\" ] && [ -e \"$HOME/.tmux.conf\" ]; then set -- -f /dev/null; else set --; fi; tmux \"$@\" new-session -d -s scion -n agent sh -c '<harness>...' ..."
//
// or the legacy form without the ~/.tmux.conf guard:
//
//	sh -c "tmux new-session -d -s scion -n agent sh -c '<harness>...' ..."
//
// Runtime coverage (best-effort surface; CLI, web agent detail, and web
// terminal are the required surfaces):
//   - Receives the tmux first-line banner: Docker/Podman without FUSE mounts
//     (inline `sh -c <tmuxCmd>`) and Kubernetes (whose `sh "$SCION_START_CMD"`
//     start-cmd file is resolved to `sh -c <tmuxCmd>` by resolveStartCmdFileArgs
//     before banner injection).
//   - Skipped (returns false, no Hub GET is made): Cloud Run, Cloud Run sandbox,
//     and Substrate (which invoke `/bin/sh -c ...`), Docker/Podman with FUSE
//     mounts (which wrap mount commands ahead of `exec sh "$SCION_START_CMD"`),
//     and any arbitrary `sh -c` command that does not begin with a canonical
//     tmux start prefix.
func canInjectTmuxNotice(childArgs []string) bool {
	if len(childArgs) < 3 {
		return false
	}
	if childArgs[0] != "sh" || childArgs[1] != "-c" {
		return false
	}
	_, ok := tmuxAgentWindowShInsertOffset(childArgs[2])
	return ok
}

// maybeInjectTmuxTrajectoryNotice checks canInjectTmuxNotice(childArgs) before
// contacting the Hub so runtimes whose command shape cannot accept the banner
// never incur Hub fetch latency. When injectable and capture is effective, it
// returns childArgs with the notice printf prepended inside the tmux agent
// window; otherwise it returns childArgs unchanged.
func maybeInjectTmuxTrajectoryNotice(ctx context.Context, client trajectoryPolicyFetcher, childArgs []string, timeout time.Duration) []string {
	if !canInjectTmuxNotice(childArgs) {
		return childArgs
	}
	notice := fetchTrajectoryCaptureNotice(ctx, client, timeout)
	if notice == "" {
		return childArgs
	}
	return injectTmuxTrajectoryNotice(childArgs, notice)
}

// injectTmuxTrajectoryNotice prepends a best-effort printf of notice as the
// first line printed in the tmux "agent" window before the harness starts and
// accepts input. Leaves childArgs untouched if notice is empty or
// canInjectTmuxNotice(childArgs) is false.
func injectTmuxTrajectoryNotice(childArgs []string, notice string) []string {
	if notice == "" || !canInjectTmuxNotice(childArgs) {
		return childArgs
	}
	insertAt, ok := tmuxAgentWindowShInsertOffset(childArgs[2])
	if !ok {
		return childArgs
	}
	escaped := escapeForDoubleQuotedInSingleQuotes(notice)
	prefix := `printf "%s\n" "Notice: ` + escaped + `"; `

	out := make([]string, len(childArgs))
	copy(out, childArgs)
	out[2] = childArgs[2][:insertAt] + prefix + childArgs[2][insertAt:]
	return out
}
