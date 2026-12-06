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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

// adminAttachmentsBackfillTimeout bounds a backfill HTTP call. Injectable for tests.
var adminAttachmentsBackfillTimeout = 30 * time.Minute

var attachmentsBackfillClientLoader = func() (hubclient.ArtifactService, error) {
	_, client, err := loadHubClient()
	if err != nil {
		return nil, err
	}
	return client.Artifacts(), nil
}

var (
	adminAttachmentsBackfillDryRun    bool
	adminAttachmentsBackfillBatchSize int
	adminAttachmentsBackfillJSON      bool
)

var adminAttachmentsCmd = &cobra.Command{
	Use:   "attachments",
	Short: "Administrative chat attachment operations",
	Long: `Administrative operations for managing chat attachments on a Scion Hub.

These commands talk to the running Scion Hub over its administrative API and
require a Hub administrator identity with hub.maintenance.execute permission.`,
}

var adminAttachmentsBackfillCmd = &cobra.Command{
	Use:   "backfill",
	Short: "Backfill legacy local-disk chat attachments into the artifact service",
	Long: `Copy existing legacy local-disk chat attachments into the Hub's artifact
service as message-scoped artifacts while keeping existing attachment IDs
resolvable.

The operation is resumable and idempotent. Legacy files on disk and message
metadata are never deleted by this command. Run with --dry-run first to inspect
counts before copying bytes.

Requires hub.attachment_artifacts to be enabled and artifact storage to be
configured on the Hub.

Examples:
  # Preview counts without modifying storage or database
  scion admin attachments backfill --dry-run

  # Run the backfill with default batch size (100)
  scion admin attachments backfill

  # Run with a smaller batch size and JSON output
  scion admin attachments backfill --batch-size 50 --json`,
	Args: cobra.NoArgs,
	RunE: runAdminAttachmentsBackfill,
}

func init() {
	adminAttachmentsCmd.AddCommand(adminAttachmentsBackfillCmd)
	adminCmd.AddCommand(adminAttachmentsCmd)

	adminAttachmentsBackfillCmd.Flags().BoolVar(&adminAttachmentsBackfillDryRun, "dry-run", false, "Report counts without uploading bytes or writing artifact rows")
	adminAttachmentsBackfillCmd.Flags().IntVar(&adminAttachmentsBackfillBatchSize, "batch-size", 100, "Number of legacy attachments to scan per batch (1-500)")
	adminAttachmentsBackfillCmd.Flags().BoolVar(&adminAttachmentsBackfillJSON, "json", false, "Output result as JSON")
}

func runAdminAttachmentsBackfill(cmd *cobra.Command, _ []string) error {
	if adminAttachmentsBackfillBatchSize <= 0 {
		return newUsageError("--batch-size must be positive")
	}

	svc, err := attachmentsBackfillClientLoader()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), adminAttachmentsBackfillTimeout)
	defer cancel()

	res, err := svc.BackfillAttachments(ctx, &hubclient.AttachmentsBackfillRequest{
		DryRun:    adminAttachmentsBackfillDryRun,
		BatchSize: adminAttachmentsBackfillBatchSize,
	})
	if err != nil {
		return fmt.Errorf("attachment backfill failed: %w", err)
	}

	out := cmd.OutOrStdout()
	if adminAttachmentsBackfillJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	renderAttachmentsBackfillResult(out, res)
	return nil
}

func renderAttachmentsBackfillResult(out io.Writer, res *hubclient.AttachmentsBackfillResult) {
	mode := "Backfill complete"
	if res.DryRun {
		mode = "Dry run complete (no changes made)"
	}
	_, _ = fmt.Fprintf(out, "%s:\n", mode)
	_, _ = fmt.Fprintf(out, "  Attachments scanned:      %d\n", res.AttachmentsScanned)
	_, _ = fmt.Fprintf(out, "  Attachments backfilled:   %d\n", res.AttachmentsBackfilled)
	_, _ = fmt.Fprintf(out, "  Messages linked:          %d\n", res.MessagesLinked)
	_, _ = fmt.Fprintf(out, "  Artifacts created:        %d\n", res.ArtifactsCreated)
	_, _ = fmt.Fprintf(out, "  Bytes:                    %d\n", res.Bytes)
	_, _ = fmt.Fprintf(out, "  Already backfilled:       %d\n", res.AlreadyBackfilled)
	_, _ = fmt.Fprintf(out, "  Skipped (total):          %d (unlinked >24h: %d, unlinked <=24h: %d, missing: %d, deleted msgs: %d)\n",
		res.Skipped, res.SkippedUnlinkedStale, res.SkippedUnlinkedRecent, res.SkippedMissing, res.SkippedDeletedMessages)
	_, _ = fmt.Fprintf(out, "  Failed:                   %d\n", res.Failed)
	for _, e := range res.Errors {
		if e.MessageID != "" {
			_, _ = fmt.Fprintf(out, "  Error [%s / %s]: %s\n", e.AttachmentID, e.MessageID, e.Error)
		} else {
			_, _ = fmt.Fprintf(out, "  Error [%s]: %s\n", e.AttachmentID, e.Error)
		}
	}
}
