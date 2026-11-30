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
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

// trajectoryLoadHubClient loads the Hub client and UAT flag using the canonical
// project-resolution loader. Overridden in pure unit tests.
var trajectoryLoadHubClient = loadHubClientForProjectResolution

// trajectoryResolveAgentID resolves an agent ID or slug to a Hub agent ID.
// Overridden in pure unit tests.
var trajectoryResolveAgentID = resolveUsageAgentID

// trajectoryCmd is the top-level `scion trajectory` command (Tokenomics P7.6,
// ptone/scion#9954). Deliberately excluded from agentAllowed (cmd/cli_mode.go):
// the Hub bars agent tokens from all trajectory read endpoints. Allowed on
// Windows (windowsAllowed in cmd/platform_gate.go): purely client-side Hub API
// calls with privatefs + pathcanon local writes.
var trajectoryCmd = newTrajectoryCmd()

func newTrajectoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trajectory",
		Short: "Inspect and export captured agent trajectories",
		Long: `Inspect Track 2 trajectory conversion status and export converted ATIF
sessions for an agent.

Requires project.trajectory.read on the agent's project (or a UAT carrying
project_trajectory:read) and the tokenomics.trajectory_capture experiment.`,
	}
	cmd.AddCommand(newTrajectoryListCmd())
	cmd.AddCommand(newTrajectoryExportCmd())
	return cmd
}

func init() {
	rootCmd.AddCommand(trajectoryCmd)
}

func resolveTrajectoryFormat(flagVal string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(flagVal))
	if v == "" {
		if isJSONOutput() {
			return "json", nil
		}
		return "text", nil
	}
	switch v {
	case "text", "json":
		return v, nil
	default:
		return "", newUsageError("invalid --format %q (must be text or json)", flagVal)
	}
}

func writeTrajectoryJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func trajectoryContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func sanitizeTrajectoryFilenamePart(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		isSafe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if isSafe {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		return "session"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

func sanitizeTrajectoryTerminalText(s string) string {
	cleaned := util.StripANSI(s)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatTrajectoryBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

var _ = hubclient.TrajectoryListOptions{}
