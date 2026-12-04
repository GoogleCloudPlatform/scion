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
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/spf13/cobra"
)

var skillsCmd = &cobra.Command{
	Use:   "skills",
	Short: "Manage skill bank skills",
	Long:  `List, create, publish, and resolve skills from the Hub skill bank.`,
}

var skillsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List available skills",
	RunE:  runSkillsList,
}

// skillsListTags returns every --tags value given to skills list, whether
// the flag was repeated (--tags a --tags b) or comma-separated (--tags a,b),
// trimmed and with empty entries dropped. Before ptone/scion#2863 the flag
// was a single-value string, so a repeated --tags silently kept only the
// last value.
func skillsListTags(cmd *cobra.Command) []string {
	raw, _ := cmd.Flags().GetStringSlice("tags")
	var tags []string
	for _, t := range raw {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}

func validateSkillScopeFlag(scope string) error {
	switch scope {
	case "", "global", "project", "user":
		return nil
	case "core":
		return newUsageError(`invalid --scope "core": the "core" skill scope is no longer supported; use "global" instead`)
	default:
		return newUsageError("invalid --scope %q: must be one of global, project, user", scope)
	}
}

func runSkillsList(cmd *cobra.Command, args []string) error {
	scope, _ := cmd.Flags().GetString("scope")
	if err := validateSkillScopeFlag(scope); err != nil {
		return err
	}

	hubCtx, err := requireHubWith(projectPath, globalMode || scope == "global")
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	search, _ := cmd.Flags().GetString("search")

	opts := &hubclient.ListSkillsOptions{
		Scope:  scope,
		Search: search,
		Status: "active",
		Tags:   skillsListTags(cmd),
	}

	// The list endpoint applies the caller's read-scope boundary before
	// paginating (ptone/scion#1901 pagination follow-up), so a single page
	// is no longer guaranteed to contain every skill the caller can see —
	// follow nextCursor until the server reports no more pages.
	var skills []hubclient.Skill
	for {
		resp, err := hubCtx.Client.Skills().List(ctx, opts)
		if err != nil {
			return fmt.Errorf("failed to list skills: %w", err)
		}
		skills = append(skills, resp.Skills...)
		if !resp.Page.HasMore() {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(skills)
	}

	if len(skills) == 0 {
		fmt.Println("No skills found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tSCOPE\tSTATUS\tTAGS\tDESCRIPTION")
	for _, s := range skills {
		desc := s.Description
		if len(desc) > 50 {
			desc = desc[:47] + "..."
		}
		tags := strings.Join(s.Tags, ",")
		if len(tags) > 20 {
			tags = tags[:17] + "..."
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Name, s.Scope, s.Status, tags, desc)
	}
	return w.Flush()
}

var skillsShowCmd = &cobra.Command{
	Use:   "show <name-or-id>",
	Short: "Show skill details",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsShow,
}

func runSkillsShow(cmd *cobra.Command, args []string) error {
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nameOrID := args[0]

	skill, err := hubCtx.Client.Skills().Get(ctx, nameOrID)
	if err != nil {
		// Try search by name
		listResp, listErr := hubCtx.Client.Skills().List(ctx, &hubclient.ListSkillsOptions{
			Name: nameOrID,
		})
		if listErr != nil || len(listResp.Skills) == 0 {
			return fmt.Errorf("skill %q not found: %w", nameOrID, err)
		}
		skill = &listResp.Skills[0]
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(skill)
	}

	fmt.Printf("Skill: %s\n", skill.Name)
	fmt.Printf("ID: %s\n", skill.ID)
	fmt.Printf("Scope: %s\n", skill.Scope)
	if skill.ScopeID != "" {
		fmt.Printf("Scope ID: %s\n", skill.ScopeID)
	}
	if skill.Description != "" {
		fmt.Printf("Description: %s\n", skill.Description)
	}
	if len(skill.Tags) > 0 {
		fmt.Printf("Tags: %s\n", strings.Join(skill.Tags, ", "))
	}
	fmt.Printf("Status: %s\n", skill.Status)
	fmt.Printf("Created: %s\n", clitime.Format(skill.Created, clitime.Full))

	// Show versions
	versions, err := hubCtx.Client.Skills().ListVersions(ctx, skill.ID)
	if err == nil && len(versions.Items) > 0 {
		fmt.Println("\nVersions:")
		for _, v := range versions.Items {
			line := fmt.Sprintf("  %-10s (%s)   downloads: %d", v.Version, v.Status, v.DownloadCount)
			if v.Status == "deprecated" && v.DeprecationMessage != "" {
				line += "  ⚠ " + v.DeprecationMessage
			}
			fmt.Println(line)
		}
	}

	return nil
}

var skillsCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a new skill (scaffolds local directory)",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsCreate,
}

func runSkillsCreate(cmd *cobra.Command, args []string) error {
	name := args[0]
	dir := filepath.Join(".", name)

	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("directory %q already exists", dir)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	skillMD := fmt.Sprintf(`---
name: %s
description: <describe your skill>
---

# %s

[Your skill instructions here]
`, name, skillDisplayName(name))

	skillPath := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte(skillMD), 0o644); err != nil {
		return fmt.Errorf("failed to write SKILL.md: %w", err)
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(map[string]string{
			"name": name,
			"path": dir,
		})
	}

	fmt.Printf("Created skill directory: %s/\n", dir)
	fmt.Printf("  %s/SKILL.md  (edit this file)\n", name)
	return nil
}

// findPublishTargetSkill returns the existing skill that `scion skills
// publish` adds a version to, or nil when none exists. With a scope it asks
// the hub for that scope only, narrowed to scopeID for project scope (the
// project ID) and user scope (the caller's user ID), and also checks each
// returned record, so a publish never lands on a same-named skill in
// another scope, project or user's scope (Q6.3, ptone/scion#1713). An empty
// scope keeps the name-only lookup.
func findPublishTargetSkill(ctx context.Context, skillSvc hubclient.SkillService, name, scope, scopeID string) (*hubclient.Skill, error) {
	opts := &hubclient.ListSkillsOptions{Name: name, Scope: scope}
	narrowed := scope == "project" || scope == "user"
	if narrowed {
		opts.ScopeID = scopeID
	}
	listResp, err := skillSvc.List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for i := range listResp.Skills {
		sk := &listResp.Skills[i]
		if scope != "" && sk.Scope != scope {
			continue
		}
		if narrowed && sk.ScopeID != scopeID {
			continue
		}
		return sk, nil
	}
	return nil, nil
}

var skillsPublishCmd = &cobra.Command{
	Use:   "publish <path>",
	Short: "Publish a skill directory to the Hub",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsPublish,
}

// defaultPublishScope resolves an omitted --scope flag for `scion skills publish`.
// In agent mode an omitted scope targets the agent's own project rather than
// global (ptone/scion#8734); explicit scopes pass through unchanged so the Hub
// remains the enforcement boundary.
func defaultPublishScope(scope string, mode CLIMode) string {
	if scope == "" && mode == ModeAgent {
		return "project"
	}
	return scope
}

func runSkillsPublish(cmd *cobra.Command, args []string) error {
	skillDir := args[0]
	version, _ := cmd.Flags().GetString("version")
	scope, _ := cmd.Flags().GetString("scope")
	skillID, _ := cmd.Flags().GetString("skill-id")

	if version == "" {
		return newUsageError("--version is required")
	}
	if err := validateSkillScopeFlag(scope); err != nil {
		return err
	}
	scope = defaultPublishScope(scope, resolveMode())

	// Collect files
	rootDir, files, err := collectPublishFiles(skillDir, os.Stderr)
	if err != nil {
		return err
	}
	// Uploads read through this root; see transfer.ReadCollectedFile.
	skillRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("failed to open skill directory %s: %w", skillDir, err)
	}
	defer func() { _ = skillRoot.Close() }()

	// Validate limits
	if len(files) > 50 {
		return fmt.Errorf("too many files (%d, max 50)", len(files))
	}
	var totalSize int64
	for _, f := range files {
		if f.size > 10*1024*1024 {
			return fmt.Errorf("file %q exceeds 10MB limit (%d bytes)", f.path, f.size)
		}
		totalSize += f.size
	}
	if totalSize > 50*1024*1024 {
		return fmt.Errorf("total size exceeds 50MB limit (%d bytes)", totalSize)
	}

	// A global-scope publish reads no project, so it neither links nor
	// looks up one: a hub token holding only skill selectors (no
	// project:read) can publish global skills (ptone/scion#1713,
	// ptone/scion#8001).
	hubCtx, err := requireHubWith(projectPath, scope == "global" || (globalMode && scope == ""))
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	skillSvc := hubCtx.Client.Skills()

	// Create skill if no ID provided — try to find by name first
	if skillID == "" {
		// Extract name from SKILL.md frontmatter or directory name
		name := filepath.Base(filepath.Clean(skillDir))

		var projectID string
		if scope == "project" {
			projectID, err = GetProjectID(hubCtx)
			if err != nil {
				return err
			}
			if projectID == "" {
				return fmt.Errorf("cannot publish project-scoped skill %q: could not determine the project ID (run 'scion hub link' to link this project with the Hub)", name)
			}
		}

		// A user-scope skill lives in the caller's own user scope (the hub
		// sets its scope ID to the caller), so the lookup is narrowed to the
		// caller: an unrestricted caller, who can list every user's skills,
		// never reuses another user's same-named skill.
		lookupScopeID := projectID
		if scope == "user" {
			me, err := hubCtx.Client.Auth().Me(ctx)
			if err != nil {
				return fmt.Errorf("cannot publish user-scoped skill %q: failed to identify the caller: %w", name, err)
			}
			if me.ID == "" {
				return fmt.Errorf("cannot publish user-scoped skill %q: the Hub did not return the caller's user ID", name)
			}
			lookupScopeID = me.ID
		}

		existing, err := findPublishTargetSkill(ctx, skillSvc, name, scope, lookupScopeID)
		if err != nil && scope != "" {
			// With a target scope a failed lookup is not "no such skill":
			// creating one could duplicate an existing skill in that scope.
			return fmt.Errorf("failed to look up skill %q in %s scope: %w", name, scope, err)
		}
		if err == nil && existing != nil {
			skillID = existing.ID
		} else {
			if scope == "" {
				scope = "global"
			}
			createResp, err := skillSvc.Create(ctx, &hubclient.CreateSkillRequest{
				Name:    name,
				Scope:   scope,
				ScopeID: projectID,
			})
			if err != nil {
				return wrapHubError(fmt.Errorf("failed to create skill: %w", err))
			}
			skillID = createResp.Skill.ID
			fmt.Printf("Created skill %q (ID: %s)\n", name, skillID)
		}
	}

	// Publish version
	fileReqs := make([]hubclient.FileUploadRequest, len(files))
	for i, f := range files {
		fileReqs[i] = hubclient.FileUploadRequest{Path: f.path, Size: f.size}
	}

	pubResp, err := skillSvc.PublishVersion(ctx, skillID, &hubclient.PublishVersionRequest{
		Version: version,
		Files:   fileReqs,
	})
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to create version: %w", err))
	}

	// Upload files
	if err := uploadSkillFiles(ctx, skillSvc, skillRoot, files, pubResp.UploadURLs, os.Stdout); err != nil {
		return wrapHubError(err)
	}

	// Build manifest with the hashes recorded at collection
	manifest, err := buildSkillManifest(files)
	if err != nil {
		return err
	}

	// Finalize
	sv, err := skillSvc.FinalizeVersion(ctx, skillID, &hubclient.FinalizeSkillVersionRequest{
		Version:  version,
		Manifest: manifest,
	})
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to finalize version: %w", err))
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(sv)
	}

	fmt.Printf("Published %s v%s (hash: %s)\n", filepath.Base(filepath.Clean(skillDir)), sv.Version, sv.ContentHash)
	return nil
}

