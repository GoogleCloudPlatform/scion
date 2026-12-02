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
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	artifactDraftsRmRev  int
	artifactDraftsRmJSON bool
)

var artifactDraftsRmCmd = &cobra.Command{
	Use:   "rm <ref>",
	Short: "Delete your saved review draft for an artifact",
	Long: `Delete your own saved review draft for an artifact
(requires the hub.artifacts_review_drafts experiment).

Only your own draft is affected; no other reviewer's draft can be removed.
Pass --rev <n> to delete conditionally only if the stored draft is still at
revision n (the Hub answers 409 draft_conflict if a newer save exists).

Examples:
  scion artifact drafts rm scion://artifact/5f1c2d3e-...
  scion artifact drafts rm scion://artifact/5f1c2d3e-... --rev 2`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		_, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
		defer cancel()
		return rmArtifactReviewDraft(ctx, client.Artifacts(), cmd.OutOrStdout(), rmArtifactReviewDraftParams{
			Ref:    args[0],
			Rev:    artifactDraftsRmRev,
			RevSet: cmd.Flags().Changed("rev"),
			JSON:   artifactDraftsRmJSON || isJSONOutput(),
		})
	},
}

func init() {
	artifactDraftsRmCmd.Flags().IntVar(&artifactDraftsRmRev, "rev", 0, "Delete only if the stored draft revision equals this positive integer")
	artifactDraftsRmCmd.Flags().BoolVar(&artifactDraftsRmJSON, "json", false, "Print the result as JSON")
	artifactDraftsCmd.AddCommand(artifactDraftsRmCmd)
}

type rmArtifactReviewDraftParams struct {
	Ref    string
	Rev    int
	RevSet bool
	JSON   bool
}

func rmArtifactReviewDraft(ctx context.Context, svc hubclient.ArtifactService, out io.Writer, p rmArtifactReviewDraftParams) error {
	if p.RevSet && p.Rev <= 0 {
		return errors.New("--rev must be a positive integer")
	}
	if !p.RevSet && p.Rev < 0 {
		return errors.New("--rev must be a positive integer")
	}
	id, seq, err := artifacts.ParseRef(p.Ref)
	if err != nil {
		return err
	}
	if seq != 0 {
		return fmt.Errorf("review drafts are per artifact, not per version; give the reference without @%d", seq)
	}
	if err := svc.DeleteReviewDraft(ctx, id, p.Rev); err != nil {
		return fmt.Errorf("delete review draft: %w%s", err, reviewDraftErrorHint(err, false))
	}
	if p.JSON {
		return writeJSONTo(out, map[string]any{
			"artifactId": id,
			"deleted":    true,
		})
	}
	_, _ = fmt.Fprintf(out, "Removed review draft for %s\n", artifacts.FormatRef(id, 0))
	return nil
}
