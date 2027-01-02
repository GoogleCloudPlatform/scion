// Copyright 2027 Google LLC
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

package livediag

// Signal names the counter surface an entry came from.
type Signal string

const (
	SignalGate             Signal = "gate"
	SignalDownstream       Signal = "downstream"
	SignalRecallSourceView Signal = "recall_source_view"
	SignalRecallSession    Signal = "recall_session"
)

// vocabulary is the closed allow-list: signal -> reason -> stage. The owning
// packages have drift tests that fail when they add a reason not listed here.
var vocabulary = map[Signal]map[string]string{
	SignalGate: stages(map[string][]string{
		"eligibility": {
			"experiment_off", "not_connected", "proactive_not_granted", "not_visible",
			"not_audio_ready", "away", "readiness_stale", "foreground_busy",
			"lease_not_owner", "lease_degraded", "lease_verify_failed",
			"preferences_unavailable", "account_disabled", "cards_only", "quiet_hours",
			"device_unknown", "device_permission_unavailable", "announcements_off", "device_muted",
		},
		"rate_budget":    {"rate_budget_unavailable", "rate_limited"},
		"candidate_list": {"candidate_list_failed"},
		"candidate": {
			"no_candidates", "suppressed", "category_policy", "source_access_denied",
			"source_access_error", "project_scope_policy", "agent_scope_policy",
			"decision_not_pending", "digest_already_offered",
		},
	}),
	SignalDownstream: stages(map[string][]string{
		"synthesis":    {"synth_failed"},
		"verification": {"verify_rejected"},
		"scheduling":   {"skipped_busy"},
		"claim": {
			"interrupted_before_claim", "already_claimed", "not_claimable",
			"claim_rate_limited", "lease_lost", "duplicate_submission", "claim_error",
		},
		"playback": {
			"barge_in", "mute", "lease_loss", "visibility", "prefs_changed",
			"topic_closed", "client_close", "client_interrupted", "playback_error", "other",
		},
		"ack":         {"completed", "interrupted"},
		"hold":        {"lt_1500ms", "1500ms_to_5s", "5s_to_30s", "30s_to_2m", "gte_2m"},
		"manual_play": {"manual_play"},
		"digest":      {"digest_offered", "digest_highlights_read", "digest_deferred"},
	}),
	SignalRecallSourceView: recallStages(),
	SignalRecallSession:    recallStages(),
}

func recallStages() map[string]string {
	return stages(map[string][]string{
		"lookup":          {"original_unavailable", "lookup_failed", "lookup_timeout"},
		"authorization":   {"access_denied", "revoked"},
		"retention":       {"source_expired"},
		"parent_link":     {"missing_parent"},
		"target":          {"ambiguous", "needs_target"},
		"verification":    {"grounding_failed", "summary_verification_failed"},
		"limit":           {"original_too_long", "window_limited", "rate_limited"},
		"provider_answer": {"provider_error"},
	})
}

func stages(byStage map[string][]string) map[string]string {
	out := make(map[string]string)
	for stage, reasons := range byStage {
		for _, reason := range reasons {
			out[reason] = stage
		}
	}
	return out
}

// Known reports whether (signal, reason) is in the allow-list.
func Known(signal Signal, reason string) bool {
	_, ok := vocabulary[signal][reason]
	return ok
}
