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
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/spf13/cobra"
)

const (
	bulkLifecycleMaxInactiveDays = 36500
	bulkPreviewTimeout           = 30 * time.Second
	bulkExecutePageTimeout       = 5 * time.Minute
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
	cmd.Flags().IntVar(&f.inactiveDays, "inactive-days", 0, "Select conversations inactive for at least N days (bulk mode, 1-36500)")
	cmd.Flags().StringVar(&f.kind, "kind", "direct", "Conversation kind for bulk mode: direct, group, or all")
	cmd.Flags().StringVar(&f.peerKind, "peer-kind", "agent", "Direct-message peer kind for bulk mode: agent, user, or any")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "Preview matching conversations without making changes (bulk mode)")
	cmd.Flags().IntVar(&f.limit, "limit", 100, "Maximum conversations per bulk request (default 100, max 500)")
	if allowExcludeArchived {
		cmd.Flags().BoolVar(&f.excludeArchived, "exclude-archived", false, "Exclude already-archived conversations from bulk delete")
	}
}

func hasBulkModeFlag(cmd *cobra.Command) bool {
	for _, name := range []string{"inactive-days", "kind", "peer-kind", "dry-run", "limit", "exclude-archived"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			return true
		}
	}
	return false
}

func explicitBulkProjectFlag(cmd *cobra.Command) string {
	if !cmd.Flags().Changed("project") || projectSource == targetSourceContext {
		return ""
	}
	return strings.TrimSpace(projectPath)
}

func resolveBulkProjectID(ctx context.Context, client hubclient.Client, uat bool, ref string) (string, error) {
	if hubsync.IsHubProjectRef(ref) {
		id, _, err := resolveHubProjectByRef(ctx, client, ref, uat)
		if err != nil {
			return "", err
		}
		return id, nil
	}
	res, err := resolveHubProject(ctx, client, uat, true)
	if err != nil {
		return "", err
	}
	if res.UnlinkedDir != "" {
		return "", unlinkedScopeProjectError(res.UnlinkedDir)
	}
	if res.ID == "" {
		return "", fmt.Errorf("could not resolve project %q on the hub", ref)
	}
	return res.ID, nil
}

func executeConversationBulk(
	ctx context.Context,
	cmd *cobra.Command,
	client hubclient.Client,
	uat bool,
	action string,
	opts conversationBulkFlags,
) error {
	if opts.inactiveDays < 1 || opts.inactiveDays > bulkLifecycleMaxInactiveDays {
		return fmt.Errorf("--inactive-days must be between 1 and %d", bulkLifecycleMaxInactiveDays)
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

	limit := opts.limit
	if limit < 1 {
		return fmt.Errorf("--limit must be >= 1")
	}

	// Direct-only bulk ignores any project flag/context entirely.
	// Group/all bulk requires an explicitly passed --project/-g and resolves
	// slug, name, UUID, git URL, or linked path to the Hub project UUID.
	projectID := ""
	if wantGroup {
		ref := strings.TrimSpace(opts.project)
		if ref == "" {
			return fmt.Errorf("--kind %s requires an explicit --project/-g", opts.kind)
		}
		resolveCtx, resolveCancel := context.WithTimeout(ctx, bulkPreviewTimeout)
		resolvedID, err := resolveBulkProjectID(resolveCtx, client, uat, ref)
		resolveCancel()
		if err != nil {
			return err
		}
		projectID = resolvedID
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

	previewCtx, previewCancel := context.WithTimeout(ctx, bulkPreviewTimeout)
	preview, err := client.Conversations().Bulk(previewCtx, previewReq)
	previewCancel()
	if err != nil {
		return formatBulkLifecycleError(action, projectID, err)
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

	actionableCount := 0
	for _, it := range preview.Items {
		if strings.HasPrefix(it.Status, "would_") {
			actionableCount++
		}
	}

	// Always print the preview table in non-JSON mode (even with --yes);
	// in JSON mode, print the preview table to stderr only when prompting so
	// --json stdout remains pure JSON.
	if !isJSONOutput() {
		printBulkPreviewTable(cmd.OutOrStdout(), preview.Items)
		if preview.Truncated {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Showing first %d matching conversations (more exist beyond --limit).\n", len(preview.Items))
		}
	}

	if !opts.yes {
		if !conversationDeleteIsTerminal() {
			return fmt.Errorf("confirmation required: pass --yes to bulk %s conversations non-interactively", action)
		}
		if isJSONOutput() {
			printBulkPreviewTable(cmd.ErrOrStderr(), preview.Items)
			if preview.Truncated {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Showing first %d matching conversations (more exist beyond --limit).\n", len(preview.Items))
			}
		}

		if actionableCount == 0 && !preview.Truncated {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "No actionable conversations to %s.\n", action)
			return nil
		}

		verb := "Archive"
		if action == "delete" {
			verb = "Delete"
		}
		countStr := fmt.Sprintf("%d", actionableCount)
		if preview.Truncated {
			countStr += "+"
		}
		plural := "conversations"
		if actionableCount == 1 && !preview.Truncated {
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
	// Apply the 5-minute timeout per execute request rather than across the
	// entire multi-page loop. Deduplicate by conversationId (keeping last
	// status) so persistent skips or errors that reappear across pages are
	// never double-counted.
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

	itemOrder := make([]string, 0, len(preview.Items))
	itemsByID := make(map[string]hubclient.BulkLifecycleItem, len(preview.Items))
	lastTruncated := false
	for {
		pageCtx, pageCancel := context.WithTimeout(ctx, bulkExecutePageTimeout)
		page, err := client.Conversations().Bulk(pageCtx, execReq)
		pageCancel()
		if err != nil {
			return formatBulkLifecycleError(action, projectID, err)
		}
		for _, it := range page.Items {
			id := it.ConversationID
			if id == "" {
				id = it.Key
			}
			if _, seen := itemsByID[id]; !seen {
				itemOrder = append(itemOrder, id)
			}
			itemsByID[id] = it
		}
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

	allItems := make([]hubclient.BulkLifecycleItem, 0, len(itemOrder))
	for _, id := range itemOrder {
		allItems = append(allItems, itemsByID[id])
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
		if lastTruncated {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "More candidates remain; re-run to continue.")
		}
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

func formatBulkLifecycleError(action, projectID string, err error) error {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		msgLower := strings.ToLower(apiErr.Message)
		if strings.Contains(msgLower, "project") {
			if projectID != "" {
				return fmt.Errorf("project %q not found: %w", projectID, err)
			}
			return fmt.Errorf("project not found: %w", err)
		}
		if strings.Contains(msgLower, "conversation") {
			return fmt.Errorf("conversation lifecycle is not enabled on this hub (experiment hub.conversation_lifecycle)")
		}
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
	_, _ = fmt.Fprintln(tw, "KIND\tPEER/THREAD\tLAST ACTIVITY\tARCHIVED\tSTATUS")
	for _, it := range items {
		label := bulkItemLabel(it)
		lastAct := "-"
		if !it.LastActivityAt.IsZero() {
			lastAct = clitime.Format(it.LastActivityAt, clitime.Full)
		}
		archived := "no"
		if it.ArchivedAt != nil {
			archived = clitime.Format(*it.ArchivedAt, clitime.Full)
		}
		status := it.Status
		if status == "skipped" && it.Reason != nil && *it.Reason != "" {
			status = fmt.Sprintf("skipped (%s)", *it.Reason)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", it.Kind, label, lastAct, archived, status)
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
