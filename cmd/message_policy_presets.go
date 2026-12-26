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
	"strings"
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/spf13/cobra"
)

func messagePolicyPresetsServiceForCmd(cmd *cobra.Command) (hubclient.MessagePolicyService, context.Context, context.CancelFunc, error) {
	svc, err := messagePolicyPresetsClientLoader(cmd)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), messagePolicyDefaultTimeout)
	return svc, ctx, cancel, nil
}

func newMessagePolicyPresetsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "presets [id]",
		Short: "List or inspect built-in message policy presets",
		Long: `List the Hub's built-in message policy presets, or inspect the full
definition and ordered steps of a single preset by ID.

Create a project policy from a preset with:
  scion message-policy create --preset <id>

Available in both human mode and agent mode (read-only).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, ctx, cancel, err := messagePolicyPresetsServiceForCmd(cmd)
			if err != nil {
				return err
			}
			defer cancel()

			resp, err := svc.ListPresets(ctx)
			if err != nil {
				return formatMessagePolicyAPIError(err)
			}

			if len(args) == 1 {
				target := strings.TrimSpace(args[0])
				for _, p := range resp.Presets {
					if p.ID == target {
						if messagePolicyWantJSON(cmd) {
							return writeJSONTo(cmd.OutOrStdout(), p)
						}
						writeMessagePolicyPresetDetail(cmd.OutOrStdout(), p)
						return nil
					}
				}
				return fmt.Errorf("unknown message policy preset %q%s", target, formatAvailablePresetIDs(resp.Presets))
			}

			if messagePolicyWantJSON(cmd) {
				return writeJSONTo(cmd.OutOrStdout(), resp)
			}

			out := cmd.OutOrStdout()
			if len(resp.Presets) == 0 {
				_, _ = fmt.Fprintln(out, "No built-in message policy presets available on this Hub.")
				return nil
			}

			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tTITLE\tMODE\tSURFACES\tSYSTEM ONE\tSUMMARY")
			for _, p := range resp.Presets {
				s1 := "no"
				if p.RequiresSystemOne {
					s1 = "required"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					safeTableCell(p.ID),
					safeTableCell(p.Title),
					safeTableCell(p.Policy.Mode),
					safeListOrNone(p.Policy.Scope.Surfaces),
					s1,
					safeTableCell(p.Summary),
				)
			}
			_ = tw.Flush()
			return nil
		},
	}

	return cmd
}

func formatAvailablePresetIDs(presets []messagepolicy.Preset) string {
	if len(presets) == 0 {
		return ""
	}
	ids := make([]string, 0, len(presets))
	for _, p := range presets {
		ids = append(ids, p.ID)
	}
	return fmt.Sprintf(" (available presets: %s)", strings.Join(ids, ", "))
}

func writeMessagePolicyPresetDetail(out io.Writer, p messagepolicy.Preset) {
	_, _ = fmt.Fprintf(out, "ID:                  %s\n", safeText(p.ID))
	_, _ = fmt.Fprintf(out, "Title:               %s\n", safeText(p.Title))
	_, _ = fmt.Fprintf(out, "Summary:             %s\n", safeText(p.Summary))
	_, _ = fmt.Fprintf(out, "Requires System One: %t\n", p.RequiresSystemOne)
	if p.SystemOneRequirements != nil {
		if len(p.SystemOneRequirements.Primitives) > 0 {
			_, _ = fmt.Fprintf(out, "S1 Primitives:       %s\n", safeListOrNone(p.SystemOneRequirements.Primitives))
		}
		_, _ = fmt.Fprintf(out, "S1 Distribution:     %t\n", p.SystemOneRequirements.RequiresDistribution)
	}
	_, _ = fmt.Fprintf(out, "Default Name:        %s\n", safeText(p.Policy.Name))
	if p.Policy.Description != "" {
		_, _ = fmt.Fprintf(out, "Description:         %s\n", safeText(p.Policy.Description))
	}
	_, _ = fmt.Fprintf(out, "Default Mode:        %s\n", safeText(p.Policy.Mode))
	_, _ = fmt.Fprintf(out, "Enabled:             %t\n", p.Policy.Enabled)
	_, _ = fmt.Fprintf(out, "Surfaces:            %s\n", safeListOrNone(p.Policy.Scope.Surfaces))
	_, _ = fmt.Fprintf(out, "All Sender Agents:   %t\n", p.Policy.Scope.Sender.AllAgents)
	if p.Policy.OnUncertain != "" {
		_, _ = fmt.Fprintf(out, "On Uncertain:        %s\n", safeText(p.Policy.OnUncertain))
	}
	_, _ = fmt.Fprintf(out, "On Failed:           %s\n", safeText(p.Policy.OnFailed))
	if p.Policy.RejectReason != "" {
		_, _ = fmt.Fprintf(out, "Reject Reason:       %s\n", safeText(p.Policy.RejectReason))
	}
	if p.Policy.RejectRemediation != "" {
		_, _ = fmt.Fprintf(out, "Reject Remediation:  %s\n", safeText(p.Policy.RejectRemediation))
	}
	_, _ = fmt.Fprintf(out, "Steps (%d):\n", len(p.Policy.Steps))
	for i, st := range p.Policy.Steps {
		_, _ = fmt.Fprintf(out, "  [%d] %s (%s/%s)\n", i+1, safeText(st.ID), safeText(st.Role), safeText(st.Dialect))
		if st.Expr != "" {
			_, _ = fmt.Fprintf(out, "      expr: %s\n", safeText(st.Expr))
		}
		if len(st.SystemOne) > 0 {
			pretty := string(st.SystemOne)
			if b, err := json.MarshalIndent(json.RawMessage(st.SystemOne), "      ", "  "); err == nil {
				pretty = string(b)
			}
			_, _ = fmt.Fprintf(out, "      system_one: %s\n", pretty)
		}
		if st.VerdictMapping != nil {
			_, _ = fmt.Fprintf(out, "      verdict_mapping: question=%s metric=%s %s %g -> %s\n",
				safeText(st.VerdictMapping.Question),
				safeText(st.VerdictMapping.Metric),
				safeText(st.VerdictMapping.Op),
				st.VerdictMapping.Threshold,
				safeText(st.VerdictMapping.Verdict),
			)
		}
		if st.Reason != "" {
			_, _ = fmt.Fprintf(out, "      reason: %s\n", safeText(st.Reason))
		}
		if st.Remediation != "" {
			_, _ = fmt.Fprintf(out, "      remediation: %s\n", safeText(st.Remediation))
		}
	}
}
