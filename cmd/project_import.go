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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	importProjectName   string
	importProjectSlug   string
	importProjectDryRun bool
	importProjectYes    bool
)

var projectImportCmd = &cobra.Command{
	Use:   "import <file>",
	Short: "Import a project template bundle (.scion-project.tgz) into a new project",
	Long: `Import a portable project template bundle (.scion-project.tgz) as a new
project on the Hub.

Always performs a dry run first to display the import plan (resolved name,
slug, items, conflicts, and warnings). Pass --dry-run to inspect without
creating a project, or --yes to confirm non-interactively.

Requires Hub connectivity and project.create permission.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		bundlePath := args[0]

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
		return runProjectImport(ctx, client.Projects(), bundlePath, projectImportOptions{
			Name:    importProjectName,
			Slug:    importProjectSlug,
			DryRun:  importProjectDryRun,
			Yes:     importProjectYes,
			JSONOut: isJSONOutput(),
			IsTTY:   isTTY,
			In:      os.Stdin,
			Out:     os.Stdout,
		})
	},
}

type projectImportOptions struct {
	Name    string
	Slug    string
	DryRun  bool
	Yes     bool
	JSONOut bool
	IsTTY   bool
	In      io.Reader
	Out     io.Writer
}

func runProjectImport(ctx context.Context, projects hubclient.ProjectService, bundlePath string, opts projectImportOptions) error {
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return fmt.Errorf("read bundle file %s: %w", bundlePath, err)
	}

	req := hubclient.ImportProjectBundleRequest{
		Name: opts.Name,
		Slug: opts.Slug,
	}

	plan, err := projects.ImportDryRun(ctx, req, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("import dry-run failed: %w", err)
	}

	if opts.DryRun {
		if opts.JSONOut {
			return outputJSON(plan)
		}
		printImportPlan(opts.Out, plan)
		return nil
	}

	if !opts.JSONOut {
		printImportPlan(opts.Out, plan)
	}

	if len(plan.Conflicts) > 0 {
		return fmt.Errorf("import blocked by %d naming conflict(s)", len(plan.Conflicts))
	}
	if len(plan.Violations) > 0 {
		return fmt.Errorf("import blocked by %d validation violation(s)", len(plan.Violations))
	}

	if !opts.Yes {
		if len(plan.Acknowledgements) > 0 && opts.JSONOut {
			return errors.New("refusing import with executable/instruction content in --json mode without --yes")
		}
		if !opts.IsTTY {
			return errors.New("refusing non-interactive import without --yes")
		}
		if len(plan.Acknowledgements) > 0 {
			_, _ = fmt.Fprintf(opts.Out, "Acknowledge the executable/instruction content above and import bundle %s as project %q (slug: %s)? [y/N]: ",
				projectbundle.ShortDigest(plan.Digest), plan.Name, plan.Slug)
		} else {
			_, _ = fmt.Fprintf(opts.Out, "Import bundle %s as project %q (slug: %s)? [y/N]: ",
				projectbundle.ShortDigest(plan.Digest), plan.Name, plan.Slug)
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
	if len(plan.Acknowledgements) > 0 {
		req.AcknowledgeExecutableContent = true
	}
	resp, err := projects.Import(ctx, req, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to import project: %w", err)
	}

	if opts.JSONOut {
		return outputJSON(resp)
	}

	_, _ = fmt.Fprintf(opts.Out, "Imported project %q (slug: %s, id: %s, digest: %s)\n",
		resp.Project.Name, resp.Project.Slug, resp.Project.ID, projectbundle.ShortDigest(resp.Digest))
	for _, w := range resp.Warnings {
		_, _ = fmt.Fprintf(opts.Out, "Warning: %s\n", w)
	}
	return nil
}

func printImportPlan(out io.Writer, plan *hubclient.ImportProjectBundlePlan) {
	_, _ = fmt.Fprintf(out, "Bundle: %s (%s)\n", plan.Manifest.Name, projectbundle.ShortDigest(plan.Digest))
	_, _ = fmt.Fprintf(out, "Target project: %s (slug: %s)\n", plan.Name, plan.Slug)
	_, _ = fmt.Fprintf(out, "Items (%d):\n", len(plan.Items))
	for _, item := range plan.Items {
		_, _ = fmt.Fprintf(out, "  - %s (%d files)\n", item.ID, item.FileCount)
	}
	for _, c := range plan.Conflicts {
		_, _ = fmt.Fprintf(out, "Conflict [%s]: %s\n", c.ItemID, c.Reason)
	}
	for _, v := range plan.Violations {
		_, _ = fmt.Fprintf(out, "Violation [%s]: %s (%s)\n", v.ItemID, v.Message, v.Code)
	}
	if len(plan.Acknowledgements) > 0 {
		_, _ = fmt.Fprintf(out, "Executable/instruction content requiring acknowledgement (%d):\n", len(plan.Acknowledgements))
		for _, ack := range plan.Acknowledgements {
			_, _ = fmt.Fprintf(out, "  - [%s] %s\n", ack.Kind, ack.Title)
			if ack.Description != "" {
				_, _ = fmt.Fprintf(out, "    %s\n", ack.Description)
			}
			if len(ack.Files) > 0 {
				_, _ = fmt.Fprintf(out, "    Files: %s\n", strings.Join(ack.Files, ", "))
			}
			if ack.SHA256 != "" {
				_, _ = fmt.Fprintf(out, "    SHA256: %s\n", ack.SHA256)
			}
			if ack.Script != "" {
				_, _ = fmt.Fprintf(out, "    --- script ---\n%s\n    --- end script ---\n", strings.TrimRight(ack.Script, "\n"))
			}
		}
	}
	for _, w := range plan.Warnings {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", w)
	}
}

func init() {
	projectImportCmd.Flags().StringVar(&importProjectName, "name", "", "Name for the imported project (default: from bundle manifest)")
	projectImportCmd.Flags().StringVar(&importProjectSlug, "slug", "", "Explicit slug for the imported project (default: auto-generated)")
	projectImportCmd.Flags().BoolVar(&importProjectDryRun, "dry-run", false, "Preview the import plan without creating a project")
	projectImportCmd.Flags().BoolVarP(&importProjectYes, "yes", "y", false, "Confirm import without interactive prompt")
	projectCmd.AddCommand(projectImportCmd)
}
