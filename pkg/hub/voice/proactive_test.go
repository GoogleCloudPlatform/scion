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
	"time"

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
	got, err := SanitizeProactiveSummary("  Build failed\non\ttest\uE000\x07\u202E\u2066\u2069\u200B  ")
	require.NoError(t, err)
	require.Equal(t, "Build failed on test", got)

	_, err = SanitizeProactiveSummary("   \x00\uE001\u202E\u200B  ")
	require.ErrorIs(t, err, ErrProactiveInvalidInput)

	_, err = SanitizeProactiveSummary(strings.Repeat("a", 181))
	require.ErrorIs(t, err, ErrProactiveInvalidInput)

	exact, err := SanitizeProactiveSummary(strings.Repeat("a", 180))
	require.NoError(t, err)
	require.Len(t, exact, 180)
}

func TestValidateProactiveInput_RejectsDecisionIDOnNonDecisionAndStripsTopicFormatChars(t *testing.T) {
	for _, kind := range []string{store.VoiceProactiveCategoryBlocker, store.VoiceProactiveCategoryCompletion} {
		_, err := ValidateProactiveInput(&ProactiveUpdateInput{
			Kind:       kind,
			State:      store.VoiceProactiveTopicOpen,
			Summary:    "Done",
			DecisionID: uuid.NewString(),
		})
		require.ErrorIs(t, err, ErrProactiveInvalidInput, "kind=%s must reject decision_id", kind)
	}

	cleaned, err := ValidateProactiveInput(&ProactiveUpdateInput{
		Kind:    store.VoiceProactiveCategoryBlocker,
		Topic:   "rel\u202Eease-\u2066block\u200Ber",
		State:   store.VoiceProactiveTopicOpen,
		Summary: "Blocked\u202E on tests",
	})
	require.NoError(t, err)
	require.Equal(t, "release-blocker", cleaned.Topic)
	require.Equal(t, "Blocked on tests", cleaned.Summary)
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

func TestApplyProactiveUpdateAction_TransitionTable(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	future := now.Add(24 * time.Hour)
	past := now.Add(-time.Hour)

	// Disallowed actions on terminal rows (resolved, superseded, expired, and past-ExpiresAt).
	terminalCases := []struct {
		name      string
		status    string
		topic     string
		expiresAt time.Time
	}{
		{"resolved", store.VoiceProactiveStatusResolved, store.VoiceProactiveTopicResolved, future},
		{"superseded", store.VoiceProactiveStatusSuperseded, store.VoiceProactiveTopicSuperseded, future},
		{"expired_status", store.VoiceProactiveStatusExpired, store.VoiceProactiveTopicOpen, future},
		{"past_expires_at", store.VoiceProactiveStatusPending, store.VoiceProactiveTopicOpen, past},
		{"spoken_on_closed_resolved_topic", store.VoiceProactiveStatusSpoken, store.VoiceProactiveTopicResolved, future},
		{"interrupted_on_closed_superseded_topic", store.VoiceProactiveStatusInterrupted, store.VoiceProactiveTopicSuperseded, future},
		{"dismissed_on_closed_resolved_topic", store.VoiceProactiveStatusDismissed, store.VoiceProactiveTopicResolved, future},
		{"dismissed_on_closed_superseded_topic", store.VoiceProactiveStatusDismissed, store.VoiceProactiveTopicSuperseded, future},
	}

	for _, tc := range terminalCases {
		t.Run(tc.name, func(t *testing.T) {
			row := &store.VoiceProactiveUpdate{
				ID:             uuid.NewString(),
				DeliveryStatus: tc.status,
				TopicState:     tc.topic,
				ExpiresAt:      tc.expiresAt,
			}
			for _, disallowed := range []string{"later", "dismiss", "undo_dismiss", "play"} {
				_, err := ApplyProactiveUpdateAction(row, disallowed, "1h", now)
				require.ErrorIs(t, err, ErrProactiveActionConflict, "action=%s on %s", disallowed, tc.name)
			}

			// mark_seen and mute_source are allowed on terminal rows without mutating delivery_status.
			seen, err := ApplyProactiveUpdateAction(row, "mark_seen", "", now)
			require.NoError(t, err)
			require.Equal(t, tc.status, seen.DeliveryStatus)
			require.NotNil(t, seen.SeenAt)

			muted, err := ApplyProactiveUpdateAction(row, "mute_source", "", now)
			require.NoError(t, err)
			require.Equal(t, tc.status, muted.DeliveryStatus)
			require.NotNil(t, muted.ActedOnAt)
		})
	}

	// undo_dismiss on a dismissed row with topic_state == "resolved" fails with ErrProactiveActionConflict.
	dismissedResolved := &store.VoiceProactiveUpdate{
		ID:             uuid.NewString(),
		DeliveryStatus: store.VoiceProactiveStatusDismissed,
		TopicState:     store.VoiceProactiveTopicResolved,
		ExpiresAt:      future,
	}
	_, err := ApplyProactiveUpdateAction(dismissedResolved, "undo_dismiss", "", now)
	require.ErrorIs(t, err, ErrProactiveActionConflict)

	// undo_dismiss on an expired dismissed row fails with ErrProactiveActionConflict.
	dismissedExpired := &store.VoiceProactiveUpdate{
		ID:             uuid.NewString(),
		DeliveryStatus: store.VoiceProactiveStatusDismissed,
		TopicState:     store.VoiceProactiveTopicOpen,
		ExpiresAt:      past,
	}
	_, err = ApplyProactiveUpdateAction(dismissedExpired, "undo_dismiss", "", now)
	require.ErrorIs(t, err, ErrProactiveActionConflict)

	// undo_dismiss on an open unexpired dismissed row restores to card_only.
	dismissedOpen := &store.VoiceProactiveUpdate{
		ID:             uuid.NewString(),
		DeliveryStatus: store.VoiceProactiveStatusDismissed,
		TopicState:     store.VoiceProactiveTopicOpen,
		ExpiresAt:      future,
	}
	restored, err := ApplyProactiveUpdateAction(dismissedOpen, "undo_dismiss", "", now)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusCardOnly, restored.DeliveryStatus)
	require.Nil(t, restored.DismissedAt)

	// Active statuses allow later, dismiss, play.
	for _, st := range []string{
		store.VoiceProactiveStatusPending,
		store.VoiceProactiveStatusClaiming,
		store.VoiceProactiveStatusCatchUp,
		store.VoiceProactiveStatusCardOnly,
		store.VoiceProactiveStatusSnoozed,
		store.VoiceProactiveStatusSpoken,
		store.VoiceProactiveStatusInterrupted,
	} {
		row := &store.VoiceProactiveUpdate{
			ID:             uuid.NewString(),
			DeliveryStatus: st,
			TopicState:     store.VoiceProactiveTopicOpen,
			ExpiresAt:      future,
		}
		snoozed, err := ApplyProactiveUpdateAction(row, "later", "next_session", now)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusSnoozed, snoozed.DeliveryStatus)
		require.True(t, snoozed.SnoozeNextSession)

		dismissed, err := ApplyProactiveUpdateAction(row, "dismiss", "", now)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusDismissed, dismissed.DeliveryStatus)

		played, err := ApplyProactiveUpdateAction(row, "play", "", now)
		require.NoError(t, err)
		require.NotNil(t, played.ActedOnAt)
	}
}
