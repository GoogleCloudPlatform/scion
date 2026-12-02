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

package trigger_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestSourceKindPolicy_CheckExperiments(t *testing.T) {
	t.Run("no experiments configured returns true even with nil checker", func(t *testing.T) {
		p := trigger.SourceKindPolicy{}
		assert.True(t, p.CheckExperiments(nil))
	})

	t.Run("nil checker fails closed when experiments configured", func(t *testing.T) {
		p := trigger.SourceKindPolicy{ExperimentName: "exp.a"}
		assert.False(t, p.CheckExperiments(nil))

		p2 := trigger.SourceKindPolicy{RequiredExperiments: []string{"exp.a"}}
		assert.False(t, p2.CheckExperiments(nil))
	})

	t.Run("single ExperimentName", func(t *testing.T) {
		p := trigger.SourceKindPolicy{ExperimentName: "exp.a"}
		assert.True(t, p.CheckExperiments(func(name string) bool { return name == "exp.a" }))
		assert.False(t, p.CheckExperiments(func(string) bool { return false }))
	})

	t.Run("multiple RequiredExperiments require all enabled", func(t *testing.T) {
		p := trigger.SourceKindPolicy{
			ExperimentName:      "exp.b",
			RequiredExperiments: []string{"exp.a", "exp.b", "exp.c"},
		}
		enabled := map[string]bool{"exp.a": true, "exp.b": true, "exp.c": true}
		assert.True(t, p.CheckExperiments(func(name string) bool { return enabled[name] }))

		enabled["exp.c"] = false
		assert.False(t, p.CheckExperiments(func(name string) bool { return enabled[name] }))
	})
}

func TestSourceKindPolicy_ExperimentDisabledMessage(t *testing.T) {
	p := trigger.SourceKindPolicy{
		ExperimentName: "hub.example_triggers",
		DisplayName:    "Example",
	}
	assert.Equal(t,
		"Example triggers require the hub.example_triggers experiment to be enabled",
		p.ExperimentDisabledMessage("example"),
	)

	pFallbackKind := trigger.SourceKindPolicy{
		RequiredExperiments: []string{"hub.triggers", "hub.custom_triggers"},
	}
	assert.Equal(t,
		"custom triggers require the hub.custom_triggers experiment to be enabled",
		pFallbackKind.ExperimentDisabledMessage("custom"),
	)

	pNoExp := trigger.SourceKindPolicy{DisplayName: "Custom"}
	assert.Equal(t, "Custom triggers are disabled", pNoExp.ExperimentDisabledMessage("custom"))
}

func TestSourceKindPolicy_LookupAndAuthoringOrder(t *testing.T) {
	_, ok := trigger.LookupSourceKind("unknown-source-kind-xyz")
	assert.False(t, ok)

	webhookPolicy, ok := trigger.LookupSourceKind(store.TriggerSourceKindWebhook)
	require.True(t, ok)
	assert.Equal(t, store.TriggerSourceKindWebhook, webhookPolicy.MetricsLabel)
	assert.True(t, webhookPolicy.AuthoringSupported)

	// Register a temporary authoring-supported source kind and verify its fields
	// and order preservation via RegisterTestSourceKind.
	const testKind = "test-ext-policy-kind"
	trigger.RegisterTestSourceKind(t, testKind, trigger.SourceKindPolicy{
		ReplayProtected:           true,
		VerifiedLabel:             func(*hubfire.FireEvent) string { return "custom-hmac" },
		MetricsLabel:              testKind,
		AuthoringSupported:        true,
		DisplayName:               "TestExt",
		FrameSourceLabel:          "TestExt App",
		AgentCallerSelfTargetOnly: true,
	})

	p, ok := trigger.LookupSourceKind(testKind)
	require.True(t, ok)
	assert.True(t, p.ReplayProtected)
	require.NotNil(t, p.VerifiedLabel)
	assert.Equal(t, "custom-hmac", p.VerifiedLabel(nil))
	assert.Equal(t, testKind, p.MetricsLabel)
	assert.True(t, p.AuthoringSupported)
	assert.Equal(t, "TestExt", p.DisplayName)
	assert.Equal(t, "TestExt App", p.FrameSourceLabel)
	assert.True(t, p.AgentCallerSelfTargetOnly)

	kinds := trigger.SupportedAuthoringSourceKinds()
	require.NotEmpty(t, kinds)
	assert.Equal(t, store.TriggerSourceKindWebhook, kinds[0], "webhook must remain first in supported authoring order")
	assert.Contains(t, kinds, testKind)
}

func testVerifiedLabelA(*hubfire.FireEvent) string { return "a" }
func testVerifiedLabelB(*hubfire.FireEvent) string { return "b" }

func TestSourceKindPolicy_ConflictPanicsAndIdempotentNoOp(t *testing.T) {
	const kind = "test-conflict-kind"
	policy := trigger.SourceKindPolicy{
		ExperimentName:      "exp.x",
		RequiredExperiments: []string{"exp.triggers", "exp.x"},
		ReplayProtected:     true,
		VerifiedLabel:       testVerifiedLabelA,
		MetricsLabel:        kind,
		AuthoringSupported:  true,
		DisplayName:         "ConflictTest",
	}
	trigger.RegisterTestSourceKind(t, kind, policy)

	// Re-registering an identical policy is a no-op.
	assert.NotPanics(t, func() {
		trigger.RegisterSourceKind(kind, policy)
	})

	// Changing a value field panics.
	conflictingVal := policy
	conflictingVal.ReplayProtected = false
	assert.Panics(t, func() {
		trigger.RegisterSourceKind(kind, conflictingVal)
	})

	// Changing a function hook panics.
	conflictingFn := policy
	conflictingFn.VerifiedLabel = testVerifiedLabelB
	assert.Panics(t, func() {
		trigger.RegisterSourceKind(kind, conflictingFn)
	})
}

//go:noinline
func makeLabelClosure(label string) func(*hubfire.FireEvent) string {
	return func(*hubfire.FireEvent) string { return label }
}

// TestSourceKindPolicy_ClosureCaptureLimitDocumented documents why closure
// hooks are banned by RegisterSourceKind: reflect.Value.Pointer() returns the
// closure's underlying code pointer, so two closures instantiated from the same
// function literal with different captured state compare equal and the second
// registration is silently ignored as an idempotent no-op instead of panicking
// as a conflict. Production registrations must therefore pass top-level package
// functions (not closures capturing state).
func TestSourceKindPolicy_ClosureCaptureLimitDocumented(t *testing.T) {
	const kind = "test-closure-limit-kind"
	p1 := trigger.SourceKindPolicy{VerifiedLabel: makeLabelClosure("alpha")}
	p2 := trigger.SourceKindPolicy{VerifiedLabel: makeLabelClosure("beta")}

	trigger.RegisterTestSourceKind(t, kind, p1)
	assert.NotPanics(t, func() {
		trigger.RegisterSourceKind(kind, p2)
	}, "closures from the same literal share a code pointer and are silently treated as equal; hooks must be top-level functions")
}
