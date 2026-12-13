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
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
)

var (
	exportProjectOutput       string
	exportProjectList         bool
	exportProjectInclude      []string
	exportProjectExclude      []string
	exportProjectName         string
	exportProjectVersion      string
	exportProjectDescription  string
	exportProjectManifestOnly bool
	exportProjectAppMode      string
)

var projectExportCmd = &cobra.Command{
	Use:   "export <project>",
	Short: "Export a project as a portable template bundle (.scion-project.tgz)",
	Long: `Export a project as a portable, versioned project template bundle
(.scion-project.tgz) that can be imported on any Scion Hub.

The <project> argument identifies the project to export (name, slug, or UUID).
If -o / --output is omitted, the bundle is written to
./<name>-<version>.scion-project.tgz (or ./<name>.scion-project.tgz when no
version is set) with owner-only permissions (0600).

Use --list to inspect all exportable, declaration-only, and excluded items
without downloading the archive. Use --include and --exclude (repeatable) to
select specific items by ID (e.g., template/coder, env/LOG_LEVEL). Use
--manifest-only to export the scion-project.yaml manifest without archiving
files.

Requires Hub connectivity and project owner/admin access.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		sourceRef := args[0]

		resolvedPath, _, err := config.ResolveProjectPath(projectPath)
		if err != nil {
			return fmt.Errorf("failed to resolve project path: %w", err)
		}

		settings, err := config.LoadSettings(resolvedPath)
		if err != nil {
			return fmt.Errorf("failed to load settings: %w", err)
		}

		client, uat, err := getHubClientUAT(settings)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
		defer cancel()

		source, err := resolveProjectByNameOrID(ctx, client, sourceRef, uat)
		if err != nil {
			return fmt.Errorf("failed to find project: %w", err)
		}

		return runProjectExport(ctx, client.Projects(), source, projectExportOptions{
			Output:       exportProjectOutput,
			List:         exportProjectList,
			Include:      exportProjectInclude,
			Exclude:      exportProjectExclude,
			Name:         exportProjectName,
			Version:      exportProjectVersion,
			Description:  exportProjectDescription,
			ManifestOnly: exportProjectManifestOnly,
			AppMode:      strings.TrimSpace(exportProjectAppMode),
			JSONOut:      isJSONOutput(),
			Out:          cmd.OutOrStdout(),
		})
	},
}

type projectExportOptions struct {
	Output       string
	List         bool
	Include      []string
	Exclude      []string
	Name         string
	Version      string
	Description  string
	ManifestOnly bool
	AppMode      string
	JSONOut      bool
	Out          io.Writer
}

func buildBundleSelection(include, exclude []string) *hubclient.ProjectBundleSelection {
	var inc, exc []string
	for _, id := range include {
		if s := strings.TrimSpace(id); s != "" {
			inc = append(inc, s)
		}
	}
	for _, id := range exclude {
		if s := strings.TrimSpace(id); s != "" {
			exc = append(exc, s)
		}
	}
	if len(inc) == 0 && len(exc) == 0 {
		return nil
	}
	return &hubclient.ProjectBundleSelection{
		Include: inc,
		Exclude: exc,
	}
}

func runProjectExport(ctx context.Context, projects hubclient.ProjectService, source *hubclient.Project, opts projectExportOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	sel := buildBundleSelection(opts.Include, opts.Exclude)

	if opts.List {
		inv, err := projects.ExportInventory(ctx, source.ID, sel)
		if err != nil {
			return fmt.Errorf("failed to inspect export inventory: %w", err)
		}
		if opts.JSONOut {
			return writeJSONTo(out, inv)
		}
		printExportInventory(out, inv)
		return nil
	}

	// Fetch inventory for the same selection to surface dependency warnings
	// (warnings are not carried on the binary archive stream).
	var warnings []string
	if inv, err := projects.ExportInventory(ctx, source.ID, sel); err != nil {
		return fmt.Errorf("failed to inspect export inventory: %w", err)
	} else if inv != nil {
		warnings = inv.Warnings
	}

	var meta *hubclient.ProjectBundleMetadataOverride
	if opts.Name != "" || opts.Version != "" || opts.Description != "" {
		meta = &hubclient.ProjectBundleMetadataOverride{
			Name:        opts.Name,
			Version:     opts.Version,
			Description: opts.Description,
		}
	}

	var req *hubclient.ExportProjectBundleRequest
	if meta != nil || sel != nil || opts.ManifestOnly || opts.AppMode != "" {
		req = &hubclient.ExportProjectBundleRequest{
			Metadata:     meta,
			Selection:    sel,
			ManifestOnly: opts.ManifestOnly,
			AppMode:      opts.AppMode,
		}
	}

	res, err := projects.Export(ctx, source.ID, req)
	if err != nil {
		return fmt.Errorf("failed to export project: %w", err)
	}

	targetPath := strings.TrimSpace(opts.Output)

	// For --manifest-only without -o, write the YAML manifest directly to output
	// (or emit JSON when --json is set).
	if opts.ManifestOnly && targetPath == "" {
		if opts.JSONOut {
			details := map[string]interface{}{
				"project_id":    source.ID,
				"digest":        res.Digest,
				"bytes":         len(res.Data),
				"manifest_only": true,
				"manifest":      string(res.Data),
			}
			if len(warnings) > 0 {
				details["warnings"] = warnings
			}
			return writeJSONTo(out, ActionResult{
				Status:  "success",
				Command: "project export",
				Message: fmt.Sprintf("Exported manifest for project %q", source.Name),
				Details: details,
			})
		}
		_, err := out.Write(res.Data)
		if err != nil {
			return fmt.Errorf("write manifest to output: %w", err)
		}
		if len(res.Data) > 0 && res.Data[len(res.Data)-1] != '\n' {
			_, _ = fmt.Fprintln(out)
		}
		for _, w := range warnings {
			_, _ = fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
		}
		return nil
	}

	if targetPath == "" {
		if res.Filename != "" {
			targetPath = filepath.Base(res.Filename)
		} else {
			base := strings.TrimSpace(opts.Name)
			if base == "" {
				base = source.Slug
			}
			if base == "" {
				base = "project"
			}
			if v := strings.TrimSpace(opts.Version); v != "" {
				base += "-" + v
			}
			targetPath = base + projectbundle.DefaultExtension
		}
	}

	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)

	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", dir, err)
	}
	defer func() { _ = tree.Close() }()

	if err := tree.WriteFile(base, res.Data, privatefs.Private); err != nil {
		return fmt.Errorf("write bundle file %s: %w", targetPath, err)
	}

	if opts.JSONOut {
		details := map[string]interface{}{
			"project_id": source.ID,
			"path":       targetPath,
			"digest":     res.Digest,
			"bytes":      len(res.Data),
		}
		if opts.ManifestOnly {
			details["manifest_only"] = true
		}
		if len(warnings) > 0 {
			details["warnings"] = warnings
		}
		return writeJSONTo(out, ActionResult{
			Status:  "success",
			Command: "project export",
			Message: fmt.Sprintf("Exported project %q to %s", source.Name, targetPath),
			Details: details,
		})
	}

	_, _ = fmt.Fprintf(out, "Exported project %q → %s (%d bytes, %s)\n",
		source.Name, targetPath, len(res.Data), projectbundle.ShortDigest(res.Digest))
	for _, w := range warnings {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", w)
	}
	return nil
}

func printExportInventory(out io.Writer, inv *hubclient.ExportProjectBundleInventory) {
	if inv == nil || len(inv.Items) == 0 {
		_, _ = fmt.Fprintln(out, "No exportable items found.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tMODE\tDEFAULT\tREASON")
	for _, item := range inv.Items {
		def := "no"
		if item.DefaultSelected {
			def = "yes"
		}
		reason := item.Reason
		if reason == "" && len(item.Warnings) > 0 {
			reason = strings.Join(item.Warnings, "; ")
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", item.ID, item.Mode, def, reason)
	}
	_ = tw.Flush()
	for _, w := range inv.Warnings {
		_, _ = fmt.Fprintf(out, "\nWarning: %s\n", w)
	}
}

func init() {
	projectExportCmd.Flags().StringVarP(&exportProjectOutput, "output", "o", "", "Output bundle file path (default: ./<name>-<version>.scion-project.tgz)")
	projectExportCmd.Flags().BoolVar(&exportProjectList, "list", false, "List exportable and excluded items without downloading a bundle")
	projectExportCmd.Flags().StringSliceVar(&exportProjectInclude, "include", nil, "Include only the specified item ID(s) (repeatable)")
	projectExportCmd.Flags().StringSliceVar(&exportProjectExclude, "exclude", nil, "Exclude the specified item ID(s) (repeatable)")
	projectExportCmd.Flags().StringVar(&exportProjectName, "name", "", "Override bundle metadata name")
	projectExportCmd.Flags().StringVar(&exportProjectVersion, "version", "", "Override bundle metadata version")
	projectExportCmd.Flags().StringVar(&exportProjectDescription, "description", "", "Override bundle metadata description")
	projectExportCmd.Flags().BoolVar(&exportProjectManifestOnly, "manifest-only", false, "Export only the scion-project.yaml manifest (no archive)")
	projectExportCmd.Flags().StringVar(&exportProjectAppMode, "app-mode", "", "Export mode for app-bound projects: reference (default) or inline")
	projectCmd.AddCommand(projectExportCmd)
}
