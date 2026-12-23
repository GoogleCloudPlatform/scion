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

package voice

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestParseProactiveRecipient(t *testing.T) {
	uid := uuid.NewString()
	got, err := ParseProactiveRecipient("voice-delegate:" + uid)
	require.NoError(t, err)
	require.Equal(t, uid, got)

	for _, bad := range []string{
		"",
		uid,
		"user:" + uid,
		"voice-delegate:",
		"voice-delegate:alice@example.com",
		"voice-delegate:not-a-uuid",
		"delegate:" + uid,
	} {
		_, err := ParseProactiveRecipient(bad)
		require.ErrorIs(t, err, ErrProactiveAddrMalformed, "input=%q", bad)
	}
}

func TestSanitizeProactiveSummary(t *testing.T) {
	got, err := SanitizeProactiveSummary("  Build failed\non\ttest\uE000\x07  ")
	require.NoError(t, err)
	require.Equal(t, "Build failed on test", got)

	_, err = SanitizeProactiveSummary("   \x00\uE001  ")
	require.ErrorIs(t, err, ErrProactiveInvalidInput)

	_, err = SanitizeProactiveSummary(strings.Repeat("a", 181))
	require.ErrorIs(t, err, ErrProactiveInvalidInput)

	exact, err := SanitizeProactiveSummary(strings.Repeat("a", 180))
	require.NoError(t, err)
	require.Len(t, exact, 180)
}

func TestEvaluatePreferencesEligibility(t *testing.T) {
	projID := uuid.NewString()
	agentID := uuid.NewString()
	agent := &store.Agent{ID: agentID, ProjectID: projID}

	// Default disabled -> false.
	prefs := store.DefaultVoiceProactivePreferences(uuid.NewString())
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))

	// Enabled with project_scope=none -> still false (never silently grants all).
	prefs.Enabled = true
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))

	// Enabled with project_scope=selected requires matching project.
	prefs.ProjectScope = store.VoiceProactiveProjectScopeSelected
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))
	prefs.AllowedProjectIDs = []string{projID}
	require.True(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))

	// Muted agent is denied even when in allowed project.
	prefs.MutedAgentIDs = []string{agentID}
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))
	prefs.MutedAgentIDs = nil

	// Agent scope=selected requires matching agent.
	prefs.AgentScope = store.VoiceProactiveAgentScopeSelected
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))
	prefs.AllowedAgentIDs = []string{agentID}
	require.True(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))

	// Category filtering.
	prefs.AllowedCategories = []string{store.VoiceProactiveCategoryCompletion}
	require.False(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryBlocker))
	require.True(t, EvaluatePreferencesEligibility(prefs, agent, store.VoiceProactiveCategoryCompletion))
}

func TestIsVerifiedTimezone(t *testing.T) {
	require.True(t, IsVerifiedTimezone("America/Los_Angeles"))
	require.True(t, IsVerifiedTimezone("UTC"))
	require.False(t, IsVerifiedTimezone(""))
	require.False(t, IsVerifiedTimezone("Local"))
	require.False(t, IsVerifiedTimezone("Not/A_Zone"))
}
