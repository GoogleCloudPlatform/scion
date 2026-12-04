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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentDelegationHooks_CompleteRequiresAdmissionFor proves that
// AgentDelegationHooks.complete() fails closed when AdmissionFor (or any
// other hook) is nil (A3-p2a review O1).
func TestAgentDelegationHooks_CompleteRequiresAdmissionFor(t *testing.T) {
	full := func() AgentDelegationHooks {
		return AgentDelegationHooks{
			Enabled:          func() bool { return true },
			Audience:         func() string { return "hub" },
			ReservedIdentity: func(string) bool { return false },
			Standing:         func(context.Context, string) error { return nil },
			Policy:           func() (opsettings.AgentDelegationPolicySettings, error) { return opsettings.AgentDelegationPolicySettings{}, nil },
			AdmissionFor:     func(string, DelegatedRouteID) (AgentDelegationAdmission, bool) { return AgentDelegationAdmission{}, true },
			Now:              time.Now,
		}
	}

	require.True(t, full().complete(), "all hooks populated must report complete")

	cases := []struct {
		name  string
		clear func(*AgentDelegationHooks)
	}{
		{"nil_AdmissionFor", func(h *AgentDelegationHooks) { h.AdmissionFor = nil }},
		{"nil_Enabled", func(h *AgentDelegationHooks) { h.Enabled = nil }},
		{"nil_Audience", func(h *AgentDelegationHooks) { h.Audience = nil }},
		{"nil_ReservedIdentity", func(h *AgentDelegationHooks) { h.ReservedIdentity = nil }},
		{"nil_Standing", func(h *AgentDelegationHooks) { h.Standing = nil }},
		{"nil_Policy", func(h *AgentDelegationHooks) { h.Policy = nil }},
		{"nil_Now", func(h *AgentDelegationHooks) { h.Now = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := full()
			tc.clear(&h)
			assert.False(t, h.complete(), "complete() must fail closed when %s", tc.name)
		})
	}
}