// uploadSkillFiles uploads the collected skill files that have an upload
// URL, printing "  Uploaded <path>" to out for each. Each file is read
// through root (links that leave the skill directory are refused) and
// verified against the collected size and hash, so the uploaded bytes are
// the ones in the manifest. A mismatch fails before any byte of that file
// is sent, and stops the upload.
func uploadSkillFiles(ctx context.Context, up signedURLUploader, root *os.Root, files []publishFile, urls []hubclient.UploadURLInfo, out io.Writer) error {
	byPath := make(map[string]transfer.FileInfo, len(files))
	for _, f := range files {
		byPath[f.path] = f.collected()
	}
	return uploadCollectedFiles(ctx, up, root, byPath, urls, nil, func(path string) {
		_, _ = fmt.Fprintf(out, "  Uploaded %s\n", path)
	})
}

type publishFile struct {
	path string
	size int64
	// hash is the sha256 content hash recorded at collection ("sha256:<hex>").
	hash string
	// mode is the normalised mode recorded in the manifest: "0755" for an
	// executable file, otherwise "0644" (ptone/scion#5657).
	mode string
}

// collected returns f as the transfer.FileInfo it was collected from, for
// transfer.ReadCollectedFile.
func (f publishFile) collected() transfer.FileInfo {
	return transfer.FileInfo{Path: f.path, Size: f.size, Hash: f.hash}
}

