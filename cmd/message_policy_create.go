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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
)

func newMessagePolicyCreateCmd() *cobra.Command {
	var (
		specFile          string
		stepsFile         string
		presetID          string
		systemOneInstance string
		description       string
		mode              string
		enabled           bool
		surfaces          []string
		senderAgentIDs    []string
		allAgents         bool
		rule              string
		ruleFile          string
		onUncertain       string
		onFailed          string
		onFailedReasons   []string
		rejectReason      string
		rejectRemediation string
	)

	cmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create a message policy for the project",
		Long: `Create an ordered-step message policy for the target project.

Message policies evaluate ONLY outbound agent sends on surfaces enforced by
this Hub (reported under 'Coverage (this Hub)' by 'scion message-policy list':
agent_to_user, agent_to_conversation, agent_dm, and mention_delivery). Uncovered
agent paths, scheduled deliveries, user-originated sends, and
inbound external bridges are NOT evaluated. Supplying an uncovered surface
returns 400 surface_not_covered.

Start from a built-in preset with --preset <id> (list available presets with
'scion message-policy presets'), or supply steps via --steps-file (YAML/JSON
list or {"steps":[...]}), a full policy spec file via --file (- for stdin), or
--rule / --rule-file as shorthand for a one-step CEL violation chain.

Step roles: guard is an optional CEL precondition (true continues the chain,
false skips the policy for that message, evaluation errors follow --on-failed);
violation is a CEL check (true rejects, false continues); judgment is a
System One step.

Examples:
  # Create a policy from a built-in preset (defaults to mode=enforce and name=<id>)
  scion message-policy create --preset use-decisions-for-choices

  # Create from a preset in shadow mode with an explicit System One instance
  scion message-policy create my-decisions-policy \
    --preset use-decisions-for-choices \
    --system-one-instance gemini-prod \
    --mode shadow

  # Create a shadow policy using --rule shorthand (one-step violation chain)
  scion message-policy create no-prose-choices \
    --surface agent_to_user \
    --mode shadow \
    --on-failed admit \
    --rule '!message.has_choices && message.body.matches("(?i)option\\s+[ab12]")' \
    --reject-reason 'Present discrete choices using structured options instead of prose.' \
    --reject-remediation 'Revise the message to avoid prose option menus.'

  # Create a multi-step policy from a steps file
  scion message-policy create guarded-policy \
    --surface agent_to_user --mode enforce --on-failed reject \
    --steps-file steps.yaml

  # Create a policy from a YAML or JSON specification file
  scion message-policy create --file policy.yaml`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			trimmedPreset := strings.TrimSpace(presetID)
			if cmd.Flags().Changed("preset") && trimmedPreset == "" {
				return newUsageError("--preset must not be empty")
			}
			if cmd.Flags().Changed("system-one-instance") && trimmedPreset == "" {
				return newUsageError("--system-one-instance requires --preset")
			}
			if trimmedPreset != "" && (specFile != "" || stepsFile != "" || cmd.Flags().Changed("rule") || ruleFile != "") {
				return newUsageError("--preset is mutually exclusive with --file, --steps-file, --rule, and --rule-file")
			}
			if cmd.Flags().Changed("sender-agent") && cmd.Flags().Changed("all-agents") {
				return newUsageError("--sender-agent and --all-agents are mutually exclusive")
			}

			ruleSources := 0
			if cmd.Flags().Changed("rule") {
				ruleSources++
			}
			if ruleFile != "" {
				ruleSources++
			}
			if stepsFile != "" {
				ruleSources++
			}
			if ruleSources > 1 {
				return newUsageError("--steps-file, --rule, and --rule-file are mutually exclusive")
			}

			var req hubclient.CreateMessagePolicyRequest
			var autoSelectedInstance string
			var svc hubclient.MessagePolicyService
			var ctx context.Context
			var cancel context.CancelFunc

			if trimmedPreset != "" {
				var err error
				svc, ctx, cancel, err = messagePolicyServiceForCmd(cmd)
				if err != nil {
					return err
				}
				defer cancel()

				presetsResp, err := svc.ListPresets(ctx)
				if err != nil {
					return formatMessagePolicyAPIError(err)
				}
				var matched *messagepolicy.Preset
				for i := range presetsResp.Presets {
					if presetsResp.Presets[i].ID == trimmedPreset {
						matched = &presetsResp.Presets[i]
						break
					}
				}
				if matched == nil {
					return fmt.Errorf("unknown message policy preset %q%s", trimmedPreset, formatAvailablePresetIDs(presetsResp.Presets))
				}

				selectedInstance := strings.TrimSpace(systemOneInstance)
				if matched.RequiresSystemOne && selectedInstance == "" {
					var resolveErr error
					selectedInstance, resolveErr = resolvePresetSystemOneInstance(ctx, cmd, *matched)
					if resolveErr != nil {
						return resolveErr
					}
					autoSelectedInstance = selectedInstance
				}

				var buildErr error
				req, buildErr = buildCreateRequestFromPreset(*matched, selectedInstance)
				if buildErr != nil {
					return buildErr
				}
			} else if specFile != "" {
				raw, err := readBoundedInput(cmd, specFile, maxMessagePolicySpecFileBytes, "policy file")
				if err != nil {
					return err
				}
				if err := decodeYAMLOrJSONStrict(raw, &req, "policy file"); err != nil {
					return err
				}
			}

			if len(args) > 0 {
				req.Name = strings.TrimSpace(args[0])
			}
			if cmd.Flags().Changed("description") {
				req.Description = description
			}
			if cmd.Flags().Changed("mode") {
				req.Mode = strings.TrimSpace(mode)
			}
			if cmd.Flags().Changed("enabled") {
				enabledVal := enabled
				req.Enabled = &enabledVal
			}
			if cmd.Flags().Changed("surface") {
				req.Scope.Surfaces = cleanStringSlice(surfaces)
			}
			if cmd.Flags().Changed("sender-agent") {
				req.Scope.Sender.AgentIDs = cleanStringSlice(senderAgentIDs)
				req.Scope.Sender.AllAgents = false
			}
			if cmd.Flags().Changed("all-agents") {
				req.Scope.Sender.AllAgents = allAgents
			}
			if stepsFile != "" {
				loaded, err := loadMessagePolicyStepsFile(cmd, stepsFile)
				if err != nil {
					return err
				}
				req.Steps = loaded
			} else if ruleFile != "" {
				rawRule, err := readBoundedInput(cmd, ruleFile, maxMessagePolicySpecFileBytes, "rule file")
				if err != nil {
					return err
				}
				expr := strings.TrimSpace(string(rawRule))
				if expr == "" {
					return newUsageError("rule file is empty")
				}
				req.Steps = oneStepViolationChain(expr)
			} else if cmd.Flags().Changed("rule") {
				if strings.TrimSpace(rule) == "" {
					return newUsageError("--rule must not be empty")
				}
				req.Steps = oneStepViolationChain(rule)
			}
			if cmd.Flags().Changed("on-uncertain") {
				req.OnUncertain = strings.TrimSpace(onUncertain)
			}
			if cmd.Flags().Changed("on-failed") {
				req.OnFailed = strings.TrimSpace(onFailed)
			}
			if cmd.Flags().Changed("on-failed-reason") {
				parsed, err := parseKeyValuePairs(onFailedReasons, "--on-failed-reason")
				if err != nil {
					return err
				}
				req.OnFailedReasons = parsed
			}
			if cmd.Flags().Changed("reject-reason") {
				req.RejectReason = rejectReason
			}
			if cmd.Flags().Changed("reject-remediation") {
				req.RejectRemediation = rejectRemediation
			}

			if strings.TrimSpace(req.Name) == "" {
				return newUsageError("policy name is required (pass <name>, --preset <id>, or set name in --file)")
			}
			if len(req.Scope.Surfaces) == 0 {
				return newUsageError("at least one --surface is required (e.g. --surface agent_to_user)")
			}
			if len(req.Steps) == 0 {
				return newUsageError("at least one step is required (pass --preset, --steps-file, --rule, --rule-file, or steps in --file)")
			}
			if strings.TrimSpace(req.OnFailed) == "" {
				return newUsageError("--on-failed is required (admit or reject)")
			}

			if svc == nil {
				var err error
				svc, ctx, cancel, err = messagePolicyServiceForCmd(cmd)
				if err != nil {
					return err
				}
				defer cancel()
			}

			created, err := svc.Create(ctx, &req)
			if err != nil {
				return formatMessagePolicyAPIError(err)
			}

			if messagePolicyWantJSON(cmd) {
				return writeJSONTo(cmd.OutOrStdout(), created)
			}

			if autoSelectedInstance != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Using System One instance %q (sole eligible instance for this project).\n",
					safeText(autoSelectedInstance))
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created message policy %q (id: %s, mode: %s, revision: %d).\n\n",
				safeText(created.Name), safeText(created.ID), safeText(created.Mode), created.Revision)
			writeMessagePolicyDetail(cmd.OutOrStdout(), created)
			return nil
		},
	}

	cmd.Flags().StringVarP(&specFile, "file", "f", "", "YAML or JSON policy specification file (- for stdin)")
	cmd.Flags().StringVar(&stepsFile, "steps-file", "", "YAML or JSON ordered steps file (- for stdin); guard: true continues, false skips the policy")
	cmd.Flags().StringVar(&presetID, "preset", "", "Start from a built-in message policy preset ID (see 'scion message-policy presets')")
	cmd.Flags().StringVar(&systemOneInstance, "system-one-instance", "", "System One instance name to bind into preset judgment steps (auto-selected when exactly one eligible instance exists)")
	cmd.Flags().StringVar(&description, "description", "", "Human-readable policy description")
	cmd.Flags().StringVar(&mode, "mode", "", "Enforcement mode: shadow (default, or preset default) or enforce")
	cmd.Flags().BoolVar(&enabled, "enabled", true, "Whether the policy is active")
	cmd.Flags().StringSliceVar(&surfaces, "surface", nil, "Covered surface(s) to evaluate on this Hub (agent_to_user, agent_to_conversation, agent_dm, mention_delivery)")
	cmd.Flags().StringSliceVar(&senderAgentIDs, "sender-agent", nil, "Restrict policy to specific project sender agent UUID(s)")
	cmd.Flags().BoolVar(&allAgents, "all-agents", false, "Match all sender agents in the project")
	cmd.Flags().StringVar(&rule, "rule", "", "Shorthand for a one-step CEL violation chain (true means violation)")
	cmd.Flags().StringVar(&ruleFile, "rule-file", "", "Read shorthand one-step CEL violation expression from file (- for stdin)")
	cmd.Flags().StringVar(&onUncertain, "on-uncertain", "", "Fallback outcome on uncertain evaluation: admit or reject")
	cmd.Flags().StringVar(&onFailed, "on-failed", "", "Fallback outcome on failed evaluation: admit or reject. For CEL-only policies, messages longer than 16 KiB fail with body_truncated; failures such as cost_limit, timeout, budget_exhausted and body_truncated can be triggered by message content; admit lets such messages through.")
	cmd.Flags().StringArrayVar(&onFailedReasons, "on-failed-reason", nil, "Per-reason failure fallback override REASON=OUTCOME (repeatable)")
	cmd.Flags().StringVar(&rejectReason, "reject-reason", "", "Chain-level default rejection reason template returned on HTTP 422")
	cmd.Flags().StringVar(&rejectRemediation, "reject-remediation", "", "Chain-level default advisory remediation template returned on HTTP 422")

	return cmd
}

