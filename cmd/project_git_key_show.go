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
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var projectGitKeyShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the project's Git SSH public key and pinned host keys",
	Long:  `Show public metadata (public key, SHA256 fingerprint, key type, version, and pinned known_hosts) for the current project's dedicated Git SSH key.`,
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, projectID, err := resolveProjectForGitKey()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitKeyShow(ctx, client.Projects(), projectID, cmd.OutOrStdout())
	},
}

func runProjectGitKeyShow(ctx context.Context, projects hubclient.ProjectService, projectID string, out io.Writer) error {
	key, err := projects.GetGitSSHKey(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if isJSONOutput() {
		return outputJSON(key)
	}
	printProjectGitSSHKey(out, key)
	return nil
}