// skillPublishExcludes are skipped in addition to
// transfer.DefaultExcludePatterns.
var skillPublishExcludes = []string{"__pycache__", ".gitignore"}

// collectPublishFiles returns the files `scion skills publish` uploads from
// skillDir. It applies the same rules as template and harness-config uploads
// (transfer.ManifestBuilder): only regular files inside the skill directory
// are published, and VCS and editor clutter is excluded. Other entries, such
// as symlinks, are skipped with a warning written to warn (if non-nil).
//
// SKILL.md must be a regular file. The skillDir argument itself may be a
// symlink to a directory; it is resolved once before walking, and the
// resolved directory is returned with the files.
func collectPublishFiles(skillDir string, warn io.Writer) (string, []publishFile, error) {
	root, err := filepath.EvalSymlinks(skillDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("SKILL.md not found in %s", skillDir)
		}
		return "", nil, fmt.Errorf("failed to resolve skill directory %s: %w", skillDir, err)
	}

	info, err := os.Lstat(filepath.Join(root, "SKILL.md"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("SKILL.md not found in %s", skillDir)
		}
		return "", nil, fmt.Errorf("failed to read SKILL.md in %s: %w", skillDir, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("SKILL.md in %s must be a regular file", skillDir)
	}

	builder := transfer.NewManifestBuilder(root).WithExcludePatterns(skillPublishExcludes)
	builder.OnSkip = func(relPath string) {
		if warn != nil {
			_, _ = fmt.Fprintf(warn, "Warning: skipped non-regular file %q\n", relPath)
		}
	}
	collected, err := builder.CollectFiles()
	if err != nil {
		return "", nil, fmt.Errorf("failed to collect files: %w", err)
	}

	files := make([]publishFile, len(collected))
	for i, f := range collected {
		files[i] = publishFile{
			path: f.Path,
			size: f.Size,
			hash: f.Hash,
			mode: publishFileMode(transfer.NormalizeMode(f.Mode)),
		}
	}
	return root, files, nil
}

