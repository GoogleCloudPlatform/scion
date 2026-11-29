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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SourceKindPolicy declares provider-specific dispatcher behaviour for a
// trigger source kind so trigger.Dispatcher holds no provider-specific
// branches or literals.
type SourceKindPolicy struct {
	// Enabled reports whether events for this source kind may be drained.
	// When nil and ExperimentName is non-empty, the dispatcher checks
	// Core.Experiment(ExperimentName). When both are unset, the source kind
	// is always enabled.
	Enabled func(ctx context.Context) bool
	// ExperimentName is an optional experiment flag name checked through
	// Core.Experiment when Enabled is nil.
	ExperimentName string
	// RequiresAssociationAuth causes the dispatcher to run SourceAuthorizer
	// once per event before enrichment, rule evaluation, or firing, failing
	// closed if Core does not implement SourceAuthorizer.
	RequiresAssociationAuth bool
	// MatchesAnySourceID causes active-trigger lookup to match rules stored
	// with source_id = "" ("any associated resource in the project") alongside
	// exact ev.SourceID matches.
	MatchesAnySourceID bool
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
		store.TriggerSourceKindWebhook: {},
	}
	actionPolicyMu = sync.RWMutex{}
	actionPolicies = map[string]ActionPolicy{
		store.TriggerActionDispatchAgent: {SubjectToPreFireGuards: true},
	}
)

// RegisterSourceKind registers dispatcher policy for a trigger source kind.
// Subsequent calls for the same kind replace the previous registration.
func RegisterSourceKind(kind string, p SourceKindPolicy) {
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	sourceKindPolicyMu.Lock()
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
