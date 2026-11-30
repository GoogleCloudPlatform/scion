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
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/spf13/cobra"
)

type trajectoryListFlags struct {
	runID  string
	limit  int
	cursor string
	format string
}

func newTrajectoryListCmd() *cobra.Command {
	f := &trajectoryListFlags{}
	cmd := &cobra.Command{
		Use:   "list <agent>",
		Short: "List trajectory runs or converted sessions for an agent",
		Long: `List Track 2 trajectory runs for an agent along with their conversion status
(converted, parse_failed, pending, no_converter, unknown).

Pass --run <run-id> to list converted sessions from the run's latest complete
session index.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTrajectoryList(cmd, args[0], f)
		},
	}
	cmd.Flags().StringVar(&f.runID, "run", "", "List converted sessions for a specific run ID")
	cmd.Flags().IntVar(&f.limit, "limit", 0, "Maximum number of items to return")
	cmd.Flags().StringVar(&f.cursor, "cursor", "", "Pagination cursor from a previous list response")
	cmd.Flags().StringVar(&f.format, "format", "", "Output format: text or json (default text)")
	return cmd
}

func runTrajectoryList(cmd *cobra.Command, agentRef string, f *trajectoryListFlags) error {
	format, err := resolveTrajectoryFormat(f.format)
	if err != nil {
		return err
	}
	if f.limit < 0 {
		return newUsageError("--limit must be a positive integer")
	}

	client, uat, err := trajectoryLoadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(trajectoryContext(cmd), 30*time.Second)
	defer cancel()

	agentID, err := trajectoryResolveAgentID(ctx, client, uat, strings.TrimSpace(agentRef))
	if err != nil {
		return err
	}

	opts := &hubclient.TrajectoryListOptions{
		Limit:  f.limit,
		Cursor: strings.TrimSpace(f.cursor),
	}

	if runID := strings.TrimSpace(f.runID); runID != "" {
		resp, err := client.Trajectories().ListRunSessions(ctx, agentID, runID, opts)
		if err != nil {
			return err
		}
		if format == "json" {
			return writeTrajectoryJSON(cmd.OutOrStdout(), resp)
		}
		writeTrajectoryRunSessionsText(cmd.OutOrStdout(), resp)
		return nil
	}

	resp, err := client.Trajectories().ListRuns(ctx, agentID, opts)
	if err != nil {
		return err
	}
	if format == "json" {
		return writeTrajectoryJSON(cmd.OutOrStdout(), resp)
	}
	writeTrajectoryRunsText(cmd.OutOrStdout(), resp)
	return nil
}

func writeTrajectoryRunsText(w io.Writer, resp *telemetrycontract.TrajectoryRunsListResponse) {
	if len(resp.Runs) == 0 {
		_, _ = fmt.Fprintf(w, "No trajectory runs found for agent %s.\n", resp.AgentID)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "RUN ID\tHARNESS\tSTATUS\tPARSER\tSEQ\tSEGMENTS\tRAW SIZE\tLAST COMMITTED")
	for _, run := range resp.Runs {
		harness := run.Harness
		if harness == "" {
			harness = "—"
		}
		pv := run.ParserVersion
		if pv == "" {
			pv = "—"
		}
		seqStr := "—"
		if run.InventorySeq > 0 {
			seqStr = fmt.Sprintf("%d", run.InventorySeq)
		}
		committed := run.LastCommittedAt
		if committed == "" {
			committed = "—"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			sanitizeTrajectoryTerminalText(run.RunID),
			sanitizeTrajectoryTerminalText(harness),
			sanitizeTrajectoryTerminalText(run.ConversionStatus),
			sanitizeTrajectoryTerminalText(pv),
			seqStr,
			run.SegmentCount, formatTrajectoryBytes(run.RawBytes),
			sanitizeTrajectoryTerminalText(committed))
	}
	_ = tw.Flush()
	if resp.Truncated {
		_, _ = fmt.Fprintln(w, "\nNote: run list or conversion status resolution was truncated at server bounds.")
	}
	if resp.NextCursor != "" {
		_, _ = fmt.Fprintf(w, "\nNext cursor: %s\n", resp.NextCursor)
	}
}

func writeTrajectoryRunSessionsText(w io.Writer, resp *telemetrycontract.TrajectoryRunSessionsResponse) {
	_, _ = fmt.Fprintf(w, "Run: %s  Status: %s",
		sanitizeTrajectoryTerminalText(resp.RunID),
		sanitizeTrajectoryTerminalText(resp.ConversionStatus))
	if resp.ParserVersion != "" {
		_, _ = fmt.Fprintf(w, "  Parser: %s  Seq: %d",
			sanitizeTrajectoryTerminalText(resp.ParserVersion), resp.InventorySeq)
	}
	if resp.ATIFSchemaVersion != "" {
		_, _ = fmt.Fprintf(w, "  Schema: %s (%s)",
			sanitizeTrajectoryTerminalText(resp.ATIFSchemaVersion),
			sanitizeTrajectoryTerminalText(resp.FileFormat))
	}
	_, _ = fmt.Fprintln(w)
	if resp.FailureReason != "" {
		_, _ = fmt.Fprintf(w, "Failure: %s\n", sanitizeTrajectoryTerminalText(resp.FailureReason))
	}
	if len(resp.Sessions) == 0 {
		_, _ = fmt.Fprintln(w, "No converted sessions.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SESSION ID\tSTEPS\tSTATUS\tERRORS\tATIF\tSUBAGENT\tPATH")
	for _, s := range resp.Sessions {
		atifStr := "no"
		if s.HasATIF {
			atifStr = "yes"
		}
		subStr := "no"
		if s.IsSubagent {
			subStr = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%s\t%s\t%s\n",
			sanitizeTrajectoryTerminalText(s.SessionID), s.StepCount,
			sanitizeTrajectoryTerminalText(s.NormalizeStatus), s.ParseErrorCount,
			atifStr, subStr, sanitizeTrajectoryTerminalText(s.NativeRelativePath))
	}
	_ = tw.Flush()
	if resp.NextCursor != "" {
		_, _ = fmt.Fprintf(w, "\nNext cursor: %s\n", resp.NextCursor)
	}
}
