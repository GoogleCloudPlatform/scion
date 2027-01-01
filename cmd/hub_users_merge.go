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
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

var (
	hubUsersMergeSource         string
	hubUsersMergeTarget         string
	hubUsersMergeDryRun         bool
	hubUsersMergeCommit         bool
	hubUsersMergePreviewHash    string
	hubUsersMergeConflictPolicy string
	hubUsersMergeConflicts      []string

	hubUsersMergesLimit  int
	hubUsersMergesCursor string

	// Test seams for interactive confirmation.
	usersMergeConfirm = func(prompt string) bool {
		return hubsync.ConfirmAction(prompt, false, false)
	}
	usersMergeIsTerminal = util.IsTerminal
)

var errMergeCommitNeedsConfirmation = errors.New("not merged: committing a user merge needs confirmation, and stdin is not a terminal; " +
	"pass --yes (or --non-interactive, or the cli.interactive_disabled setting, which imply it) to confirm")

var hubUsersIdentitiesCmd = &cobra.Command{
	Use:   "identities <user-id-or-email>",
	Short: "List a user's linked external identities",
	Long: `List the external identities linked to a Hub user profile.

Requires Hub admin user.update permission and the hub.multi_identity experiment.

Examples:
  scion hub users identities alice@example.com
  scion hub users identities 550e8400-e29b-41d4-a716-446655440000 --json`,
	Args: cobra.ExactArgs(1),
	RunE: runHubUsersIdentities,
}

var hubUsersMergeCmd = &cobra.Command{
	Use:   "merge [SOURCE TARGET]",
	Short: "Preview or commit a duplicate-user merge",
	Long: `Merge a duplicate source user profile into a surviving target user profile.

Specify users with --source and --target (each accepts a user ID or email),
or as two positional arguments: <source> <target>.

By default (or with --dry-run), this command runs a read-only preview and
prints affected entity counts, key/single-row conflicts, any running-agent
blockers, any expected admin promotion, and the previewHash.

Pass --commit to execute the merge. Without --preview-hash, a fresh preview
is computed and displayed before prompting for confirmation (pass --yes to
skip the prompt in non-interactive runs).

For colliding user-scoped keys (secrets, env vars, templates, skills, harness
configs), pass --conflict-policy keep_target|rename_source as a default,
and/or repeatable --conflict category:key=keep_target|rename_source overrides.

Requires Hub admin user.merge permission, a session credential, and the
hub.multi_identity experiment.

Examples:
  scion hub users merge --source alice@gmail.com --target alice@company.com --dry-run
  scion hub users merge --source alice@gmail.com --target alice@company.com --commit --yes
  scion hub users merge --source u-src --target u-tgt --commit --preview-hash <hash> --yes
  scion hub users merge alice@gmail.com alice@company.com --commit --conflict-policy rename_source --yes`,
	Args: cobra.MaximumNArgs(2),
	RunE: runHubUsersMerge,
}

var hubUsersMergesCmd = &cobra.Command{
	Use:   "merges",
	Short: "List completed duplicate-user merge audit records",
	Long: `List completed duplicate-user merge audit records on the Hub.

Requires Hub admin user.update permission and the hub.multi_identity experiment.

Examples:
  scion hub users merges
  scion hub users merges --limit 25 --json`,
	Args: cobra.NoArgs,
	RunE: runHubUsersMerges,
}

