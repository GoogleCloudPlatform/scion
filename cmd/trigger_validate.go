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
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	triggerValidateTypes      []string
	triggerValidateWhere      []string
	triggerValidateWhereFile  string
	triggerValidateSourceKind string
	triggerValidateFormat     string
)

var triggerValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Dry-run validate trigger match rules before creating a trigger or proposal",
	Long: `Dry-run validate a trigger match rule set without creating a trigger, proposal, or decision card.

Uses the exact same syntax, schema, element-bound, CEL compile, and System One
spec/declared-field checks as trigger proposal submission, with zero side
effects and no provider I/O. Exits 0 when valid and non-zero on invalid_rule.
Use --format json (or --json) to emit the server response or error envelope as JSON.`,
	Args: cobra.NoArgs,
	RunE: runTriggerValidate,
}

type triggerValidateJSONErrorEnvelope struct {
	Error triggerValidateJSONErrorBody `json:"error"`
}

type triggerValidateJSONErrorBody struct {
	Code      string                 `json:"code"`
	Message   string                 `json:"message"`
	Details   map[string]interface{} `json:"details,omitempty"`
	RequestID string                 `json:"request_id,omitempty"`
}

func runTriggerValidate(cmd *cobra.Command, args []string) error {
	format := strings.ToLower(strings.TrimSpace(triggerValidateFormat))
	if format != "" && format != "text" && format != "json" {
		return newUsageError("invalid --format %q (expected text or json)", triggerValidateFormat)
	}
	wantJSON := format == "json" || isTriggerJSONOutput()

	if len(triggerValidateWhere) > 0 && strings.TrimSpace(triggerValidateWhereFile) != "" {
		return newUsageError("--where and --where-file cannot be used together")
	}

	var matchRules []hubclient.TriggerMatchRuleSpec
	if strings.TrimSpace(triggerValidateWhereFile) != "" {
		parsed, err := readTriggerWhereFile(triggerValidateWhereFile)
		if err != nil {
			return err
		}
		matchRules = parsed
	} else if len(triggerValidateWhere) > 0 {
		matchRules = make([]hubclient.TriggerMatchRuleSpec, len(triggerValidateWhere))
		for i, raw := range triggerValidateWhere {
			matchRules[i] = parseTriggerWhereArg(raw)
		}
	}

	req := &hubclient.ValidateTriggerMatchRequest{
		SourceKind: strings.TrimSpace(triggerValidateSourceKind),
		Match: &hubclient.TriggerMatchSpec{
			Types: triggerValidateTypes,
			Rules: matchRules,
		},
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	resp, err := hubCtx.Client.Triggers(projectID).Validate(ctx, req)
	if err != nil {
		wrapped := wrapTriggerHubError(hubCtx, fmt.Errorf("match rule validation failed: %w", formatTriggerAPIError(err)))
		if wantJSON {
			var apiErr *apiclient.APIError
			if errors.As(err, &apiErr) && !apiErr.NonJSONBody {
				if outErr := outputTriggerJSON(triggerValidateJSONErrorEnvelope{
					Error: triggerValidateJSONErrorBody{
						Code:      apiErr.Code,
						Message:   apiErr.Message,
						Details:   apiErr.Details,
						RequestID: apiErr.RequestID,
					},
				}); outErr == nil {
					return &jsonReportedError{msg: wrapped.Error()}
				}
			}
		}
		return wrapped
	}

	if wantJSON {
		return outputTriggerJSON(resp)
	}

	if resp.RuleCount == 1 {
		fmt.Println("Match rules valid (1 rule).")
	} else {
		fmt.Printf("Match rules valid (%d rules).\n", resp.RuleCount)
	}
	printTriggerAuthoringWarnings(resp.Warnings)
	return nil
}

func init() {
	triggerCmd.AddCommand(triggerValidateCmd)
	triggerValidateCmd.Flags().StringArrayVar(&triggerValidateTypes, "type", nil, "Event type pattern to match (repeatable; defaults to webhook.received for webhook, chat.message.text for chat)")
	triggerValidateCmd.Flags().StringArrayVar(&triggerValidateWhere, "where", nil, "Match rule expression in [<dialect>:]<expr> form (repeatable; evaluated in order)")
	triggerValidateCmd.Flags().StringVar(&triggerValidateWhereFile, "where-file", "", "Path to JSON file containing an ordered array of {dialect, expr} match rules")
	triggerValidateCmd.Flags().StringVar(&triggerValidateSourceKind, "source-kind", "", "Optional trigger source kind (webhook, github, chat, agent_lifecycle)")
	triggerValidateCmd.Flags().StringVar(&triggerValidateFormat, "format", "text", "Output format: text or json")
}
