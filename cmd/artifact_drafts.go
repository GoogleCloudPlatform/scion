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
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var artifactDraftsJSON bool

var artifactDraftsCmd = &cobra.Command{
	Use:   "drafts",
	Short: "List, pull, or remove your saved review drafts",
	Long: `List, pull, or remove your own saved artifact review drafts
(requires the hub.artifacts_review_drafts experiment).

Running 'scion artifact drafts' with no subcommand lists your saved drafts
(metadata only; draft bodies are fetched only by 'pull'). Only your own drafts
on artifacts you can still read and review are shown.

Commands:
  scion artifact drafts [list] [--json]               List your saved review drafts
  scion artifact drafts pull <ref> [--out] [--force]  Pull a saved review draft to a private file
  scion artifact drafts rm <ref> [--rev <n>]          Delete your saved review draft`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		_, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
		defer cancel()
		return listArtifactReviewDrafts(ctx, client.Artifacts(), cmd.OutOrStdout(), artifactDraftsJSON || isJSONOutput())
	},
}

func init() {
	artifactDraftsCmd.Flags().BoolVar(&artifactDraftsJSON, "json", false, "Print the raw JSON response")
	artifactCmd.AddCommand(artifactDraftsCmd)
}

// reviewDraftErrorHint formats an actionable hint for review-draft API errors,
// distinguishing collection-level 404s (where hub.artifacts_review_drafts is
// off and there is no target artifact) from per-artifact 404s.
func reviewDraftErrorHint(err error, collection bool) string {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && !isArtifactRouteNotFound(apiErr) {
		if collection {
			return "\nReview drafts are not enabled on this hub (requires the hub.artifacts_review_drafts experiment)."
		}
		return artifactErrorHint(err, false) + " Review drafts also require the hub.artifacts_review_drafts experiment."
	}
	return artifactErrorHint(err, false)
}

func listArtifactReviewDrafts(ctx context.Context, svc hubclient.ArtifactService, out io.Writer, jsonOut bool) error {
	resp, err := svc.ListReviewDrafts(ctx)
	if err != nil {
		return fmt.Errorf("list review drafts: %w%s", err, reviewDraftErrorHint(err, true))
	}
	if resp == nil {
		return errors.New("list review drafts: received empty response")
	}
	if jsonOut {
		if resp.Drafts == nil {
			resp.Drafts = []hubclient.ArtifactReviewDraftListItem{}
		}
		return writeJSONTo(out, resp)
	}
	if len(resp.Drafts) == 0 {
		_, _ = fmt.Fprintln(out, "No saved review drafts.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REF\tTITLE\tENTRY\tBASE\tREV\tSAVED")
	for _, d := range resp.Drafts {
		base := fmt.Sprintf("v%d", d.Base)
		if d.CurrentSeq > d.Base {
			base = fmt.Sprintf("v%d (latest v%d)", d.Base, d.CurrentSeq)
		}
		title := safeText(d.Title)
		if title == "" {
			title = "-"
		}
		saved := "-"
		if !d.SavedAt.IsZero() {
			saved = clitime.Relative(d.SavedAt)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
			artifacts.FormatRef(d.ArtifactID, 0),
			title,
			safeText(d.Entry),
			base,
			d.Rev,
			saved,
		)
	}
	return tw.Flush()
}
