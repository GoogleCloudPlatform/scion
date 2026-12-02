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
	"time"

	"github.com/spf13/cobra"
)

var artifactDraftsListJSON bool

var artifactDraftsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your saved review drafts",
	Long: `List metadata for your own saved artifact review drafts, newest save first
(requires the hub.artifacts_review_drafts experiment).

Artifacts you can no longer read or review are omitted. Draft bodies and notes
are never included in the list response; use 'scion artifact drafts pull <ref>'
to write a draft's body to a local private file.

Examples:
  scion artifact drafts list
  scion artifact drafts list --json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		_, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
		defer cancel()
		return listArtifactReviewDrafts(ctx, client.Artifacts(), cmd.OutOrStdout(), artifactDraftsListJSON || isJSONOutput())
	},
}

func init() {
	artifactDraftsListCmd.Flags().BoolVar(&artifactDraftsListJSON, "json", false, "Print the raw JSON response")
	artifactDraftsCmd.AddCommand(artifactDraftsListCmd)
}
