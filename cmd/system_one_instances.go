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
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

type systemOneInstancesFlags struct {
	jsonOut bool
}

// systemOneInstancesClientLoader resolves the Hub SystemOneService and target
// project ID. Tests replace this seam to run against an httptest Hub.
var systemOneInstancesClientLoader = func(cmd *cobra.Command, wantJSON bool) (hubclient.SystemOneService, string, error) {
	return systemOneEvaluateClientLoader(cmd, wantJSON)
}

var systemOneInstancesCmd = newSystemOneInstancesCmd()

func newSystemOneInstancesCmd() *cobra.Command {
	opts := &systemOneInstancesFlags{}
	cmd := &cobra.Command{
		Use:   "instances",
		Short: "List System One instances enabled for standalone evaluation",
		Long: `List the Hub System One provider instances enabled for standalone evaluation
in the project, along with their credential-free capability summaries.

Exit codes:
  0   Success
  4   Request refused: validation error (HTTP 400)
  5   Not permitted or not enabled (HTTP 401/403/404)
  75  Rate limited (HTTP 429; Retry-After printed)
  1   Client or transport error

Examples:
  # List evaluation instances for the current project
  scion system-one instances

  # List evaluation instances as v1 JSON
  scion system-one instances --json

  # Target a specific project
  scion system-one instances --project my-project --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSystemOneInstances(cmd, opts)
		},
	}

	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "Print the exact v1 JSON response (or refusal error envelope) to stdout")
	return cmd
}

func init() {
	systemOneCmd.AddCommand(systemOneInstancesCmd)
}

func systemOneInstancesWantJSON(cmd *cobra.Command, opts *systemOneInstancesFlags) bool {
	if isJSONOutput() {
		return true
	}
	if opts != nil && opts.jsonOut {
		return true
	}
	if cmd != nil {
		if v, err := cmd.Flags().GetBool("json"); err == nil && v {
			return true
		}
	}
	return false
}

func runSystemOneInstances(cmd *cobra.Command, opts *systemOneInstancesFlags) error {
	wantJSON := systemOneInstancesWantJSON(cmd, opts)

	svc, projectID, err := systemOneInstancesClientLoader(cmd, wantJSON)
	if err != nil {
		return &systemOneEvaluateExitError{
			code:  systemOneEvalExitClientError,
			msg:   err.Error(),
			cause: err,
		}
	}

	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, cancel := context.WithTimeout(sigCtx, systemOneEvalDefaultHTTPTimeout)
	defer cancel()

	resp, err := svc.ListEvaluationInstances(ctx, projectID)
	if err != nil {
		return handleSystemOneEvaluateError(cmd, wantJSON, err)
	}

	return handleSystemOneInstancesResponse(cmd, wantJSON, resp)
}

func handleSystemOneInstancesResponse(cmd *cobra.Command, wantJSON bool, resp *hubclient.SystemOneEvaluationInstancesResponse) error {
	if resp == nil {
		return &systemOneEvaluateExitError{
			code: systemOneEvalExitClientError,
			msg:  "evaluation instances returned an empty response",
		}
	}
	if resp.V != hubclient.SystemOneEvaluateVersion {
		return &systemOneEvaluateExitError{
			code: systemOneEvalExitClientError,
			msg:  fmt.Sprintf("unsupported evaluation instances response version %d (expected %d)", resp.V, hubclient.SystemOneEvaluateVersion),
		}
	}

	out := cmd.OutOrStdout()
	if wantJSON {
		if len(resp.RawBody) > 0 {
			if _, err := out.Write(resp.RawBody); err != nil {
				return &systemOneEvaluateExitError{
					code:  systemOneEvalExitClientError,
					msg:   err.Error(),
					cause: err,
				}
			}
			if _, err := out.Write([]byte("\n")); err != nil {
				return &systemOneEvaluateExitError{
					code:  systemOneEvalExitClientError,
					msg:   err.Error(),
					cause: err,
				}
			}
			return nil
		}
		if err := writeJSONTo(out, resp); err != nil {
			return &systemOneEvaluateExitError{
				code:  systemOneEvalExitClientError,
				msg:   err.Error(),
				cause: err,
			}
		}
		return nil
	}

	renderSystemOneInstancesTable(out, resp.Instances)
	return nil
}

func renderSystemOneInstancesTable(out io.Writer, instances []hubclient.SystemOneEvaluationInstanceItem) {
	if len(instances) == 0 {
		_, _ = fmt.Fprintln(out, "No System One instances are enabled for standalone evaluation in this project.")
		return
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tADAPTER\tMODEL\tDEFAULT\tPRIMITIVES\tMAX_QUESTIONS\tMAX_TOKENS\tDISTRIBUTION")
	for _, inst := range instances {
		model := inst.Model
		if model == "" {
			model = "-"
		}
		def := "-"
		if inst.IsDefault {
			def = "yes"
		}
		prims := strings.Join(inst.Capabilities.Primitives, ",")
		if prims == "" {
			prims = "-"
		}
		dist := "no"
		if inst.Capabilities.ReturnsDistribution {
			dist = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
			inst.Name,
			inst.Adapter,
			model,
			def,
			prims,
			inst.Capabilities.MaxQuestionsPerRequest,
			inst.Capabilities.MaxInputTokens,
			dist,
		)
	}
	_ = tw.Flush()
}