func buildCreateRequestFromPreset(preset messagepolicy.Preset, systemOneInstance string) (hubclient.CreateMessagePolicyRequest, error) {
	enabledVal := preset.Policy.Enabled
	steps := make([]store.MessagePolicyStep, len(preset.Policy.Steps))
	for i, st := range preset.Policy.Steps {
		s1Raw := st.SystemOne
		if st.Role == messagepolicy.StepRoleJudgment && st.Dialect == messagepolicy.StepDialectSystemOne && systemOneInstance != "" {
			bound, err := messagepolicy.BindSystemOneInstance(st.SystemOne, systemOneInstance)
			if err != nil {
				return hubclient.CreateMessagePolicyRequest{}, fmt.Errorf("preset %q step %q: %w", preset.ID, st.ID, err)
			}
			s1Raw = bound
		}
		var vm *store.MessagePolicyVerdictMapping
		if st.VerdictMapping != nil {
			vm = &store.MessagePolicyVerdictMapping{
				Question:  st.VerdictMapping.Question,
				Metric:    st.VerdictMapping.Metric,
				Op:        st.VerdictMapping.Op,
				Threshold: st.VerdictMapping.Threshold,
				Verdict:   st.VerdictMapping.Verdict,
			}
			if st.VerdictMapping.AnswerMatch != nil {
				am := &store.MessagePolicyAnswerMatch{
					Choice: st.VerdictMapping.AnswerMatch.Choice,
				}
				if st.VerdictMapping.AnswerMatch.Bool != nil {
					b := *st.VerdictMapping.AnswerMatch.Bool
					am.Bool = &b
				}
				vm.AnswerMatch = am
			}
			if st.VerdictMapping.Floor != nil {
				vm.Floor = &store.MessagePolicyMetricFloor{
					Metric: st.VerdictMapping.Floor.Metric,
					Op:     st.VerdictMapping.Floor.Op,
					Value:  st.VerdictMapping.Floor.Value,
				}
			}
		}
		steps[i] = store.MessagePolicyStep{
			ID:             st.ID,
			Role:           st.Role,
			Dialect:        st.Dialect,
			Expr:           st.Expr,
			SystemOne:      s1Raw,
			Reason:         st.Reason,
			Remediation:    st.Remediation,
			VerdictMapping: vm,
		}
	}

	return hubclient.CreateMessagePolicyRequest{
		Name:        preset.Policy.Name,
		Description: preset.Policy.Description,
		Enabled:     &enabledVal,
		Mode:        preset.Policy.Mode,
		Scope: store.MessagePolicyScope{
			Surfaces: slices.Clone(preset.Policy.Scope.Surfaces),
			Sender: store.MessagePolicySenderSelector{
				AgentIDs:  slices.Clone(preset.Policy.Scope.Sender.AgentIDs),
				AllAgents: preset.Policy.Scope.Sender.AllAgents,
			},
		},
		Steps:             steps,
		OnUncertain:       preset.Policy.OnUncertain,
		OnFailed:          preset.Policy.OnFailed,
		OnFailedReasons:   preset.Policy.OnFailedReasons,
		RejectReason:      preset.Policy.RejectReason,
		RejectRemediation: preset.Policy.RejectRemediation,
	}, nil
}

