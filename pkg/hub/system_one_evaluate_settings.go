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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
)

// EffectiveSystemOneEvaluationConfig holds a project's effective standalone
// System One evaluation configuration after re-intersecting stored settings
// with the project's current System One allowlist and live Hub instance
// hub-credential eligibility (ptone/scion#10138, design §§4.6, 4.11).
//
// S1b's POST /api/v1/projects/{id}/system-one/evaluations handler calls
// Server.EffectiveSystemOneEvaluationConfig(ctx, project) to obtain this
// view at request time.
type EffectiveSystemOneEvaluationConfig struct {
	// Mode is always one of "off" (default when unset or invalid), "users",
	// or "users_and_agents".
	Mode string
	// Instances is the sorted, deduplicated list of configured evaluation
	// instances that are still in projects.system_one_allowed_instances, exist
	// and are enabled on the Hub, and use hub-scoped credentials only
	// (no named ref or secret_scope == "hub").
	Instances []string
	// DefaultInstance is the configured default instance if it is still a
	// member of Instances; otherwise "".
	DefaultInstance string
}

const (
	// SystemOneEvaluationIneligibleDisabled is the closed-set reason reported
	// when a System One instance is disabled on the Hub.
	SystemOneEvaluationIneligibleDisabled = "disabled"
	// SystemOneEvaluationIneligibleProjectScopedCredential is the closed-set
	// reason reported when a System One instance uses project-scoped
	// credentials (secret_scope "project" or "project_or_hub") and is therefore
	// ineligible for standalone evaluation.
	SystemOneEvaluationIneligibleProjectScopedCredential = "project_scoped_credential"
)

// systemOneEvaluationEligibility reports whether inst is eligible for
// standalone System One evaluation and, when ineligible, the closed-set reason
// ("disabled" or "project_scoped_credential").
//
// Shared by validateSystemOneEvaluationSettings,
// computeEffectiveSystemOneEvaluationConfig, and
// toProjectSystemOneAvailableInstanceSummary so write-time validation,
// read-time intersection, and discovery summaries cannot drift.
func systemOneEvaluationEligibility(inst *store.SystemOneInstance) (eligible bool, reason string) {
	if inst == nil || !inst.Enabled {
		return false, SystemOneEvaluationIneligibleDisabled
	}
	if !systemoneprovider.IsHubScopedCredentialOptions(inst.Options) {
		return false, SystemOneEvaluationIneligibleProjectScopedCredential
	}
	return true, ""
}

// isValidSystemOneEvaluationMode reports whether mode is a valid non-empty
// value for projectSettingSystemOneEvaluation.
func isValidSystemOneEvaluationMode(mode string) bool {
	switch mode {
	case SystemOneEvaluationModeOff, SystemOneEvaluationModeUsers, SystemOneEvaluationModeUsersAndAgents:
		return true
	default:
		return false
	}
}

// normalizeSystemOneEvaluationMode returns a canonical mode value, defaulting
// empty or unrecognized values to SystemOneEvaluationModeOff (fail closed).
func normalizeSystemOneEvaluationMode(raw string) string {
	mode := strings.TrimSpace(raw)
	if isValidSystemOneEvaluationMode(mode) {
		return mode
	}
	return SystemOneEvaluationModeOff
}

// systemOneEvaluationInstancesFromAnnotations parses the JSON string list from
// projectSettingSystemOneEvaluationInstances. Absent, empty, or malformed values
// read back as nil.
func systemOneEvaluationInstancesFromAnnotations(annotations map[string]string) []string {
	if annotations == nil {
		return nil
	}
	raw := strings.TrimSpace(annotations[projectSettingSystemOneEvaluationInstances])
	if raw == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list) == 0 {
		return nil
	}
	return normalizeUniqueStringList(list)
}

// setSystemOneEvaluationInstancesAnnotation stores a normalized JSON string
// list in projectSettingSystemOneEvaluationInstances, or deletes the key when
// list is empty.
func setSystemOneEvaluationInstancesAnnotation(annotations map[string]string, list []string) {
	norm := normalizeUniqueStringList(list)
	if len(norm) == 0 {
		delete(annotations, projectSettingSystemOneEvaluationInstances)
		return
	}
	b, err := json.Marshal(norm)
	if err != nil {
		delete(annotations, projectSettingSystemOneEvaluationInstances)
		return
	}
	annotations[projectSettingSystemOneEvaluationInstances] = string(b)
}

