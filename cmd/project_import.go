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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	importProjectName          string
	importProjectSlug          string
	importProjectAsTemplate    bool
	importProjectGitRemote     string
	importProjectWorkspaceMode string
	importProjectInclude       []string
	importProjectExclude       []string
	importProjectOnConflict    string
	importProjectDryRun        bool
	importProjectYes           bool
	importProjectBindApp       bool
)

var projectImportCmd = &cobra.Command{
	Use:   "import <file|url>",
	Short: "Import a project template bundle (.scion-project.tgz or remote URL) into a new project",
	Long: `Import a portable project template bundle from a local .scion-project.tgz
file or a remote URL (for example a GitHub or GitLab bundle directory or an
allowlisted archive URL) as a new project (or Hub project template with
--as-template) on the Hub.

Always performs a dry run first to display the import plan (resolved name,
slug, source commit for remote SCM URLs, items, conflicts, executable/
instruction content, setup checklist, and warnings). Pass --dry-run to inspect
without creating a project, or --yes to confirm non-interactively.

For remote SCM URLs, both the content digest (expectedDigest) and resolved
commit SHA (expectedSourceCommit) from the dry run are pinned on the real
import request so the source cannot change between preview and apply.

When bundled templates or harness configs shadow global ones on a hosted Hub,
use --on-conflict=skip or --on-conflict=rename (appends -2, -3, ...) to resolve
conflicts automatically; the default (--on-conflict=fail) stops on conflicts.

Requires Hub connectivity and project.create permission (and hub project.clone
permission when using --as-template).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		source := args[0]

		resolvedPath, _, err := config.ResolveProjectPath(projectPath)
		if err != nil {
			return fmt.Errorf("failed to resolve project path: %w", err)
		}

		settings, err := config.LoadSettings(resolvedPath)
		if err != nil {
			return fmt.Errorf("failed to load settings: %w", err)
		}

		client, _, err := getHubClientUAT(settings)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
		defer cancel()

		isTTY := term.IsTerminal(int(os.Stdin.Fd()))
		return runProjectImport(ctx, client.Projects(), source, projectImportOptions{
			Name:          importProjectName,
			Slug:          importProjectSlug,
			AsTemplate:    importProjectAsTemplate,
			GitRemote:     importProjectGitRemote,
			WorkspaceMode: importProjectWorkspaceMode,
			Include:       importProjectInclude,
			Exclude:       importProjectExclude,
			OnConflict:    importProjectOnConflict,
			DryRun:        importProjectDryRun,
			Yes:           importProjectYes,
			BindApp:       importProjectBindApp,
			JSONOut:       isJSONOutput(),
			IsTTY:         isTTY,
			In:            cmd.InOrStdin(),
			Out:           cmd.OutOrStdout(),
		})
	},
}

type projectImportOptions struct {
	Name          string
	Slug          string
	AsTemplate    bool
	GitRemote     string
	WorkspaceMode string
	Include       []string
	Exclude       []string
	OnConflict    string
	DryRun        bool
	Yes           bool
	BindApp       bool
	JSONOut       bool
	IsTTY         bool
	In            io.Reader
	Out           io.Writer
}

const maxConflictRenameAttempts = 20

func normalizeOnConflict(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "fail":
		return "fail", nil
	case "skip", "rename":
		return v, nil
	default:
		return "", newUsageError("invalid --on-conflict value %q: must be fail, skip, or rename", raw)
	}
}

func renameConflictSlug(base string, seq int) string {
	suffix := "-" + strconv.Itoa(seq)
	const maxLen = 63
	if len(base)+len(suffix) > maxLen {
		cut := maxLen - len(suffix)
		if cut < 1 {
			cut = 1
		}
		base = strings.TrimRight(base[:cut], "-")
		if base == "" {
			base = "item"
		}
	}
	return base + suffix
}

func runProjectImport(ctx context.Context, projects hubclient.ProjectService, source string, opts projectImportOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	onConflict, err := normalizeOnConflict(opts.OnConflict)
	if err != nil {
		return err
	}

	isRemote := config.IsRemoteURI(source)
	isLocalAppDir := false
	localAppAbs := ""
	var data []byte
	if !isRemote {
		info, statErr := os.Stat(source)
		if statErr != nil {
			return fmt.Errorf("read bundle %s: %w", safeLine(source), statErr)
		}
		if info.IsDir() {
			if !opts.BindApp {
				return fmt.Errorf("source %s is a directory; pass --bind-app to bind a local Scion Application (workstation only)", safeLine(source))
			}
			absDir, absErr := filepath.Abs(source)
			if absErr != nil {
				return fmt.Errorf("resolve local application path %s: %w", safeLine(source), absErr)
			}
			isLocalAppDir = true
			localAppAbs = absDir
		} else {
			data, err = os.ReadFile(source)
			if err != nil {
				return fmt.Errorf("read bundle file %s: %w", safeLine(source), err)
			}
		}
	}

	req := hubclient.ImportProjectBundleRequest{
		Name:          opts.Name,
		Slug:          opts.Slug,
		AsTemplate:    opts.AsTemplate,
		GitRemote:     opts.GitRemote,
		WorkspaceMode: opts.WorkspaceMode,
		Selection:     buildBundleSelection(opts.Include, opts.Exclude),
	}
	if isRemote {
		req.SourceURL = source
		if opts.BindApp {
			req.Application = &hubclient.ImportProjectAppOptions{Bind: true}
		}
	} else if isLocalAppDir {
		req.SourceURL = localAppAbs
		req.Application = &hubclient.ImportProjectAppOptions{
			Bind:       true,
			SourceKind: "local",
		}
	} else if opts.BindApp {
		req.Application = &hubclient.ImportProjectAppOptions{Bind: true}
	}

	bundleReader := func() io.Reader {
		if isRemote || isLocalAppDir {
			return nil
		}
		return bytes.NewReader(data)
	}

	plan, err := projects.ImportDryRun(ctx, req, bundleReader())
	if err != nil {
		return fmt.Errorf("import dry-run failed: %w", err)
	}

	if len(plan.Conflicts) > 0 && (onConflict == "skip" || onConflict == "rename") {
		resolutions := make(map[string]string, len(plan.Conflicts))
		baseSlugs := make(map[string]string, len(plan.Conflicts))
		suffixes := make(map[string]int, len(plan.Conflicts))

		maxAttempts := 2
		if onConflict == "rename" {
			maxAttempts = maxConflictRenameAttempts
		}

		for attempt := 0; attempt < maxAttempts; attempt++ {
			changed := false
			for _, c := range plan.Conflicts {
				if onConflict == "skip" {
					if resolutions[c.ItemID] != "skip" {
						resolutions[c.ItemID] = "skip"
						changed = true
					}
					continue
				}
				base, ok := baseSlugs[c.ItemID]
				if !ok {
					base = c.Slug
					baseSlugs[c.ItemID] = base
					suffixes[c.ItemID] = 2
				} else {
					suffixes[c.ItemID]++
				}
				resolutions[c.ItemID] = "rename:" + renameConflictSlug(base, suffixes[c.ItemID])
				changed = true
			}
			// If a renamed slug collided with another item already in the bundle,
			// advance its suffix (-3, -4, ...) and retry dry-run.
			if onConflict == "rename" {
				for _, v := range plan.Violations {
					base, renamed := baseSlugs[v.ItemID]
					if !renamed || !strings.Contains(v.Message, "collides with another") {
						continue
					}
					suffixes[v.ItemID]++
					resolutions[v.ItemID] = "rename:" + renameConflictSlug(base, suffixes[v.ItemID])
					changed = true
				}
			}
			if !changed {
				break
			}
			req.Resolutions = resolutions
			plan, err = projects.ImportDryRun(ctx, req, bundleReader())
			if err != nil {
				return fmt.Errorf("import dry-run with conflict resolution failed: %w", err)
			}
		}
	}

	if opts.DryRun {
		if opts.JSONOut {
			return writeJSONTo(out, plan)
		}
		printImportPlan(out, plan)
		return nil
	}

	if !opts.JSONOut {
		printImportPlan(out, plan)
	}

	if len(plan.Conflicts) > 0 {
		return fmt.Errorf("import blocked by %d naming conflict(s) (re-run with --on-conflict=skip or --on-conflict=rename)", len(plan.Conflicts))
	}
	if len(plan.Violations) > 0 {
		return fmt.Errorf("import blocked by %d validation violation(s)", len(plan.Violations))
	}

	if !opts.Yes {
		if opts.JSONOut {
			if len(plan.Acknowledgements) > 0 {
				return errors.New("refusing import with executable/instruction content in --json mode without --yes")
			}
			return errors.New("refusing import in --json mode without --yes")
		}
		if !opts.IsTTY {
			return errors.New("refusing non-interactive import without --yes")
		}
		safeName, _ := sanitizeTerminalText(plan.Name, false)
		safeSlug, _ := sanitizeTerminalText(plan.Slug, false)
		if len(plan.Acknowledgements) > 0 {
			_, _ = fmt.Fprintf(out, "Acknowledge the executable/instruction content above and import bundle %s as project %q (slug: %s)? [y/N]: ",
				projectbundle.ShortDigest(plan.Digest), safeName, safeSlug)
		} else {
			_, _ = fmt.Fprintf(out, "Import bundle %s as project %q (slug: %s)? [y/N]: ",
				projectbundle.ShortDigest(plan.Digest), safeName, safeSlug)
		}
		reader := bufio.NewReader(opts.In)
		answer, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read confirmation: %w", readErr)
		}
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			return errors.New("import cancelled")
		}
	}

	req.ExpectedDigest = plan.Digest
	if plan.SourceCommit != "" {
		req.ExpectedSourceCommit = plan.SourceCommit
	}
	if len(plan.Acknowledgements) > 0 {
		req.AcknowledgeExecutableContent = true
	}
	resp, err := projects.Import(ctx, req, bundleReader())
	if err != nil {
		return fmt.Errorf("failed to import project: %w", err)
	}

	if opts.JSONOut {
		return writeJSONTo(out, resp)
	}

	safeProjName, _ := sanitizeTerminalText(resp.Project.Name, false)
	safeProjSlug, _ := sanitizeTerminalText(resp.Project.Slug, false)
	_, _ = fmt.Fprintf(out, "Imported project %q (slug: %s, id: %s, digest: %s)\n",
		safeProjName, safeProjSlug, resp.Project.ID, projectbundle.ShortDigest(resp.Digest))
	if resp.SourceCommit != "" {
		_, _ = fmt.Fprintf(out, "Source commit: %s\n", safeLine(resp.SourceCommit))
	}
	printImportChecklist(out, resp.Checklist)
	for _, w := range resp.Warnings {
		safeW, _ := sanitizeTerminalText(w, false)
		_, _ = fmt.Fprintf(out, "Warning: %s\n", safeW)
	}
	return nil
}

// sanitizeTerminalText renders C0, DEL, and C1 terminal control characters
// (including \r, ESC 0x1b for CSI/OSC sequences, and C1 0x80..0x9f such as
// 0x9b) as visible escape sequences so untrusted bundle text cannot overwrite
// or conceal lines on a TTY. Tabs (\t) are always preserved; newlines (\n) are
// preserved only when allowNewline is true (e.g. multi-line hook scripts).
func sanitizeTerminalText(s string, allowNewline bool) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	hadControl := false
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteRune(r)
		case r == '\n':
			if allowNewline {
				b.WriteRune(r)
			} else {
				b.WriteString(`\n`)
				hadControl = true
			}
		case r == '\r':
			b.WriteString(`\r`)
			hadControl = true
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			_, _ = fmt.Fprintf(&b, `\x%02x`, r)
			hadControl = true
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), hadControl
}

func safeLine(s string) string {
	out, _ := sanitizeTerminalText(s, false)
	return out
}

func printImportPlan(out io.Writer, plan *hubclient.ImportProjectBundlePlan) {
	bundleLabel := safeLine(plan.Manifest.Name)
	if plan.Manifest.Version != "" {
		bundleLabel += " v" + safeLine(plan.Manifest.Version)
	}
	_, _ = fmt.Fprintf(out, "Bundle: %s (%s)\n", bundleLabel, projectbundle.ShortDigest(plan.Digest))
	if plan.SourceCommit != "" {
		_, _ = fmt.Fprintf(out, "Source commit: %s\n", safeLine(plan.SourceCommit))
	}
	if plan.Manifest.Description != "" {
		_, _ = fmt.Fprintf(out, "Description: %s\n", safeLine(plan.Manifest.Description))
	}
	_, _ = fmt.Fprintf(out, "Target project: %s (slug: %s)\n", safeLine(plan.Name), safeLine(plan.Slug))
	if plan.Project != nil && plan.Project.Workspace != nil && plan.Project.Workspace.Mode != "" {
		wsLine := safeLine(plan.Project.Workspace.Mode)
		if plan.Project.Workspace.GitRemote != "" {
			wsLine += " (" + safeLine(plan.Project.Workspace.GitRemote) + ")"
		}
		_, _ = fmt.Fprintf(out, "Workspace: %s\n", wsLine)
	}
	_, _ = fmt.Fprintf(out, "Items (%d):\n", len(plan.Items))
	for _, item := range plan.Items {
		switch {
		case item.FileCount > 0:
			_, _ = fmt.Fprintf(out, "  - %s (%d files)\n", safeLine(item.ID), item.FileCount)
		case item.Mode != "" && item.Mode != "full":
			_, _ = fmt.Fprintf(out, "  - %s (%s)\n", safeLine(item.ID), safeLine(item.Mode))
		default:
			_, _ = fmt.Fprintf(out, "  - %s\n", safeLine(item.ID))
		}
	}
	for _, c := range plan.Conflicts {
		_, _ = fmt.Fprintf(out, "Conflict [%s]: %s\n", safeLine(c.ItemID), safeLine(c.Reason))
	}
	for _, v := range plan.Violations {
		_, _ = fmt.Fprintf(out, "Violation [%s]: %s (%s)\n", safeLine(v.ItemID), safeLine(v.Message), safeLine(v.Code))
	}
	if len(plan.Acknowledgements) > 0 {
		_, _ = fmt.Fprintf(out, "Executable/instruction content requiring acknowledgement (%d):\n", len(plan.Acknowledgements))
		for _, ack := range plan.Acknowledgements {
			_, _ = fmt.Fprintf(out, "  - [%s] %s\n", safeLine(ack.Kind), safeLine(ack.Title))
			if ack.Description != "" {
				_, _ = fmt.Fprintf(out, "    %s\n", safeLine(ack.Description))
			}
			if len(ack.Files) > 0 {
				safeFiles := make([]string, len(ack.Files))
				for i, f := range ack.Files {
					safeFiles[i] = safeLine(f)
				}
				_, _ = fmt.Fprintf(out, "    Files: %s\n", strings.Join(safeFiles, ", "))
			}
			if ack.SHA256 != "" {
				_, _ = fmt.Fprintf(out, "    SHA256: %s\n", safeLine(ack.SHA256))
			}
			if ack.Script != "" {
				cleanScript, hadCtrl := sanitizeTerminalText(strings.TrimRight(ack.Script, "\n"), true)
				_, _ = fmt.Fprintf(out, "    --- script ---\n%s\n    --- end script ---\n", cleanScript)
				if hadCtrl {
					_, _ = fmt.Fprintln(out, "    Warning: hook script contains terminal control characters (escaped above for safe display)")
				}
			}
		}
	}
	printImportChecklist(out, plan.Checklist)
	for _, w := range plan.Warnings {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", safeLine(w))
	}
}

func printImportChecklist(out io.Writer, checklist []hubclient.ImportProjectBundleChecklistItem) {
	if len(checklist) == 0 {
		return
	}
	_, _ = fmt.Fprintf(out, "Setup checklist (%d):\n", len(checklist))
	for _, item := range checklist {
		detail := safeLine(item.Key)
		if item.SecretType != "" {
			detail += " (" + safeLine(item.SecretType)
			if item.Target != "" {
				detail += ", target: " + safeLine(item.Target)
			}
			detail += ")"
		}
		if item.Description != "" {
			detail += " — " + safeLine(item.Description)
		}
		_, _ = fmt.Fprintf(out, "  - [%s] %s\n", safeLine(item.Kind), detail)
	}
}

func init() {
	projectImportCmd.Flags().StringVar(&importProjectName, "name", "", "Name for the imported project (default: from bundle manifest)")
	projectImportCmd.Flags().StringVar(&importProjectSlug, "slug", "", "Explicit slug for the imported project (default: auto-generated)")
	projectImportCmd.Flags().BoolVar(&importProjectAsTemplate, "as-template", false, "Import as a Hub project template (requires hub project.clone permission)")
	projectImportCmd.Flags().StringVar(&importProjectGitRemote, "git-remote", "", "Override the bundle's workspace git remote URL")
	projectImportCmd.Flags().StringVar(&importProjectWorkspaceMode, "workspace-mode", "", "Override the bundle's workspace mode (e.g., git, worktree-per-agent, shared, empty-per-agent)")
	projectImportCmd.Flags().StringSliceVar(&importProjectInclude, "include", nil, "Import only the specified item ID(s) (repeatable)")
	projectImportCmd.Flags().StringSliceVar(&importProjectExclude, "exclude", nil, "Exclude the specified item ID(s) from import (repeatable)")
	projectImportCmd.Flags().StringVar(&importProjectOnConflict, "on-conflict", "fail", "How to handle global-name conflicts: fail, skip, or rename")
	projectImportCmd.Flags().BoolVar(&importProjectDryRun, "dry-run", false, "Preview the import plan without creating a project")
	projectImportCmd.Flags().BoolVarP(&importProjectYes, "yes", "y", false, "Confirm import without interactive prompt")
	projectImportCmd.Flags().BoolVar(&importProjectBindApp, "bind-app", false, "Bind the imported Scion Application to the new project (supports local directories on workstation Hubs)")
	projectCmd.AddCommand(projectImportCmd)
}
