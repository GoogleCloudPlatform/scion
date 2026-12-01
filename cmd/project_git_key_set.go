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
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	projectGitKeySetFile            string
	projectGitKeySetRotate          bool
	projectGitKeySetExpectedVersion int
)

var projectGitKeySetCmd = &cobra.Command{
	Use:   "set --file <path>",
	Short: "Upload an SSH private key file for the project",
	Long: `Upload an existing SSH private key (ed25519, ecdsa p256/p384, or RSA >= 3072 bits;
unencrypted) from a local file (or '-' for stdin) to the Hub for the current project.
Private key bytes are never printed or echoed. Pass --rotate (or --expected-version)
to replace an existing key.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(projectGitKeySetFile) == "" {
			return fmt.Errorf("--file is required")
		}
		var raw []byte
		var err error
		if projectGitKeySetFile == "-" {
			raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 128<<10))
		} else {
			raw, err = os.ReadFile(projectGitKeySetFile)
		}
		if err != nil {
			return fmt.Errorf("failed to read private key file: %w", err)
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			return fmt.Errorf("private key file is empty")
		}

		client, projectID, err := resolveProjectForGitKey()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitKeySet(ctx, client.Projects(), projectID, string(raw), projectGitKeySetRotate, projectGitKeySetExpectedVersion, cmd.OutOrStdout())
	},
}

func runProjectGitKeySet(ctx context.Context, projects hubclient.ProjectService, projectID, privateKey string, rotate bool, expectedVersion int, out io.Writer) error {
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
		PrivateKey:      privateKey,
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
	projectGitKeySetCmd.Flags().StringVarP(&projectGitKeySetFile, "file", "f", "", "Path to SSH private key file (or '-' for stdin)")
	projectGitKeySetCmd.Flags().BoolVar(&projectGitKeySetRotate, "rotate", false, "Rotate an existing project SSH key (reads current version automatically)")
	projectGitKeySetCmd.Flags().IntVar(&projectGitKeySetExpectedVersion, "expected-version", 0, "Expected current key version for optimistic concurrency (0 = create)")
}
