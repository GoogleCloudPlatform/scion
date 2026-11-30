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
	"errors"
	"net/http"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

// SystemOneEvaluationInstancesResponse is the v1 response body for
// GET /api/v1/projects/{projectId}/system-one/evaluation-instances
// (ptone/scion#10139, design §4.7).
type SystemOneEvaluationInstancesResponse struct {
	V         int                               `json:"v"`
	Instances []SystemOneEvaluationInstanceItem `json:"instances"`
}

// SystemOneEvaluationInstanceItem is the credential-free, caller-safe
// discovery projection of one System One provider instance enabled for
// standalone evaluation in a project (design §4.7).
//
// Security: intentionally omits endpoint, location, auth metadata, secret
// names/refs, quota project, service account email, options, and operational
// limits beyond capabilities.max_questions_per_request and
// capabilities.max_input_tokens.
type SystemOneEvaluationInstanceItem struct {
	Name         string                                `json:"name"`
	Adapter      string                                `json:"adapter"`
	Model        string                                `json:"model,omitempty"`
	Revision     int64                                 `json:"revision"`
	IsDefault    bool                                  `json:"is_default"`
	Capabilities SystemOneEvaluationInstanceCapability `json:"capabilities"`
}

// SystemOneEvaluationInstanceCapability carries the credential-free capability
// summary for a discoverable evaluation instance (design §4.7).
type SystemOneEvaluationInstanceCapability struct {
	Primitives             []string                          `json:"primitives"`
	MaxQuestionsPerRequest int                               `json:"max_questions_per_request"`
	MaxInputTokens         int                               `json:"max_input_tokens"`
	ReturnsDistribution    bool                              `json:"returns_distribution"`
	NativeMetrics          []SystemOneEvaluationNativeMetric `json:"native_metrics"`
}

// SystemOneEvaluationNativeMetric is the caller-safe projection of a
// provider-native metric declaration (design §4.7).
type SystemOneEvaluationNativeMetric struct {
	Name        string  `json:"name"`
	Unit        string  `json:"unit"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max"`
	HigherMeans string  `json:"higher_means,omitempty"`
}

// effectiveEvaluationMaxQuestionsPerRequest returns the effective per-request
// question ceiling advertised by discovery: min(spec.MaxQuestionsPerSpec,
// caps.MaxQuestionsPerRequest) when capsMax > 0, or spec.MaxQuestionsPerSpec
// otherwise (design §4.7; ptone/scion#10139).
//
// TODO(ptone/scion#10061): switch to provider.SingleSpecQuestionLimit once
// pkg/systemone/provider/limits.go lands on main.
func effectiveEvaluationMaxQuestionsPerRequest(capsMax int) int {
	if capsMax <= 0 || capsMax > spec.MaxQuestionsPerSpec {
		return spec.MaxQuestionsPerSpec
	}
	return capsMax
}

