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

var projectAppShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the Scion Application bound to the current project",
	Long: `Display the Scion Application binding for the current project, including
source URL, pinned commit, snapshot digest, mount path, and apply state.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		format, err := settingsOutputFormat()
		if err != nil {
			return err
		}
		client, projectID, err := resolveProjectForApp()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectAppShow(ctx, client.Projects(), projectID, format == "json", cmd.OutOrStdout())
	},
}

func runProjectAppShow(ctx context.Context, projects hubclient.ProjectService, projectID string, asJSON bool, out io.Writer) error {
	resp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	b := resp.Binding
	if b == nil {
		_, _ = fmt.Fprintln(out, "No application bound to this project.")
		return nil
	}
	_, _ = fmt.Fprintf(out, "Application:  %s\n", b.Name)
	if b.Version != "" {
		_, _ = fmt.Fprintf(out, "Version:      %s\n", b.Version)
	}
	_, _ = fmt.Fprintf(out, "Source Kind:  %s\n", b.SourceKind)
	if b.SourceURL != "" {
		_, _ = fmt.Fprintf(out, "Source URL:   %s\n", b.SourceURL)
	}
	if b.Ref != "" {
		_, _ = fmt.Fprintf(out, "Ref:          %s\n", b.Ref)
	}
	if b.Commit != "" {
		_, _ = fmt.Fprintf(out, "Commit:       %s\n", b.Commit)
	}
	_, _ = fmt.Fprintf(out, "Digest:       %s\n", b.Digest)
	_, _ = fmt.Fprintf(out, "Mount Path:   /scion-volumes/%s (read-only)\n", b.MountName)
	_, _ = fmt.Fprintf(out, "PATH Append:  %t\n", b.PathOnPATH)
	_, _ = fmt.Fprintf(out, "Apply State:  %s\n", b.ApplyState)
	if b.ApplyState == "failed" {
		_, _ = fmt.Fprintln(out, "Hint:         Last apply failed; run 'scion project app upgrade' or 'scion project app rollback' to repair.")
	} else if b.ApplyState == "applying" && !b.UpdatedAt.IsZero() && time.Since(b.UpdatedAt) > 10*time.Minute {
		_, _ = fmt.Fprintln(out, "Warning:      Apply has been in progress for over 10 minutes; run 'scion project app upgrade' or 'scion project app rollback' to recover.")
	}
	_, _ = fmt.Fprintf(out, "Revision:     %d\n", b.Revision)
	if resp.Latest != nil && resp.Latest.Commit != "" {
		status := "up to date"
		if b.Commit != "" && resp.Latest.Commit != b.Commit {
			status = "update available"
		}
		checked := ""
		if !resp.Latest.CheckedAt.IsZero() {
			checked = ", checked " + resp.Latest.CheckedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(out, "Latest:       %s (%s%s)\n", resp.Latest.Commit, status, checked)
	}
	if resp.Snapshot != nil {
		_, _ = fmt.Fprintf(out, "Files:        %d (%d bytes, binaries=%t)\n",
			resp.Snapshot.FileCount, resp.Snapshot.TotalBytes, resp.Snapshot.HasBinaries)
	}
	if len(b.History) > 0 {
		_, _ = fmt.Fprintf(out, "History:      %d retained snapshot(s)\n", len(b.History))
	}
	return nil
}
