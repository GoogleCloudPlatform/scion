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
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
)

var (
	exportProjectOutput string
)

var projectExportCmd = &cobra.Command{
	Use:   "export <project>",
	Short: "Export a project as a portable template bundle (.scion-project.tgz)",
	Long: `Export a project as a portable, versioned project template bundle
(.scion-project.tgz) that can be imported on any Scion Hub.

The <project> argument identifies the project to export (name, slug, or UUID).
If -o / --output is omitted, the bundle is written to ./<slug>.scion-project.tgz
with owner-only permissions (0600).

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

		return runProjectExport(ctx, client.Projects(), source, exportProjectOutput, isJSONOutput())
	},
}

func runProjectExport(ctx context.Context, projects hubclient.ProjectService, source *hubclient.Project, outPath string, jsonOut bool) error {
	res, err := projects.Export(ctx, source.ID, nil)
	if err != nil {
		return fmt.Errorf("failed to export project: %w", err)
	}

	targetPath := strings.TrimSpace(outPath)
	if targetPath == "" {
		if res.Filename != "" {
			targetPath = filepath.Base(res.Filename)
		} else {
			slug := source.Slug
			if slug == "" {
				slug = "project"
			}
			targetPath = slug + projectbundle.DefaultExtension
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

	if jsonOut {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "project export",
			Message: fmt.Sprintf("Exported project %q to %s", source.Name, targetPath),
			Details: map[string]interface{}{
				"project_id": source.ID,
				"path":       targetPath,
				"digest":     res.Digest,
				"bytes":      len(res.Data),
			},
		})
	}

	fmt.Printf("Exported project %q → %s (%d bytes, %s)\n",
		source.Name, targetPath, len(res.Data), projectbundle.ShortDigest(res.Digest))
	return nil
}

func init() {
	projectExportCmd.Flags().StringVarP(&exportProjectOutput, "output", "o", "", "Output bundle file path (default: ./<project>.scion-project.tgz)")
	projectCmd.AddCommand(projectExportCmd)
}