func init() {
	hubUsersCmd.AddCommand(hubUsersIdentitiesCmd, hubUsersMergeCmd, hubUsersMergesCmd)

	mf := hubUsersMergeCmd.Flags()
	mf.StringVar(&hubUsersMergeSource, "source", "", "Source user ID or email (to be merged away and tombstoned)")
	mf.StringVar(&hubUsersMergeTarget, "target", "", "Target user ID or email (surviving profile)")
	mf.BoolVar(&hubUsersMergeDryRun, "dry-run", false, "Preview the merge without making changes (default)")
	mf.BoolVar(&hubUsersMergeCommit, "commit", false, "Commit the merge")
	mf.StringVar(&hubUsersMergePreviewHash, "preview-hash", "", "Preview hash from a prior --dry-run (with --commit)")
	mf.StringVar(&hubUsersMergeConflictPolicy, "conflict-policy", "", "Default conflict resolution for colliding keys: keep_target or rename_source")
	mf.StringArrayVar(&hubUsersMergeConflicts, "conflict", nil, "Per-conflict resolution override in category:key=keep_target|rename_source format (repeatable)")

	hf := hubUsersMergesCmd.Flags()
	hf.IntVar(&hubUsersMergesLimit, "limit", 50, "Maximum number of merge records to return (1-200)")
	hf.StringVar(&hubUsersMergesCursor, "cursor", "", "Pagination cursor from a previous list call")
}

func runHubUsersIdentities(cmd *cobra.Command, args []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	return adminListUserIdentities(ctx, cmd.OutOrStdout(), client.Users(), args[0], isJSONOutput())
}

func adminListUserIdentities(ctx context.Context, out io.Writer, users hubclient.UserService, userRef string, asJSON bool) error {
	userID, err := resolveAdminUserRef(ctx, users, userRef)
	if err != nil {
		return err
	}
	resp, err := users.AdminListUserIdentities(ctx, userID)
	if err != nil {
		return fmt.Errorf("failed to list identities for user %s: %w", userRef, err)
	}
	return writeIdentitiesList(out, resp, asJSON)
}

type hubUsersMergeOptions struct {
	Source         string
	Target         string
	Args           []string
	DryRun         bool
	Commit         bool
	PreviewHash    string
	ConflictPolicy string
	Conflicts      []string
	Yes            bool
	JSON           bool
}

func runHubUsersMerge(cmd *cobra.Command, args []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 90*time.Second)
	defer cancel()
	return runAdminUserMerge(ctx, cmd.OutOrStdout(), client.Users(), hubUsersMergeOptions{
		Source:         hubUsersMergeSource,
		Target:         hubUsersMergeTarget,
		Args:           args,
		DryRun:         hubUsersMergeDryRun,
		Commit:         hubUsersMergeCommit,
		PreviewHash:    hubUsersMergePreviewHash,
		ConflictPolicy: hubUsersMergeConflictPolicy,
		Conflicts:      hubUsersMergeConflicts,
		Yes:            autoConfirm,
		JSON:           isJSONOutput(),
	})
}