// publishFileMode is the manifest mode for a local file with mode m. Only
// the executable bit is carried. On Windows, whose file modes carry no
// executable bit, every file is "0644".
func publishFileMode(m os.FileMode) string {
	if !localModesCarryExecBit() {
		return transfer.FormatMode(transfer.ModeRegular)
	}
	return transfer.NormalizedModeString(transfer.FormatMode(m))
}

// buildSkillManifest returns the finalize manifest for files: each file's
// path, size, sha256 hash (as recorded at collection, which is also what
// the upload verifies) and mode. The Hub serves the mode back with the
// download URLs, so the broker installs an executable skill script
// executable (ptone/scion#5657).
func buildSkillManifest(files []publishFile) (*hubclient.SkillManifest, error) {
	manifest := &hubclient.SkillManifest{
		Files: make([]hubclient.TemplateFile, len(files)),
	}
	for i, f := range files {
		if f.hash == "" {
			return nil, fmt.Errorf("no content hash recorded for %s", f.path)
		}
		manifest.Files[i] = hubclient.TemplateFile{
			Path: f.path,
			Size: f.size,
			Hash: f.hash,
			Mode: f.mode,
		}
	}
	return manifest, nil
}

func skillDisplayName(slug string) string {
	words := strings.Split(strings.ReplaceAll(slug, "-", " "), " ")
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

var skillsDeleteCmd = &cobra.Command{
	Use:     "delete <name-or-id>",
	Aliases: []string{"rm"},
	Short:   "Delete a skill (soft delete)",
	Args:    cobra.ExactArgs(1),
	RunE:    runSkillsDelete,
}

func runSkillsDelete(cmd *cobra.Command, args []string) error {
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nameOrID := args[0]

	// Try direct delete by ID first
	err = hubCtx.Client.Skills().Delete(ctx, nameOrID)
	if err != nil {
		// Try finding by name
		listResp, listErr := hubCtx.Client.Skills().List(ctx, &hubclient.ListSkillsOptions{
			Name: nameOrID,
		})
		if listErr != nil || len(listResp.Skills) == 0 {
			return fmt.Errorf("skill %q not found: %w", nameOrID, err)
		}
		err = hubCtx.Client.Skills().Delete(ctx, listResp.Skills[0].ID)
		if err != nil {
			return fmt.Errorf("failed to delete skill: %w", err)
		}
		nameOrID = listResp.Skills[0].Name
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"deleted": nameOrID})
	}

	fmt.Printf("Deleted skill %q\n", nameOrID)
	return nil
}

