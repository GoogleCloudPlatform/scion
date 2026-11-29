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
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

type conversationBulkFlags struct {
	inactiveDays    int
	kind            string
	peerKind        string
	project         string
	dryRun          bool
	yes             bool
	limit           int
	excludeArchived bool
}

func registerBulkFlags(cmd *cobra.Command, f *conversationBulkFlags, allowExcludeArchived bool) {
	cmd.Flags().IntVar(&f.inactiveDays, "inactive-days", 0, "Select conversations inactive for at least N days (bulk mode)")
	cmd.Flags().StringVar(&f.kind, "kind", "direct", "Conversation kind for bulk mode: direct, group, or all")
	cmd.Flags().StringVar(&f.peerKind, "peer-kind", "agent", "Direct-message peer kind for bulk mode: agent, user, or any")
	cmd.Flags().StringVar(&f.project, "project", "", "Project ID for group conversations in bulk mode")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "Preview matching conversations without making changes (bulk mode)")
	cmd.Flags().IntVar(&f.limit, "limit", 100, "Maximum conversations per bulk request (default 100, max 500)")
	if allowExcludeArchived {
		cmd.Flags().BoolVar(&f.excludeArchived, "exclude-archived", false, "Exclude already-archived conversations from bulk delete")
	}
}

func hasBulkModeFlag(cmd *cobra.Command) bool {
	for _, name := range []string{"inactive-days", "kind", "peer-kind", "project", "dry-run", "limit", "exclude-archived"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			return true
		}
	}
	return false
}