func runAdminUserMerge(ctx context.Context, out io.Writer, users hubclient.UserService, opts hubUsersMergeOptions) error {
	if opts.DryRun && opts.Commit {
		return errors.New("--dry-run and --commit cannot be used together")
	}
	sourceRef, targetRef, err := resolveMergeEndpoints(opts.Source, opts.Target, opts.Args)
	if err != nil {
		return err
	}

	defaultPolicy, err := normalizeConflictPolicy(opts.ConflictPolicy)
	if err != nil {
		return err
	}
	explicitConflicts, err := parseConflictOverrides(opts.Conflicts)
	if err != nil {
		return err
	}
	if opts.Commit && strings.TrimSpace(opts.PreviewHash) != "" && defaultPolicy != "" {
		return errors.New("--conflict-policy cannot be combined with --preview-hash; omit --preview-hash to fetch a fresh preview or specify per-key --conflict overrides")
	}

	sourceID, err := resolveAdminUserRef(ctx, users, sourceRef)
	if err != nil {
		return fmt.Errorf("failed to resolve source user %q: %w", sourceRef, err)
	}
	targetID, err := resolveAdminUserRef(ctx, users, targetRef)
	if err != nil {
		return fmt.Errorf("failed to resolve target user %q: %w", targetRef, err)
	}
	if sourceID == targetID {
		return errors.New("source and target users must differ")
	}

	if !opts.Commit {
		preview, err := users.AdminPreviewUserMerge(ctx, &hubclient.AdminUserMergePreviewRequest{
			SourceUserID: sourceID,
			TargetUserID: targetID,
		})
		if err != nil {
			return fmt.Errorf("merge preview failed: %w", err)
		}
		return writeMergePreview(out, preview, opts.JSON)
	}

	// Commit path.
	previewHash := strings.TrimSpace(opts.PreviewHash)
	resolutions := make(map[string]string, len(explicitConflicts))
	var preview *hubclient.UserMergePreviewResponse

	if previewHash == "" {
		preview, err = users.AdminPreviewUserMerge(ctx, &hubclient.AdminUserMergePreviewRequest{
			SourceUserID: sourceID,
			TargetUserID: targetID,
		})
		if err != nil {
			return fmt.Errorf("merge preview failed: %w", err)
		}
		if len(preview.RunningAgentIDs) > 0 {
			if !opts.JSON {
				_ = writeMergePreview(out, preview, false)
			}
			return fmt.Errorf("cannot commit merge: source user owns %d running agent(s) (%s); stop them first",
				len(preview.RunningAgentIDs), strings.Join(preview.RunningAgentIDs, ", "))
		}
		previewHash = preview.PreviewHash
		if defaultPolicy != "" {
			for _, kc := range preview.KeyConflicts {
				resolutions[kc.Category+":"+kc.Key] = defaultPolicy
			}
		}
		if !opts.JSON {
			if err := writeMergePreview(out, preview, false); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(out)
		}
	}
	for k, v := range explicitConflicts {
		resolutions[k] = v
	}

	if !opts.Yes {
		if !usersMergeIsTerminal() {
			return errMergeCommitNeedsConfirmation
		}
		prompt := fmt.Sprintf("Commit merge of %s into %s (previewHash %s)? This tombstones the source user and revokes its tokens.",
			sourceRef, targetRef, previewHash)
		if !usersMergeConfirm(prompt) {
			_, _ = fmt.Fprintln(out, "Merge cancelled.")
			return nil
		}
	}

	commitReq := &hubclient.AdminUserMergeCommitRequest{
		SourceUserID: sourceID,
		TargetUserID: targetID,
		PreviewHash:  previewHash,
	}
	if len(resolutions) > 0 {
		commitReq.ConflictResolutions = resolutions
	}
	resp, err := users.AdminCommitUserMerge(ctx, commitReq)
	if err != nil {
		return fmt.Errorf("merge commit failed: %w", err)
	}
	return writeMergeCommit(out, resp, opts.JSON)
}

func runHubUsersMerges(cmd *cobra.Command, _ []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	return adminListUserMerges(ctx, cmd.OutOrStdout(), client.Users(), &hubclient.ListUserMergesOptions{
		Cursor: hubUsersMergesCursor,
		Limit:  hubUsersMergesLimit,
	}, isJSONOutput())
}