var skillsDeprecateCmd = &cobra.Command{
	Use:   "deprecate <name-or-id>",
	Short: "Deprecate a skill version",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsDeprecate,
}

func runSkillsDeprecate(cmd *cobra.Command, args []string) error {
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nameOrID := args[0]
	version, _ := cmd.Flags().GetString("version")
	message, _ := cmd.Flags().GetString("message")
	replacement, _ := cmd.Flags().GetString("replacement")

	if version == "" {
		return newUsageError("--version is required")
	}
	if message == "" {
		return newUsageError("--message is required")
	}

	skillSvc := hubCtx.Client.Skills()

	// Find skill
	skill, err := skillSvc.Get(ctx, nameOrID)
	if err != nil {
		listResp, listErr := skillSvc.List(ctx, &hubclient.ListSkillsOptions{Name: nameOrID})
		if listErr != nil || len(listResp.Skills) == 0 {
			return fmt.Errorf("skill %q not found: %w", nameOrID, err)
		}
		skill = &listResp.Skills[0]
	}

	// Find the specific version
	versions, err := skillSvc.ListVersions(ctx, skill.ID)
	if err != nil {
		return fmt.Errorf("failed to list versions: %w", err)
	}

	var versionID string
	for _, v := range versions.Items {
		if v.Version == version {
			versionID = v.ID
			break
		}
	}
	if versionID == "" {
		return fmt.Errorf("version %q not found for skill %q", version, skill.Name)
	}

	sv, err := skillSvc.DeprecateVersion(ctx, skill.ID, versionID, &hubclient.DeprecateVersionRequest{
		Message:        message,
		ReplacementURI: replacement,
	})
	if err != nil {
		return fmt.Errorf("failed to deprecate version: %w", err)
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(sv)
	}

	fmt.Printf("Version %s of %q marked as deprecated.\n", sv.Version, skill.Name)
	if replacement != "" {
		fmt.Printf("Replacement: %s\n", replacement)
	}
	return nil
}

var skillsVersionsCmd = &cobra.Command{
	Use:   "versions <name-or-id>",
	Short: "List versions of a skill",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsVersions,
}

