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
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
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
	// NonDispatchMessageOnly restricts triggers for this source kind to
	// non-dispatch, non-wake message actions only (rejecting all non-message
	// action types, offline="start" message actions, and wake=true on create,
	// update, and fire).
	NonDispatchMessageOnly bool
	// AlwaysCheckRecordedAuthority causes the evaluator to run
	// RecordedAuthorityChecker before firing every candidate trigger for this
	// source kind, even when the trigger has no System One rules.
	AlwaysCheckRecordedAuthority bool
	// HideStoredEvents prevents stored trigger_events of this source kind from
	// being listed via GET /trigger-events, fetched via GET /trigger-events/{id},
	// or replayed by eventId via POST /triggers/simulate.
	HideStoredEvents bool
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

func funcPtrEqual(a, b any) bool {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	aNil := !va.IsValid() || va.IsNil()
	bNil := !vb.IsValid() || vb.IsNil()
	if aNil || bNil {
		return aNil == bNil
	}
	return va.Pointer() == vb.Pointer()
}

// sourceKindPolicyEqual reports whether a and b declare the exact same
// SourceKindPolicy. Value and slice fields are compared by value; hook
// functions are compared by function pointer (nil == nil) so idempotent
// re-registration from the same registration function is a no-op while any
// conflicting policy or callback panics.
func sourceKindPolicyEqual(a, b SourceKindPolicy) bool {
	return funcPtrEqual(a.Enabled, b.Enabled) &&
		a.ExperimentName == b.ExperimentName &&
		slices.Equal(a.RequiredExperiments, b.RequiredExperiments) &&
		a.RequiresAssociationAuth == b.RequiresAssociationAuth &&
		a.MatchesAnySourceID == b.MatchesAnySourceID &&
		a.ReplayProtected == b.ReplayProtected &&
		funcPtrEqual(a.VerifiedLabel, b.VerifiedLabel) &&
		a.MetricsLabel == b.MetricsLabel &&
		a.AuthoringSupported == b.AuthoringSupported &&
		a.DisplayName == b.DisplayName &&
		a.FrameSourceLabel == b.FrameSourceLabel &&
		a.AgentCallerSelfTargetOnly == b.AgentCallerSelfTargetOnly &&
		a.NonDispatchMessageOnly == b.NonDispatchMessageOnly &&
		a.AlwaysCheckRecordedAuthority == b.AlwaysCheckRecordedAuthority &&
		a.HideStoredEvents == b.HideStoredEvents
}

// RegisterSourceKind registers dispatcher and hub policy for a trigger source
// kind. Re-registering an identical policy for the same kind is a no-op;
// registering a conflicting policy for an already-registered kind panics.
//
// Hook functions (Enabled, VerifiedLabel) MUST be top-level package functions
// (not closures capturing state or bound method values) because identical-
// registration detection compares function code pointers
// (reflect.Value.Pointer()).
func RegisterSourceKind(kind string, p SourceKindPolicy) {
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	sourceKindPolicyMu.Lock()
	defer sourceKindPolicyMu.Unlock()
	if existing, exists := sourceKindPolicies[k]; exists {
		if sourceKindPolicyEqual(existing, p) {
			return
		}
		panic(fmt.Sprintf("trigger: conflicting SourceKindPolicy registration for source kind %q", k))
	}
	sourceKindOrder = append(sourceKindOrder, k)
	sourceKindPolicies[k] = p
}

// TestCleanup is satisfied by *testing.T, *testing.B, and testing.TB without
// importing package testing into production binaries.
type TestCleanup interface {
	Helper()
	Cleanup(func())
}

