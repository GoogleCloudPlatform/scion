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

package trigger

import (
	"context"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SourceKindPolicy declares provider-specific dispatcher and hub behaviour for
// a trigger source kind so neutral trigger and hub code holds no
// provider-specific branches or literals.
type SourceKindPolicy struct {
	// Enabled reports whether events for this source kind may be drained.
	// When nil and RequiredExperiments or ExperimentName is non-empty, callers
	// check those experiments. When all are unset, the source kind is always
	// enabled.
	Enabled func(ctx context.Context) bool
	// ExperimentName is an optional experiment flag name checked through
	// Core.Experiment when Enabled is nil.
	ExperimentName string
	// RequiredExperiments lists all experiment flag names that must be enabled
	// for this source kind when Enabled is nil. When non-empty, every listed
	// experiment (and ExperimentName, if also set) must be enabled.
	RequiredExperiments []string
	// RequiresAssociationAuth causes the dispatcher to run SourceAuthorizer
	// once per event before enrichment, rule evaluation, or firing, failing
	// closed if Core does not implement SourceAuthorizer.
	RequiresAssociationAuth bool
	// MatchesAnySourceID causes active-trigger lookup to match rules stored
	// with source_id = "" ("any associated resource in the project") alongside
	// exact ev.SourceID matches.
	MatchesAnySourceID bool
	// ReplayProtected reports whether this source kind provides source-level
	// replay protection sufficient for agent-creating or command-executing
	// actions (Stage 2 §7.3). Webhook endpoints use per-endpoint checks in
	// SourceReplayProtected instead of this static flag.
	ReplayProtected bool
	// VerifiedLabel optionally maps a FireEvent for this source kind to its
	// canonical integrity label (e.g. ExternalVerifiedGitHubHMACSHA256Projected).
	// When nil, callers fall back to the webhook signature_mode mapping.
	VerifiedLabel func(ev *hubfire.FireEvent) string
	// MetricsLabel is the closed-set Prometheus/OTel source_kind label emitted
	// for this source kind. Empty falls back to "other" so metrics labels
	// remain strictly bounded.
	MetricsLabel string
	// AuthoringSupported reports whether triggers may be authored with this
	// source kind. SupportedAuthoringSourceKinds returns kinds with this flag
	// set in registration order.
	AuthoringSupported bool
	// DisplayName is the human-readable provider name used in user-facing
	// experiment-disabled and active-trigger-limit error messages.
	DisplayName string
	// FrameSourceLabel is the optional Source line emitted in dispatch_agent
	// prompt framing trailers (e.g. "GitHub App").
	FrameSourceLabel string
	// AgentCallerSelfTargetOnly restricts agent callers authoring message
	// triggers for this source kind to target only themselves.
	AgentCallerSelfTargetOnly bool
}

// CheckExperiments reports whether all experiment gates declared on p are
// enabled according to checkFn. When checkFn is nil, it returns false if any
// experiment gate is configured and true otherwise.
func (p SourceKindPolicy) CheckExperiments(checkFn func(string) bool) bool {
	if p.ExperimentName == "" && len(p.RequiredExperiments) == 0 {
		return true
	}
	if checkFn == nil {
		return false
	}
	if p.ExperimentName != "" && !checkFn(p.ExperimentName) {
		return false
	}
	for _, name := range p.RequiredExperiments {
		if name != "" && !checkFn(name) {
			return false
		}
	}
	return true
}

// ExperimentDisabledMessage returns the user-facing validation message when a
// source kind's experiment gate is disabled.
func (p SourceKindPolicy) ExperimentDisabledMessage(kind string) string {
	name := strings.TrimSpace(p.DisplayName)
	if name == "" {
		name = strings.TrimSpace(kind)
	}
	exp := strings.TrimSpace(p.ExperimentName)
	if exp == "" && len(p.RequiredExperiments) > 0 {
		exp = strings.TrimSpace(p.RequiredExperiments[len(p.RequiredExperiments)-1])
	}
	if exp == "" {
		return name + " triggers are disabled"
	}
	return name + " triggers require the " + exp + " experiment to be enabled"
}

// ActionPolicy declares dispatcher behaviour for a registered trigger action.
type ActionPolicy struct {
	// SubjectToPreFireGuards reports whether the action is subject to pre-fire
	// replay/loop guards (stale-event refusal and PreFireRefuser checks).
	SubjectToPreFireGuards bool
}

var (
	sourceKindPolicyMu sync.RWMutex
	sourceKindPolicies = map[string]SourceKindPolicy{
		store.TriggerSourceKindWebhook: {
			MetricsLabel:       store.TriggerSourceKindWebhook,
			AuthoringSupported: true,
		},
	}
	sourceKindOrder = []string{
		store.TriggerSourceKindWebhook,
	}
	actionPolicyMu = sync.RWMutex{}
	actionPolicies = map[string]ActionPolicy{
		store.TriggerActionDispatchAgent: {SubjectToPreFireGuards: true},
	}
)

// RegisterSourceKind registers dispatcher and hub policy for a trigger source
// kind. Subsequent calls for the same kind replace the previous registration
// while preserving its original registration order.
func RegisterSourceKind(kind string, p SourceKindPolicy) {
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	sourceKindPolicyMu.Lock()
	if _, exists := sourceKindPolicies[k]; !exists {
		sourceKindOrder = append(sourceKindOrder, k)
	}
	sourceKindPolicies[k] = p
	sourceKindPolicyMu.Unlock()
}

// LookupSourceKind returns the registered SourceKindPolicy for kind, if any.
func LookupSourceKind(kind string) (SourceKindPolicy, bool) {
	sourceKindPolicyMu.RLock()
	p, ok := sourceKindPolicies[kind]
	sourceKindPolicyMu.RUnlock()
	return p, ok
}

// SupportedAuthoringSourceKinds returns all registered source kinds that
// declare AuthoringSupported, in deterministic registration order.
func SupportedAuthoringSourceKinds() []string {
	sourceKindPolicyMu.RLock()
	defer sourceKindPolicyMu.RUnlock()
	out := make([]string, 0, len(sourceKindOrder))
	for _, k := range sourceKindOrder {
		if sourceKindPolicies[k].AuthoringSupported {
			out = append(out, k)
		}
	}
	return out
}

// RegisterActionPolicy registers dispatcher policy for an action type.
func RegisterActionPolicy(actionType string, p ActionPolicy) {
	t := strings.TrimSpace(actionType)
	if t == "" {
		return
	}
	actionPolicyMu.Lock()
	actionPolicies[t] = p
	actionPolicyMu.Unlock()
}

// ActionSubjectToPreFireGuards reports whether actionType is subject to
// pre-fire replay/loop guards (such as stale-event refusal and source
// PreFireRefuser checks). Passive notification actions (message) return false.
func ActionSubjectToPreFireGuards(actionType string) bool {
	actionPolicyMu.RLock()
	p := actionPolicies[actionType]
	actionPolicyMu.RUnlock()
	return p.SubjectToPreFireGuards
}