func runSkillsVersions(cmd *cobra.Command, args []string) error {
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nameOrID := args[0]

	// Try direct ID first
	skill, err := hubCtx.Client.Skills().Get(ctx, nameOrID)
	if err != nil {
		listResp, listErr := hubCtx.Client.Skills().List(ctx, &hubclient.ListSkillsOptions{
			Name: nameOrID,
		})
		if listErr != nil || len(listResp.Skills) == 0 {
			return fmt.Errorf("skill %q not found: %w", nameOrID, err)
		}
		skill = &listResp.Skills[0]
	}

	versions, err := hubCtx.Client.Skills().ListVersions(ctx, skill.ID)
	if err != nil {
		return fmt.Errorf("failed to list versions: %w", err)
	}

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(versions.Items)
	}

	if len(versions.Items) == 0 {
		fmt.Println("No versions found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "VERSION\tSTATUS\tCREATED\tCONTENT HASH")
	for _, v := range versions.Items {
		hash := v.ContentHash
		if len(hash) > 20 {
			hash = hash[:20] + "..."
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", v.Version, v.Status, clitime.Format(v.Created, clitime.Date), hash)
	}
	return w.Flush()
}

var skillsResolveCmd = &cobra.Command{
	Use:   "resolve <uri>",
	Short: "Resolve a skill URI to a specific version",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillsResolve,
}

func runSkillsResolve(cmd *cobra.Command, args []string) error {
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return fmt.Errorf("hub connection required: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	uri := args[0]

	resp, err := hubCtx.Client.Skills().Resolve(ctx, &hubclient.ResolveSkillsRequest{
		Skills: []hubclient.ResolveSkillRef{{URI: uri}},
	})
	if err != nil {
		return fmt.Errorf("failed to resolve skill: %w", err)
	}

	if len(resp.Errors) > 0 {
		return fmt.Errorf("resolution error: %s", resp.Errors[0].Message)
	}

	if len(resp.Resolved) == 0 {
		return fmt.Errorf("no resolution result for %q", uri)
	}

	result := resp.Resolved[0]

	if isJSONOutput() {
		return json.NewEncoder(os.Stdout).Encode(result)
	}

	fmt.Printf("URI: %s\n", result.URI)
	fmt.Printf("Name: %s\n", result.Name)
	fmt.Printf("Resolved Version: %s\n", result.ResolvedVersion)
	fmt.Printf("Content Hash: %s\n", result.ContentHash)
	if result.ContentHashV2 != "" {
		fmt.Printf("Content Hash v2: %s\n", result.ContentHashV2)
	}
	if len(result.Files) > 0 {
		fmt.Println("Files:")
		for _, f := range result.Files {
			fmt.Printf("  %s (%d bytes)\n", f.Path, f.Size)
		}
	}

	return nil
}

func init() {
	rootCmd.AddCommand(skillsCmd)
	skillsCmd.AddCommand(skillsListCmd)
	skillsCmd.AddCommand(skillsShowCmd)
	skillsCmd.AddCommand(skillsCreateCmd)
	skillsCmd.AddCommand(skillsPublishCmd)
	skillsCmd.AddCommand(skillsDeleteCmd)
	skillsCmd.AddCommand(skillsDeprecateCmd)
	skillsCmd.AddCommand(skillsVersionsCmd)
	skillsCmd.AddCommand(skillsResolveCmd)

	// Flags for list command
	skillsListCmd.Flags().String("scope", "", "Filter by scope (global, project, user)")
	skillsListCmd.Flags().String("search", "", "Search skills by name, description, or tags")
	skillsListCmd.Flags().StringSlice("tags", nil, "Filter by tags (repeatable or comma-separated, AND semantics; each value is parsed as CSV, so a tag containing a double quote must be CSV-quoted)")

	// Flags for deprecate command
	skillsDeprecateCmd.Flags().String("version", "", "Version to deprecate (required)")
	skillsDeprecateCmd.Flags().String("message", "", "Deprecation message (required)")
	skillsDeprecateCmd.Flags().String("replacement", "", "Replacement skill URI")

	// Flags for publish command
	skillsPublishCmd.Flags().String("version", "", "Semver version to publish (required)")
	skillsPublishCmd.Flags().String("scope", "", "Scope to publish into (global, project, user). When set, only a same-named skill in that scope (this project for project, your own for user) gets the version; when unset, any same-named skill does. A new skill is created in this scope, default global (project in agent mode)")
	skillsPublishCmd.Flags().String("skill-id", "", "Existing skill ID to publish a version for")

	// Also add a 'skill' alias (singular) for convenience
	skillCmd := &cobra.Command{
		Use:   "skill",
		Short: "Manage skill bank skills (alias for 'skills')",
		Long:  `List, create, publish, and resolve skills from the Hub skill bank.`,
	}
	rootCmd.AddCommand(skillCmd)
	skillCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List available skills",
		RunE:  runSkillsList,
	})
}
