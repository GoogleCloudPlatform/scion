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
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var agentCmd = &cobra.Command{
	Use:   "agent",
	Short: "Administrative operations on a running agent",
}

var agentAcknowledgeMountsCmd = &cobra.Command{
	Use:   "acknowledge-mounts <agent>",
	Short: "Acknowledge a missing host bind-mount source hold on a running agent",
	Long: `Run a live bind-mount verification check on a running agent's container and
acknowledge a missing host bind source hold (ptone/scion#7171).

When a Runtime Broker starts and finds a legacy running container whose host
bind source is missing on disk (for example after a planned host directory
move), the broker holds the agent unverified and refuses start, restart, exec,
attach, keys, reset-auth, and message operations until an administrator
acknowledges the hold.

The Runtime Broker re-inspects the container live before recording an
in-memory acknowledgement bound to the current bind set and missing volume
indices. If any bind reaches a Runtime Broker control path, acknowledgement is
refused and the container is stopped immediately.

This command requires a human Hub administrator session and is not available
in agent mode.`,
	Args: cobra.ExactArgs(1),
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return getAgentNames(cmd, args, toComplete)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}
		agentName := api.Slugify(args[0])
		return acknowledgeAgentMountsViaHub(hubCtx, agentName)
	},
}

func init() {
	agentCmd.AddCommand(agentAcknowledgeMountsCmd)
	rootCmd.AddCommand(agentCmd)
}

func acknowledgeAgentMountsViaHub(hubCtx *HubContext, agentName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	// Resolve agent slug to ID when scoped to a project.
	agentID := agentName
	if projectID != "" {
		agents, err := hubCtx.Client.ProjectAgents(projectID).List(ctx, nil)
		if err == nil {
			for _, a := range agents.Agents {
				if a.Slug == agentName || a.Name == agentName || a.ID == agentName {
					agentID = a.ID
					break
				}
			}
		}
	}

	acker, ok := hubCtx.Client.Agents().(hubclient.MountAcknowledger)
	if !ok {
		return fmt.Errorf("hub client does not support acknowledge-mounts")
	}

	res, err := acker.AcknowledgeMounts(ctx, agentID)
	if err != nil {
		return fmt.Errorf("failed to acknowledge mounts for agent %q: %w", agentName, err)
	}

	if isJSONOutput() {
		return outputJSON(res)
	}

	switch res.Status {
	case "verified":
		fmt.Printf("Mounts for agent %q verified cleanly; hold cleared.\n", agentName)
	default:
		fmt.Printf("Acknowledged missing bind-mount hold for agent %q (missing_indices=%v).\n", agentName, res.MissingIndices)
	}
	return nil
}