func executeConversationBulk(
	ctx context.Context,
	cmd *cobra.Command,
	client hubclient.Client,
	defaultProjectID string,
	action string,
	opts conversationBulkFlags,
) error {
	if opts.inactiveDays < 1 {
		return fmt.Errorf("--inactive-days must be >= 1 when using bulk mode")
	}

	var kinds []string
	var wantGroup bool
	switch opts.kind {
	case "", "direct":
		kinds = []string{"direct"}
	case "group":
		kinds = []string{"group"}
		wantGroup = true
	case "all":
		kinds = []string{"direct", "group"}
		wantGroup = true
	default:
		return fmt.Errorf("invalid --kind %q: must be direct, group, or all", opts.kind)
	}

	peerKind := opts.peerKind
	if peerKind == "" {
		peerKind = "agent"
	}
	switch peerKind {
	case "agent", "user", "any":
	default:
		return fmt.Errorf("invalid --peer-kind %q: must be agent, user, or any", peerKind)
	}

	projectID := strings.TrimSpace(opts.project)
	if wantGroup {
		if projectID == "" {
			projectID = strings.TrimSpace(defaultProjectID)
		}
		if projectID == "" {
			return fmt.Errorf("--project is required when --kind is %q", opts.kind)
		}
	} else if projectID != "" {
		return fmt.Errorf("--project is only valid when --kind is group or all")
	}

	limit := opts.limit
	if limit < 1 {
		return fmt.Errorf("--limit must be >= 1")
	}

	days := opts.inactiveDays
	dryRunTrue := true
	previewReq := hubclient.BulkLifecycleRequest{
		Action:       action,
		InactiveDays: &days,
		Kinds:        kinds,
		PeerKind:     peerKind,
		ProjectID:    projectID,
		DryRun:       &dryRunTrue,
		Limit:        &limit,
	}
	if action == "delete" {
		includeArchived := !opts.excludeArchived
		previewReq.IncludeArchived = &includeArchived
	}

	preview, err := client.Conversations().Bulk(ctx, previewReq)
	if err != nil {
		return formatBulkLifecycleError(action, err)
	}

	if opts.dryRun {
		if isJSONOutput() {
			return writeBulkJSON(cmd.OutOrStdout(), preview)
		}
		if len(preview.Items) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No matching conversations found.")
			return nil
		}
		printBulkPreviewTable(cmd.OutOrStdout(), preview.Items)
		if preview.Truncated {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Showing first %d matching conversations (more exist beyond --limit).\n", len(preview.Items))
		}
		return nil
	}

	if len(preview.Items) == 0 {
		if isJSONOutput() {
			return writeBulkJSON(cmd.OutOrStdout(), &hubclient.BulkLifecycleResponse{
				DryRun:         false,
				Action:         action,
				InactiveBefore: preview.InactiveBefore,
				Items:          []hubclient.BulkLifecycleItem{},
				Truncated:      false,
			})
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No matching conversations found.")
		return nil
	}

	// Print preview table before confirmation.
	if !opts.yes {
		if !conversationDeleteIsTerminal() {
			return fmt.Errorf("confirmation required: pass --yes to bulk %s conversations non-interactively", action)
		}
		previewOut := cmd.OutOrStdout()
		if isJSONOutput() {
			previewOut = cmd.ErrOrStderr()
		}
		printBulkPreviewTable(previewOut, preview.Items)
		if preview.Truncated {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Showing first %d matching conversations (more exist beyond --limit).\n", len(preview.Items))
		}

		verb := "Archive"
		if action == "delete" {
			verb = "Delete"
		}
		countStr := fmt.Sprintf("%d", len(preview.Items))
		if preview.Truncated {
			countStr += "+"
		}
		plural := "conversations"
		if len(preview.Items) == 1 && !preview.Truncated {
			plural = "conversation"
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s %s %s? [y/N]: ", verb, countStr, plural)
		reader := bufio.NewReader(cmd.InOrStdin())
		line, readErr := reader.ReadString('\n')
		if readErr != nil && len(line) == 0 {
			return fmt.Errorf("failed to read confirmation: %w", readErr)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Cancelled.")
			return nil
		}
	}

	// Execute loop: echo preview's inactiveBefore and page while truncated.
	dryRunFalse := false
	cutoff := preview.InactiveBefore
	execReq := hubclient.BulkLifecycleRequest{
		Action:          action,
		InactiveBefore:  &cutoff,
		Kinds:           kinds,
		PeerKind:        peerKind,
		ProjectID:       projectID,
		IncludeArchived: previewReq.IncludeArchived,
		DryRun:          &dryRunFalse,
		Limit:           &limit,
	}

	var allItems []hubclient.BulkLifecycleItem
	lastTruncated := false
	for {
		page, err := client.Conversations().Bulk(ctx, execReq)
		if err != nil {
			return formatBulkLifecycleError(action, err)
		}
		allItems = append(allItems, page.Items...)
		lastTruncated = page.Truncated

		mutated := 0
		for _, it := range page.Items {
			if it.Status == "deleted" || it.Status == "archived" {
				mutated++
			}
		}
		if !page.Truncated || mutated == 0 {
			break
		}
	}

	if allItems == nil {
		allItems = []hubclient.BulkLifecycleItem{}
	}

	if isJSONOutput() {
		if err := writeBulkJSON(cmd.OutOrStdout(), &hubclient.BulkLifecycleResponse{
			DryRun:         false,
			Action:         action,
			InactiveBefore: cutoff,
			Items:          allItems,
			Truncated:      lastTruncated,
		}); err != nil {
			return err
		}
	} else {
		printBulkSummary(cmd.OutOrStdout(), action, allItems)
	}

	failed := 0
	for _, it := range allItems {
		if it.Status != "deleted" && it.Status != "archived" && it.Status != "skipped" {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("bulk %s failed for %d conversation(s)", action, failed)
	}
	return nil
}

func formatBulkLifecycleError(action string, err error) error {
	if apiclient.IsNotFoundError(err) {
		return fmt.Errorf("conversation lifecycle is not enabled on this hub (experiment hub.conversation_lifecycle)")
	}
	return fmt.Errorf("bulk %s failed: %w", action, err)
}

func writeBulkJSON(w io.Writer, resp *hubclient.BulkLifecycleResponse) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(resp)
}

func printBulkPreviewTable(w io.Writer, items []hubclient.BulkLifecycleItem) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KIND\tPEER/THREAD\tLAST ACTIVITY\tARCHIVED")
	for _, it := range items {
		label := bulkItemLabel(it)
		lastAct := "-"
		if !it.LastActivityAt.IsZero() {
			lastAct = it.LastActivityAt.UTC().Format("2006-01-02 15:04:05Z")
		}
		archived := "no"
		if it.ArchivedAt != nil {
			archived = it.ArchivedAt.UTC().Format("2006-01-02")
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", it.Kind, label, lastAct, archived)
	}
	_ = tw.Flush()
}

func bulkItemLabel(it hubclient.BulkLifecycleItem) string {
	if it.Kind == "direct" {
		if it.Peer != nil {
			if it.Peer.Name != "" {
				return it.Peer.Name
			}
			if it.Peer.ID != "" {
				return it.Peer.ID
			}
		}
		if it.DisplayName != "" {
			return it.DisplayName
		}
		return it.Key
	}
	if it.DisplayName != "" {
		return "#" + it.DisplayName
	}
	return it.Key
}

func printBulkSummary(w io.Writer, action string, items []hubclient.BulkLifecycleItem) {
	counts := make(map[string]int)
	skipReasons := make(map[string]int)
	for _, it := range items {
		counts[it.Status]++
		if it.Status == "skipped" && it.Reason != nil && *it.Reason != "" {
			skipReasons[*it.Reason]++
		}
	}

	if action == "delete" {
		_, _ = fmt.Fprintf(w, "Deleted: %d\n", counts["deleted"])
	} else {
		_, _ = fmt.Fprintf(w, "Archived: %d\n", counts["archived"])
	}
	if skipped := counts["skipped"]; skipped > 0 {
		if len(skipReasons) > 0 {
			reasons := make([]string, 0, len(skipReasons))
			for r := range skipReasons {
				reasons = append(reasons, r)
			}
			sort.Strings(reasons)
			parts := make([]string, 0, len(reasons))
			for _, r := range reasons {
				parts = append(parts, fmt.Sprintf("%s: %d", r, skipReasons[r]))
			}
			_, _ = fmt.Fprintf(w, "Skipped: %d (%s)\n", skipped, strings.Join(parts, ", "))
		} else {
			_, _ = fmt.Fprintf(w, "Skipped: %d\n", skipped)
		}
	}
	failed := 0
	for st, c := range counts {
		if st != "deleted" && st != "archived" && st != "skipped" {
			failed += c
		}
	}
	if failed > 0 {
		_, _ = fmt.Fprintf(w, "Failed: %d\n", failed)
	}
}