// toSystemOneEvaluationInstanceItem builds the credential-free discovery item
// for inst using the same credential-free adapter.Capabilities read as
// toProjectSystemOneAvailableInstanceSummary. It performs zero provider calls
// and zero secret reads.
func toSystemOneEvaluationInstanceItem(
	reg *systemoneprovider.Registry,
	inst *store.SystemOneInstance,
	isDefault bool,
) SystemOneEvaluationInstanceItem {
	item := SystemOneEvaluationInstanceItem{
		Name:      inst.Name,
		Adapter:   inst.Adapter,
		Model:     inst.Model,
		Revision:  inst.Revision,
		IsDefault: isDefault,
		Capabilities: SystemOneEvaluationInstanceCapability{
			Primitives:    []string{},
			NativeMetrics: []SystemOneEvaluationNativeMetric{},
		},
	}
	if reg == nil {
		return item
	}
	adapter, ok := reg.Lookup(inst.Adapter)
	if !ok {
		return item
	}
	caps, err := adapter.Capabilities(systemoneprovider.InstanceView{
		Name:     inst.Name,
		Revision: inst.Revision,
		Model:    inst.Model,
		Endpoint: inst.Endpoint,
		Location: inst.Location,
		Options:  inst.Options,
	})
	if err != nil {
		return item
	}

	primitives := make([]string, 0, len(caps.Primitives))
	for prim, lim := range caps.Primitives {
		if !lim.Supported {
			continue
		}
		primitives = append(primitives, prim)
	}
	sort.Strings(primitives)

	effMaxTokens := caps.MaxInputTokens
	if inst.Limits.MaxInputTokens > 0 && (effMaxTokens <= 0 || inst.Limits.MaxInputTokens < effMaxTokens) {
		effMaxTokens = inst.Limits.MaxInputTokens
	}

	nativeMetrics := make([]SystemOneEvaluationNativeMetric, 0, len(caps.NativeMetrics))
	for _, m := range caps.NativeMetrics {
		nativeMetrics = append(nativeMetrics, SystemOneEvaluationNativeMetric{
			Name:        m.Name,
			Unit:        m.Unit,
			Min:         m.Min,
			Max:         m.Max,
			HigherMeans: m.HigherMeans,
		})
	}

	item.Capabilities = SystemOneEvaluationInstanceCapability{
		Primitives:             primitives,
		MaxQuestionsPerRequest: effectiveEvaluationMaxQuestionsPerRequest(caps.MaxQuestionsPerRequest),
		MaxInputTokens:         effMaxTokens,
		ReturnsDistribution:    caps.ReturnsDistribution,
		NativeMetrics:          nativeMetrics,
	}
	return item
}

// handleProjectSystemOneEvaluationInstances handles
// GET /api/v1/projects/{projectId}/system-one/evaluation-instances
// (ptone/scion#10139, design §4.7).
//
// Enforces the exact same experiment gate, authentication, project resolution,
// cross-project agent isolation, permission (system_one.evaluate), and project
// opt-in / caller-kind ordering as handleProjectSystemOneEvaluate.
// Credential-free: performs zero provider calls and zero secret reads.
func (s *Server) handleProjectSystemOneEvaluationInstances(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	// Step 1: Experiment gate (404 when either hub.system_one or hub.system_one_evaluate is off).
	if !s.experimentEnabled(experiments.SystemOne) || !s.experimentEnabled(experiments.SystemOneEvaluate) {
		NotFound(w, "Endpoint")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Step 2: Authentication, project resolution, cross-project agent isolation, and authz.
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		Unauthorized(w)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Project isolation runs before authorization so a cross-project agent
	// caller gets 404 and is not told the project exists (design §4.6).
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if project.ID != agentIdent.ProjectID() {
			NotFound(w, "Project")
			return
		}
	}

	if !s.authorize(w, r, projectResource(project), ActionEvaluate) {
		return
	}

	// Step 3: Project opt-in via EffectiveSystemOneEvaluationConfig and caller kind vs mode.
	cfg, err := s.EffectiveSystemOneEvaluationConfig(ctx, project)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	callerKind := systemOneEvaluateCallerKind(ctx, identity)
	if !systemOneEvaluateModeAllowsCaller(cfg.Mode, callerKind) {
		writeError(w, http.StatusForbidden, ErrCodeEvaluationNotEnabled,
			"standalone System One evaluation is not enabled for this caller in this project", nil)
		return
	}

	// Step 4: Project each enabled, hub-credentialed instance in the effective set.
	reg := s.SystemOneProviderRegistry()
	items := make([]SystemOneEvaluationInstanceItem, 0, len(cfg.Instances))
	for _, name := range cfg.Instances {
		inst, err := s.store.GetSystemOneInstanceByName(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if inst == nil || !inst.Enabled || !systemoneprovider.IsHubScopedCredentialOptions(inst.Options) {
			continue
		}
		items = append(items, toSystemOneEvaluationInstanceItem(reg, inst, name == cfg.DefaultInstance))
	}

	writeJSON(w, http.StatusOK, SystemOneEvaluationInstancesResponse{
		V:         SystemOneEvaluateVersion,
		Instances: items,
	})
}