// RegisterTestSourceKind installs p for kind for the duration of test t and
// restores the previous registry state (including registration order) in
// t.Cleanup. It allows tests to register or override source kinds without
// triggering RegisterSourceKind's conflict panic or leaking global state.
func RegisterTestSourceKind(t TestCleanup, kind string, p SourceKindPolicy) {
	t.Helper()
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	sourceKindPolicyMu.Lock()
	prev, hadPrev := sourceKindPolicies[k]
	prevOrder := append([]string(nil), sourceKindOrder...)
	if !hadPrev {
		sourceKindOrder = append(sourceKindOrder, k)
	}
	sourceKindPolicies[k] = p
	sourceKindPolicyMu.Unlock()

	t.Cleanup(func() {
		sourceKindPolicyMu.Lock()
		if hadPrev {
			sourceKindPolicies[k] = prev
		} else {
			delete(sourceKindPolicies, k)
		}
		sourceKindOrder = prevOrder
		sourceKindPolicyMu.Unlock()
	})
}

// RegisterTestActionPolicy installs p for actionType for the duration of test t
// and restores the previous action policy in t.Cleanup.
func RegisterTestActionPolicy(t TestCleanup, actionType string, p ActionPolicy) {
	t.Helper()
	at := strings.TrimSpace(actionType)
	if at == "" {
		return
	}
	actionPolicyMu.Lock()
	prev, hadPrev := actionPolicies[at]
	actionPolicies[at] = p
	actionPolicyMu.Unlock()

	t.Cleanup(func() {
		actionPolicyMu.Lock()
		if hadPrev {
			actionPolicies[at] = prev
		} else {
			delete(actionPolicies, at)
		}
		actionPolicyMu.Unlock()
	})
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

// HiddenStoredEventSourceKinds returns all registered source kinds that
// declare HideStoredEvents, in deterministic registration order.
func HiddenStoredEventSourceKinds() []string {
	sourceKindPolicyMu.RLock()
	defer sourceKindPolicyMu.RUnlock()
	var out []string
	for _, k := range sourceKindOrder {
		if sourceKindPolicies[k].HideStoredEvents {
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

// ActionIsDispatchClass reports whether act can create an agent (either a
// dispatch_agent action or a message action with offline="start").
func ActionIsDispatchClass(act store.TriggerAction) bool {
	switch strings.TrimSpace(act.Type) {
	case store.TriggerActionDispatchAgent:
		return true
	case store.TriggerActionMessage:
		if strings.TrimSpace(act.Payload) == "" {
			return false
		}
		var p struct {
			Offline string `json:"offline"`
		}
		return json.Unmarshal([]byte(act.Payload), &p) == nil && strings.TrimSpace(p.Offline) == "start"
	default:
		return false
	}
}

// ActionsHaveDispatchClass reports whether any action in actions is dispatch-class.
func ActionsHaveDispatchClass(actions []store.TriggerAction) bool {
	for _, a := range actions {
		if ActionIsDispatchClass(a) {
			return true
		}
	}
	return false
}

// ActionRequiresReplayProtection reports whether act requires a replay-protected
// event source (dispatch-class actions and exec actions).
func ActionRequiresReplayProtection(act store.TriggerAction) bool {
	return ActionIsDispatchClass(act) || strings.TrimSpace(act.Type) == store.TriggerActionExec
}

// ActionsRequireReplayProtection reports whether any action in actions requires
// a replay-protected event source.
func ActionsRequireReplayProtection(actions []store.TriggerAction) bool {
	for _, a := range actions {
		if ActionRequiresReplayProtection(a) {
			return true
		}
	}
	return false
}

// ActionSubjectToPreFireGuards reports whether act is subject to pre-fire
// replay/loop guards (such as stale-event refusal and source PreFireRefuser
// checks). Dispatch-class actions (including message with offline="start") are
// always guarded; passive notification actions (message without offline="start")
// return false.
func ActionSubjectToPreFireGuards(act store.TriggerAction) bool {
	if ActionIsDispatchClass(act) {
		return true
	}
	actionPolicyMu.RLock()
	p := actionPolicies[act.Type]
	actionPolicyMu.RUnlock()
	return p.SubjectToPreFireGuards
}