func adminListUserMerges(ctx context.Context, out io.Writer, users hubclient.UserService, opts *hubclient.ListUserMergesOptions, asJSON bool) error {
	resp, err := users.AdminListUserMerges(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to list user merges: %w", err)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	if resp == nil || len(resp.Merges) == 0 {
		_, _ = fmt.Fprintln(out, "No user merges found.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSOURCE\tTARGET\tMODE\tSTATUS\tMERGED AT")
	for _, m := range resp.Merges {
		src := m.SourceEmailSnapshot
		if src == "" {
			src = m.SourceUserID
		}
		tgt := m.TargetEmailSnapshot
		if tgt == "" {
			tgt = m.TargetUserID
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			m.ID, src, tgt, m.Mode, m.Status, m.MergedAt.UTC().Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if resp.NextCursor != "" {
		_, _ = fmt.Fprintf(out, "\nNext cursor: %s\n", resp.NextCursor)
	}
	return nil
}

func resolveMergeEndpoints(sourceFlag, targetFlag string, args []string) (string, string, error) {
	src := strings.TrimSpace(sourceFlag)
	tgt := strings.TrimSpace(targetFlag)
	if len(args) > 0 && (src != "" || tgt != "") {
		return "", "", errors.New("specify users with --source and --target OR positional <source> <target>, not both")
	}
	if len(args) == 1 {
		return "", "", errors.New("expected two positional arguments (<source> <target>) or --source and --target flags")
	}
	if len(args) == 2 {
		src = strings.TrimSpace(args[0])
		tgt = strings.TrimSpace(args[1])
	}
	if src == "" || tgt == "" {
		return "", "", errors.New("both --source and --target users are required")
	}
	return src, tgt, nil
}

func normalizeConflictPolicy(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	v = strings.ReplaceAll(v, "-", "_")
	switch v {
	case hubclient.UserMergeConflictKeepTarget, hubclient.UserMergeConflictRenameSource:
		return v, nil
	default:
		return "", fmt.Errorf("invalid conflict policy %q: must be keep_target or rename_source", raw)
	}
}

func parseConflictOverrides(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || !strings.Contains(k, ":") {
			return nil, fmt.Errorf("invalid --conflict %q: expected category:key=keep_target|rename_source", entry)
		}
		policy, err := normalizeConflictPolicy(v)
		if err != nil {
			return nil, fmt.Errorf("invalid --conflict %q: %w", entry, err)
		}
		if policy == "" {
			return nil, fmt.Errorf("invalid --conflict %q: resolution policy is required", entry)
		}
		out[k] = policy
	}
	return out, nil
}

// resolveAdminUserRef resolves an email address via Users().List(Search) to a
// user ID, or returns a non-email value directly as a user ID.
func resolveAdminUserRef(ctx context.Context, users hubclient.UserService, raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errors.New("user ID or email is required")
	}
	if !strings.Contains(ref, "@") {
		return ref, nil
	}
	resp, err := users.List(ctx, &hubclient.ListUsersOptions{Search: ref})
	if err != nil {
		return "", fmt.Errorf("failed to look up user %q: %w", ref, err)
	}
	var matches []hubclient.User
	for _, u := range resp.Users {
		if strings.EqualFold(u.Email, ref) {
			matches = append(matches, u)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no user found with email %q", ref)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("multiple users match email %q; specify the user ID instead", ref)
	}
	return matches[0].ID, nil
}

func writeMergePreview(out io.Writer, p *hubclient.UserMergePreviewResponse, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(p)
	}
	_, _ = fmt.Fprintf(out, "Merge Preview (dry-run)\n")
	_, _ = fmt.Fprintf(out, "  Source:       %s (%s, role=%s, status=%s)\n", p.Source.Email, p.Source.ID, p.Source.Role, p.Source.Status)
	_, _ = fmt.Fprintf(out, "  Target:       %s (%s, role=%s, status=%s)\n", p.Target.Email, p.Target.ID, p.Target.Role, p.Target.Status)
	_, _ = fmt.Fprintf(out, "  Preview Hash: %s\n", p.PreviewHash)
	if !p.ExpiresAt.IsZero() {
		_, _ = fmt.Fprintf(out, "  Expires At:   %s\n", p.ExpiresAt.UTC().Format(time.RFC3339))
	}

	if len(p.RunningAgentIDs) > 0 {
		_, _ = fmt.Fprintf(out, "\nBLOCKER: Source user owns %d running agent(s): %s\n",
			len(p.RunningAgentIDs), strings.Join(p.RunningAgentIDs, ", "))
		_, _ = fmt.Fprintln(out, "  Stop these agents before committing the merge.")
	}
	if p.AdminPromotionExpected {
		_, _ = fmt.Fprintln(out, "\nWARNING: Committing this merge will promote the target user to Hub admin based on admin_emails policy.")
	}

	counts := nonZeroMergeCounts(p.CountsByCategory)
	if len(counts) > 0 {
		_, _ = fmt.Fprintln(out, "\nAffected Entities:")
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		for _, c := range counts {
			_, _ = fmt.Fprintf(tw, "  %s\t%d\n", c.label, c.count)
		}
		_ = tw.Flush()
	} else {
		_, _ = fmt.Fprintln(out, "\nAffected Entities: none")
	}

	if len(p.KeyConflicts) > 0 {
		_, _ = fmt.Fprintln(out, "\nKey Conflicts:")
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  CATEGORY\tKEY\tDEFAULT RESOLUTION")
		for _, kc := range p.KeyConflicts {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\n", kc.Category, kc.Key, kc.DefaultResolution)
		}
		_ = tw.Flush()
	}

	if len(p.SingleRowConflicts) > 0 {
		_, _ = fmt.Fprintln(out, "\nSingle-Row Conflicts:")
		for _, sc := range p.SingleRowConflicts {
			_, _ = fmt.Fprintf(out, "  - %s: %s\n", sc.Table, sc.Warning)
		}
	}
	return nil
}

type mergeCountRow struct {
	label string
	count int
}

func nonZeroMergeCounts(c hubclient.UserMergeCategoryCounts) []mergeCountRow {
	all := []mergeCountRow{
		{"identities", c.Identities},
		{"credentials_revoked", c.CredentialsRevoked},
		{"group_memberships", c.GroupMemberships},
		{"owned_groups", c.OwnedGroups},
		{"role_bindings", c.RoleBindings},
		{"policy_bindings", c.PolicyBindings},
		{"access_constraints", c.AccessConstraints},
		{"entitlement_bindings", c.EntitlementBindings},
		{"usage_reservations", c.UsageReservations},
		{"visitor_exclusions", c.VisitorExclusions},
		{"agents", c.Agents},
		{"projects", c.Projects},
		{"delegation_edges", c.DelegationEdges},
		{"delegation_grants_revoked", c.DelegationGrantsRevoked},
		{"agent_holds", c.AgentHolds},
		{"automations", c.Automations},
		{"secrets", c.Secrets},
		{"env_vars", c.EnvVars},
		{"templates", c.Templates},
		{"skills", c.Skills},
		{"harness_configs", c.HarnessConfigs},
		{"skill_injections", c.SkillInjections},
		{"conversations", c.Conversations},
		{"messages", c.Messages},
		{"notifications", c.Notifications},
		{"decisions_and_requests", c.DecisionsAndRequests},
		{"single_row_tables", c.SingleRowTables},
		{"voice_records", c.VoiceRecords},
	}
	var out []mergeCountRow
	for _, r := range all {
		if r.count > 0 {
			out = append(out, r)
		}
	}
	return out
}

func writeMergeCommit(out io.Writer, resp *hubclient.UserMergeCommitResponse, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	_, _ = fmt.Fprintf(out, "Merge Committed\n")
	_, _ = fmt.Fprintf(out, "  Merge ID:     %s\n", resp.MergeID)
	_, _ = fmt.Fprintf(out, "  Source User:  %s (tombstoned)\n", resp.SourceUserID)
	_, _ = fmt.Fprintf(out, "  Target User:  %s\n", resp.TargetUserID)
	_, _ = fmt.Fprintf(out, "  Mode:         %s\n", resp.Mode)
	if resp.AdminPromoted {
		_, _ = fmt.Fprintln(out, "  Admin Role:   promoted to Hub admin")
	}
	if !resp.MergedAt.IsZero() {
		_, _ = fmt.Fprintf(out, "  Merged At:    %s\n", resp.MergedAt.UTC().Format(time.RFC3339))
	}
	if resp.Manifest != nil {
		writeManifestMap(out, "Moved", resp.Manifest.Moved)
		writeManifestMap(out, "Deduplicated", resp.Manifest.Deduplicated)
		writeManifestMap(out, "Dropped", resp.Manifest.Dropped)
		writeManifestMap(out, "Revoked", resp.Manifest.Revoked)
	}
	return nil
}

func writeManifestMap(out io.Writer, title string, m map[string]int) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	_, _ = fmt.Fprintf(out, "  %-13s %s\n", title+":", strings.Join(parts, ", "))
}
