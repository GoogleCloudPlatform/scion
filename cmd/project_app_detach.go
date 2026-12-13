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
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var projectAppDetachYes bool

var projectAppDetachCmd = &cobra.Command{
	Use:   "detach",
	Short: "Detach the bound Scion Application from the current project",
	Long: `Detach the Scion Application bound to the current project on the Hub.

Detaching clears app-managed markers on all application resources so they become
editable user-owned resources, and deletes the binding row. Running agents keep
their read-only mount until they restart, after which the mount is removed.`,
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
		ctx, cancel := context.WithTimeout(cmd.Context(), 1*time.Minute)
		defer cancel()
		return runProjectAppDetach(ctx, client.Projects(), projectID, projectAppDetachOptions{
			Yes:     projectAppDetachYes,
			JSONOut: format == "json",
			IsTTY:   term.IsTerminal(int(os.Stdin.Fd())),
			In:      cmd.InOrStdin(),
			Out:     cmd.OutOrStdout(),
		})
	},
}

func init() {
	projectAppDetachCmd.Flags().BoolVarP(&projectAppDetachYes, "yes", "y", false,
		"Skip interactive confirmation prompt")
}

type projectAppDetachOptions struct {
	Yes     bool
	JSONOut bool
	IsTTY   bool
	In      io.Reader
	Out     io.Writer
}

func runProjectAppDetach(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppDetachOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	appResp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if appResp == nil || appResp.Binding == nil {
		return fmt.Errorf("no application is bound to this project")
	}
	binding := appResp.Binding

	if !opts.Yes {
		if opts.JSONOut {
			return fmt.Errorf("refusing detach in JSON mode without --yes")
		}
		if !opts.IsTTY {
			return fmt.Errorf("refusing non-interactive detach without --yes")
		}
		_, _ = fmt.Fprintf(out, "Detach application %q (revision %d) from this project?\n", safeLine(binding.Name), binding.Revision)
		_, _ = fmt.Fprintln(out, "App-managed resources will become editable user-owned resources, and agents will lose the app mount on next restart.")
		_, _ = fmt.Fprint(out, "Proceed with detach? [y/N]: ")
		reader := bufio.NewReader(in)
		line, readErr := reader.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return fmt.Errorf("read confirmation: %w", readErr)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			return fmt.Errorf("detach aborted by user")
		}
	}

	resp, err := projects.DetachApp(ctx, projectID, &hubclient.ProjectAppDetachRequest{
		ExpectedRevision: binding.Revision,
	})
	if err != nil {
		return err
	}

	if opts.JSONOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	_, _ = fmt.Fprintf(out, "Detached application %q from project %s.\n", safeLine(binding.Name), safeLine(resp.ProjectID))
	return nil
}