func normalizeUniqueStringList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// validateSystemOneEvaluationSettings enforces authority and write-time
// invariants when a project settings PUT includes any of the three
// standalone System One evaluation setting fields (ptone/scion#10138, design §4.6):
//   - caller must pass projectSystemOneOwnerOrAdminRule (active project owner,
//     project admin, or unscoped local Hub admin with human credentials;
//     agents, members, federated users, and test admins are refused with 403);
//   - mode must be "", "off", "users", or "users_and_agents";
//   - every configured instance must be in projects.system_one_allowed_instances,
//     exist and be enabled on the Hub, and be hub-credentialed only
//     (provider.IsHubScopedCredentialOptions(inst.Options));
//   - default instance, when non-empty, must be a member of the evaluation
//     instance subset (and pass the same allowlist + hub-credential check).
func (s *Server) validateSystemOneEvaluationSettings(
	w http.ResponseWriter,
	ctx context.Context,
	identity Identity,
	project *store.Project,
	merged *hubclient.ProjectSettings,
	present map[string]bool,
) bool {
	touchesMode := present[projectSettingsFieldSystemOneEvaluation]
	touchesInstances := present[projectSettingsFieldSystemOneEvalInstances]
	touchesDefault := present[projectSettingsFieldSystemOneEvalDefaultInst]
	if !touchesMode && !touchesInstances && !touchesDefault {
		return true
	}

	if !s.projectSystemOneOwnerOrAdminRule(ctx, identity, project.ID) {
		Forbidden(w)
		return false
	}

	if touchesMode {
		merged.SystemOneEvaluation = strings.TrimSpace(merged.SystemOneEvaluation)
		if merged.SystemOneEvaluation != "" && !isValidSystemOneEvaluationMode(merged.SystemOneEvaluation) {
			BadRequest(w, "systemOneEvaluation must be one of off, users, users_and_agents")
			return false
		}
	}

	if touchesInstances {
		for _, raw := range merged.SystemOneEvaluationInstances {
			if strings.TrimSpace(raw) == "" {
				BadRequest(w, "systemOneEvaluationInstances must not contain empty instance names")
				return false
			}
		}
		merged.SystemOneEvaluationInstances = normalizeUniqueStringList(merged.SystemOneEvaluationInstances)
	}

	if touchesDefault {
		merged.SystemOneEvaluationDefaultInstance = strings.TrimSpace(merged.SystemOneEvaluationDefaultInstance)
	}

	if touchesInstances || (touchesDefault && merged.SystemOneEvaluationDefaultInstance != "") {
		allowed, err := s.store.GetProjectSystemOneInstances(ctx, project.ID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return false
		}
		allowedSet := make(map[string]struct{}, len(allowed))
		for _, name := range allowed {
			allowedSet[name] = struct{}{}
		}

		toValidate := merged.SystemOneEvaluationInstances
		if !touchesInstances && merged.SystemOneEvaluationDefaultInstance != "" {
			toValidate = []string{merged.SystemOneEvaluationDefaultInstance}
		}

		for _, name := range toValidate {
			if _, ok := allowedSet[name]; !ok {
				BadRequest(w, fmt.Sprintf("systemOneEvaluationInstances entry %q is not in the project's System One allowlist", name))
				return false
			}
			inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					BadRequest(w, fmt.Sprintf("System One instance %q does not exist", name))
					return false
				}
				writeErrorFromErr(w, err, "")
				return false
			}
			if eligible, reason := systemOneEvaluationEligibility(inst); !eligible {
				switch reason {
				case SystemOneEvaluationIneligibleDisabled:
					BadRequest(w, fmt.Sprintf("System One instance %q is disabled", name))
				default:
					BadRequest(w, fmt.Sprintf("System One instance %q uses project-scoped credentials and is not eligible for standalone evaluation", name))
				}
				return false
			}
		}
	}

	if (touchesDefault || touchesInstances) && merged.SystemOneEvaluationDefaultInstance != "" {
		if !slices.Contains(merged.SystemOneEvaluationInstances, merged.SystemOneEvaluationDefaultInstance) {
			BadRequest(w, fmt.Sprintf("systemOneEvaluationDefaultInstance %q must be a member of systemOneEvaluationInstances", merged.SystemOneEvaluationDefaultInstance))
			return false
		}
	}

	return true
}

// EffectiveSystemOneEvaluationConfig returns project's effective standalone
// System One evaluation config, re-intersected at read time with
// projects.system_one_allowed_instances and live Hub instance hub-credential
// eligibility (design §§4.6, 4.11).
func (s *Server) EffectiveSystemOneEvaluationConfig(ctx context.Context, project *store.Project) (EffectiveSystemOneEvaluationConfig, error) {
	if project == nil {
		return EffectiveSystemOneEvaluationConfig{Mode: SystemOneEvaluationModeOff}, nil
	}
	allowed, err := s.store.GetProjectSystemOneInstances(ctx, project.ID)
	if err != nil {
		return EffectiveSystemOneEvaluationConfig{}, err
	}
	return computeEffectiveSystemOneEvaluationConfig(project, allowed, func(name string) (*store.SystemOneInstance, bool, error) {
		inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		return inst, true, nil
	})
}

func computeEffectiveSystemOneEvaluationConfig(
	project *store.Project,
	allowedInstances []string,
	lookup func(name string) (*store.SystemOneInstance, bool, error),
) (EffectiveSystemOneEvaluationConfig, error) {
	cfg := EffectiveSystemOneEvaluationConfig{
		Mode: SystemOneEvaluationModeOff,
	}
	if project == nil || project.Annotations == nil {
		return cfg, nil
	}

	cfg.Mode = normalizeSystemOneEvaluationMode(project.Annotations[projectSettingSystemOneEvaluation])

	allowedSet := make(map[string]struct{}, len(allowedInstances))
	for _, name := range allowedInstances {
		allowedSet[name] = struct{}{}
	}

	configured := systemOneEvaluationInstancesFromAnnotations(project.Annotations)
	if len(configured) > 0 {
		effective := make([]string, 0, len(configured))
		for _, name := range configured {
			if _, ok := allowedSet[name]; !ok {
				continue
			}
			inst, found, err := lookup(name)
			if err != nil {
				return EffectiveSystemOneEvaluationConfig{}, err
			}
			if !found {
				continue
			}
			if eligible, _ := systemOneEvaluationEligibility(inst); !eligible {
				continue
			}
			effective = append(effective, name)
		}
		if len(effective) > 0 {
			slices.Sort(effective)
			cfg.Instances = effective
		}
	}

	def := strings.TrimSpace(project.Annotations[projectSettingSystemOneEvaluationDefaultInstance])
	if def != "" && slices.Contains(cfg.Instances, def) {
		cfg.DefaultInstance = def
	}

	return cfg, nil
}