func resolvePresetSystemOneInstance(ctx context.Context, cmd *cobra.Command, preset messagepolicy.Preset) (string, error) {
	sysOneSvc, projectID, err := messagePolicySystemOneLoader(cmd)
	if err != nil {
		return "", err
	}

	availResp, err := sysOneSvc.GetProjectAvailableInstances(ctx, projectID)
	if err != nil {
		var apiErr *apiclient.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("preset %q requires an enabled, project-allowlisted System One instance (hub.system_one is disabled or unavailable on this Hub); enable System One and allowlist an instance with 'scion project system-one add <name>'", preset.ID)
		}
		return "", formatMessagePolicyAPIError(err)
	}

	allowResp, err := sysOneSvc.GetProjectInstances(ctx, projectID)
	if err != nil {
		var apiErr *apiclient.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("preset %q requires an enabled, project-allowlisted System One instance; allowlist one with 'scion project system-one add <name>'", preset.ID)
		}
		return "", formatMessagePolicyAPIError(err)
	}

	allowSet := make(map[string]struct{}, len(allowResp.Instances))
	for _, name := range allowResp.Instances {
		allowSet[name] = struct{}{}
	}

	var eligible []string
	for _, inst := range availResp.Instances {
		if !inst.Enabled {
			continue
		}
		if _, ok := allowSet[inst.Name]; !ok {
			continue
		}
		if !instanceMeetsPresetRequirements(inst, preset.SystemOneRequirements) {
			continue
		}
		eligible = append(eligible, inst.Name)
	}
	sort.Strings(eligible)

	switch len(eligible) {
	case 0:
		return "", fmt.Errorf("preset %q requires an enabled, project-allowlisted System One instance matching its capability requirements, but none are available for this project; allowlist an eligible Hub instance with 'scion project system-one add <name>'", preset.ID)
	case 1:
		return eligible[0], nil
	default:
		return "", fmt.Errorf("multiple eligible System One instances are available for preset %q (%s); specify one with --system-one-instance <name>", preset.ID, strings.Join(eligible, ", "))
	}
}

func instanceMeetsPresetRequirements(inst hubclient.ProjectSystemOneAvailableInstanceSummary, reqs *messagepolicy.PresetSystemOneRequirements) bool {
	if reqs == nil {
		return true
	}
	for _, prim := range reqs.Primitives {
		if !slices.Contains(inst.QuestionTypes, prim) {
			return false
		}
		if reqs.RequiresDistribution {
			completeness := inst.DistributionCompleteness[prim]
			if completeness != "complete" && completeness != "partial" {
				return false
			}
		}
	}
	return true
}

func cleanStringSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
