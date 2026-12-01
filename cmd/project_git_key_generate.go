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
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	projectGitKeyGenerateRotate          bool
	projectGitKeyGenerateExpectedVersion int
)

var projectGitKeyGenerateCmd = &cobra.Command{
	Use:   "generate",
	Short: "Generate a new ed25519 Git SSH key on the Hub for the project",
	Long: `Generate a new ed25519 SSH keypair on the Hub for the current project.
The private key stays on the Hub and is never returned or printed.
Pass --rotate (or --expected-version) to replace an existing key.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, projectID, err := resolveProjectForGitKey()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitKeyGenerate(ctx, client.Projects(), projectID, projectGitKeyGenerateRotate, projectGitKeyGenerateExpectedVersion, cmd.OutOrStdout())
	},
}

func runProjectGitKeyGenerate(ctx context.Context, projects hubclient.ProjectService, projectID string, rotate bool, expectedVersion int, out io.Writer) error {
	if expectedVersion < 0 {
		return fmt.Errorf("--expected-version must be >= 0")
	}
	if rotate && expectedVersion == 0 {
		cur, err := projects.GetGitSSHKey(ctx, projectID)
		if err != nil {
			return wrapHubError(err)
		}
		expectedVersion = cur.Version
	}

	key, err := projects.PutGitSSHKey(ctx, projectID, &hubclient.PutProjectGitSSHKeyRequest{
		Generate:        true,
		ExpectedVersion: expectedVersion,
	})
	if err != nil {
		return wrapHubError(err)
	}
	if isJSONOutput() {
		return outputJSON(key)
	}
	printProjectGitSSHKey(out, key)
	return nil
}

func init() {
	projectGitKeyGenerateCmd.Flags().BoolVar(&projectGitKeyGenerateRotate, "rotate", false, "Rotate an existing project SSH key (reads current version automatically)")
	projectGitKeyGenerateCmd.Flags().IntVar(&projectGitKeyGenerateExpectedVersion, "expected-version", 0, "Expected current key version for optimistic concurrency (0 = create)")
}
