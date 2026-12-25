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

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBrokerWorkloads_EligibilityMatrixAndValidation(t *testing.T) {
	// Legacy/unspecified defaults to agent-only.
	assert.True(t, BrokerWorkloadEligible(nil, nil, BrokerWorkloadAgents))
	assert.False(t, BrokerWorkloadEligible(nil, nil, BrokerWorkloadDesktops))

	// Explicit empty enabled set stays empty (never silently enables agents).
	assert.False(t, BrokerWorkloadEligible([]string{"agents", "desktops"}, []string{}, BrokerWorkloadAgents))
	assert.False(t, BrokerWorkloadEligible([]string{"agents", "desktops"}, []string{}, BrokerWorkloadDesktops))

	// Desktop-only opt-in.
	assert.True(t, BrokerWorkloadEligible([]string{"desktops"}, []string{"desktops"}, BrokerWorkloadDesktops))
	assert.False(t, BrokerWorkloadEligible([]string{"desktops"}, []string{"desktops"}, BrokerWorkloadAgents))

	// Supported both, enabled agents-only -> desktops rejected.
	assert.True(t, BrokerWorkloadEligible([]string{"agents", "desktops"}, []string{"agents"}, BrokerWorkloadAgents))
	assert.False(t, BrokerWorkloadEligible([]string{"agents", "desktops"}, []string{"agents"}, BrokerWorkloadDesktops))

	// Validation rejects unknown and duplicate workload names.
	errs := ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{{
		Key:                "desk-1",
		Name:               "Desktop Broker",
		RuntimeTarget:      &V1RuntimeTargetConfig{Type: RuntimeTargetTypeDocker},
		SupportedWorkloads: []string{"desktops", "desktops", "unknown"},
		EnabledWorkloads:   []string{"desktops"},
	}})
	assert.Len(t, errs, 2)
}
