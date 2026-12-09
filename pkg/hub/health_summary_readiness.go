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
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// The readiness streaks section of the health summary (ptone/scion#11451):
// active running agents with repeated consecutive not_ready delivery failures
// recorded in agent_readiness_streaks (ptone/scion#11422). It is read-only,
// caller-scoped using the same authorization rules as the agent list, and
// never changes the overall health status.

// HealthReadinessStreakThreshold is the minimum consecutive not_ready
// delivery failures before an active agent is surfaced in the health
// summary and scion doctor attention list. Single misses (1) are routine
// during startup or busy turns, and pairs (2) can occur across two closely
// spaced messages during a slow settle (already surfaced in sender notices by
// #11422); 3 consecutive deduped failures (separated by at least the 10s
// dedup window each, with zero intervening successes) indicates a stuck
// readiness state worth operator attention.
const HealthReadinessStreakThreshold = 3

// healthSummaryReadinessLimit caps the readiness streak rows returned. The
// visible total is still reported. A variable so tests can lower it.
var healthSummaryReadinessLimit = 50

// healthSummaryReadinessScanLimit bounds how many streak rows one summary
// reads from the store. Past it the section is marked scan_limited / truncated.
var healthSummaryReadinessScanLimit = 2000

// healthSummaryReadinessAgentBatchSize bounds each GetAgentsByIDs lookup.
var healthSummaryReadinessAgentBatchSize = 200

// HealthSummaryReadinessStreaks is the readiness streaks section of the health
// summary. It lists only active running agents matching their current RunID
// that the caller may read (same authorization as the agent list). Two callers
// can see different lists; the section never changes the overall status.
type HealthSummaryReadinessStreaks struct {
	// Threshold is the minimum consecutive not_ready count included.
	Threshold int `json:"threshold"`
	// Items lists active agents at or above Threshold that the caller may
	// read, most recent failure first, capped at healthSummaryReadinessLimit.
	// Never null.
	Items []HealthReadinessStreak `json:"items"`
	// Total is the number of matching agents visible to the caller among the
	// rows read. When ScanLimited is true it is a lower bound.
	Total int `json:"total"`
	// Truncated is true when Total exceeds len(Items), or when ScanLimited is true.
	Truncated bool `json:"truncated"`
	// ScanLimited is true when the store held more streaks at or above
	// Threshold than one summary reads (healthSummaryReadinessScanLimit).
	ScanLimited bool `json:"scan_limited"`
}

// HealthReadinessStreak is one active agent with repeated not_ready delivery
// failures. Untrusted pane detail (last_detail) is intentionally omitted.
type HealthReadinessStreak struct {
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name"`
	AgentSlug   string `json:"agent_slug"`
	ProjectID   string `json:"project_id"`
	ProjectSlug string `json:"project_slug"`
	Consecutive int    `json:"consecutive"`
	// LastReason is the sanitized readiness diagnostic code (^[a-z][a-z0-9_]{0,47}$),
	// or empty when none was recorded or the stored value failed validation.
	LastReason string `json:"last_reason"`
	// LastReasonHint is the fixed human-readable description for a known
	// LastReason code, or empty for unknown/empty codes.
	LastReasonHint string     `json:"last_reason_hint,omitempty"`
	FirstFailureAt *time.Time `json:"first_failure_at"`
	LastFailureAt  *time.Time `json:"last_failure_at"`
	// Remedy is a fixed operator remedy hint (never raw error text).
	Remedy string `json:"remedy"`
}

// healthSummaryReadinessStreakSection reads the readiness streaks section,
// logging a failed read and returning nil ("not reported") so doctor does
// not fail when the streak table or agent lookup is unavailable.
func (s *Server) healthSummaryReadinessStreakSection(r *http.Request) *HealthSummaryReadinessStreaks {
	sec, err := s.healthSummaryReadinessStreaks(r)
	if err != nil {
		slog.Error("health summary: failed to list readiness streaks", "error", err)
		return nil
	}
	return sec
}

// healthSummaryReadinessStreaks builds the readiness streaks section for the
// caller of r.
func (s *Server) healthSummaryReadinessStreaks(r *http.Request) (*HealthSummaryReadinessStreaks, error) {
	ctx := r.Context()
	out := &HealthSummaryReadinessStreaks{
		Threshold: HealthReadinessStreakThreshold,
		Items:     []HealthReadinessStreak{},
	}

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return out, nil
	}

	var agentProjectID string
	if agent := GetAgentIdentityFromContext(ctx); agent != nil {
		if !agent.HasScope(ScopeProjectRead) {
			return out, nil
		}
		if _, err := uuid.Parse(agent.ProjectID()); err != nil {
			return out, nil
		}
		agentProjectID = agent.ProjectID()
	} else if identity.Type() == "agent" {
		// An agent-type identity without its agent context cannot be checked
		// for project isolation: fail closed.
		return out, nil
	}

	scanLimit := healthSummaryReadinessScanLimit
	if scanLimit < 1 {
		scanLimit = 1
	}
	rows, err := s.store.ListReadinessStreaks(ctx, HealthReadinessStreakThreshold, scanLimit+1)
	if err != nil {
		return nil, err
	}
	if len(rows) > scanLimit {
		out.ScanLimited = true
		out.Truncated = true
		rows = rows[:scanLimit]
	}

	// Filter defensively on threshold and collect unique agent IDs for batched lookup.
	filtered := make([]store.ReadinessStreak, 0, len(rows))
	agentIDs := make([]string, 0, len(rows))
	seenAgent := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Consecutive < HealthReadinessStreakThreshold || row.AgentID == "" {
			continue
		}
		filtered = append(filtered, row)
		if !seenAgent[row.AgentID] {
			seenAgent[row.AgentID] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
	}
	if len(filtered) == 0 {
		return out, nil
	}

	// Batch-fetch live (non-deleted) agents in bounded chunks; no N+1 queries.
	batchSize := healthSummaryReadinessAgentBatchSize
	if batchSize < 1 {
		batchSize = 200
	}
	agentsByID := make(map[string]*store.Agent, len(agentIDs))
	for start := 0; start < len(agentIDs); start += batchSize {
		end := start + batchSize
		if end > len(agentIDs) {
			end = len(agentIDs)
		}
		batch, err := s.store.GetAgentsByIDs(ctx, agentIDs[start:end])
		if err != nil {
			return nil, err
		}
		for id, ag := range batch {
			agentsByID[id] = ag
		}
	}

	type candidate struct {
		streak store.ReadinessStreak
		agent  store.Agent
	}
	live := make([]candidate, 0, len(filtered))
	liveAgents := make([]store.Agent, 0, len(filtered))
	for _, st := range filtered {
		ag := agentsByID[st.AgentID]
		if !readinessStreakMatchesLiveAgent(st, ag, agentProjectID) {
			continue
		}
		live = append(live, candidate{streak: st, agent: *ag})
		liveAgents = append(liveAgents, *ag)
	}
	if len(live) == 0 {
		return out, nil
	}

	// Apply the exact same agent-list read authorization rule as GET /api/v1/agents.
	readable, err := s.readableAgentRows(ctx, identity, liveAgents)
	if err != nil {
		return nil, err
	}
	allowedIDs := make(map[string]bool, len(readable))
	for i := range readable {
		allowedIDs[readable[i].ID] = true
	}

	visible := make([]candidate, 0, len(readable))
	for _, c := range live {
		if allowedIDs[c.agent.ID] {
			visible = append(visible, c)
		}
	}

	out.Total = len(visible)
	limit := healthSummaryReadinessLimit
	if limit < 1 {
		limit = 1
	}
	if len(visible) > limit {
		visible = visible[:limit]
		out.Truncated = true
	}

	var projectIDs []string
	seenProject := map[string]bool{}
	for _, c := range visible {
		if c.agent.ProjectID != "" && !seenProject[c.agent.ProjectID] {
			seenProject[c.agent.ProjectID] = true
			projectIDs = append(projectIDs, c.agent.ProjectID)
		}
	}
	slugs := s.healthSummaryProjectSlugs(ctx, projectIDs)

	for _, c := range visible {
		cleanReason, _ := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{Reason: c.streak.LastReason})
		row := HealthReadinessStreak{
			AgentID:        c.agent.ID,
			AgentName:      c.agent.Name,
			AgentSlug:      c.agent.Slug,
			ProjectID:      c.agent.ProjectID,
			ProjectSlug:    slugs[c.agent.ProjectID],
			Consecutive:    c.streak.Consecutive,
			LastReason:     cleanReason,
			LastReasonHint: readyReasonHints[cleanReason],
			Remedy:         healthReadinessRemedy(cleanReason, c.agent.Slug, c.agent.Name, c.agent.ID),
		}
		if !c.streak.FirstFailureAt.IsZero() {
			at := c.streak.FirstFailureAt.UTC()
			row.FirstFailureAt = &at
		}
		if !c.streak.LastFailureAt.IsZero() {
			at := c.streak.LastFailureAt.UTC()
			row.LastFailureAt = &at
		}
		out.Items = append(out.Items, row)
	}
	return out, nil
}

// readinessStreakMatchesLiveAgent reports whether st belongs to an existing,
// non-deleted, currently running agent on its active RunID (and within
// agentProjectID when an agent caller is scoped to a project).
func readinessStreakMatchesLiveAgent(st store.ReadinessStreak, ag *store.Agent, agentProjectID string) bool {
	if ag == nil || !ag.DeletedAt.IsZero() {
		return false
	}
	if ag.Phase != string(state.PhaseRunning) {
		return false
	}
	// Reset on restart is lazy inside RecordNotReady (W6); drop rows from a
	// prior run so a restarted agent does not show a stale attention item.
	if ag.RunID != "" && st.RunID != ag.RunID {
		return false
	}
	if agentProjectID != "" && ag.ProjectID != agentProjectID {
		return false
	}
	return true
}

// healthReadinessRemedy returns a fixed, single-line operator remedy hint for
// a readiness streak. It never echoes raw error text or pane detail.
func healthReadinessRemedy(reason, slug, name, id string) string {
	target := strings.TrimSpace(slug)
	if target == "" {
		target = strings.TrimSpace(name)
	}
	if target == "" {
		target = strings.TrimSpace(id)
	}
	target = sanitizeFailureReason(target)
	if target == "" {
		return "Inspect the agent's pane or restart the agent"
	}
	switch reason {
	case "composer_extra_lines":
		return fmt.Sprintf("Inspect with 'scion look %s' and clear leftover blank lines in the input box, or restart the agent", target)
	case "feedback_survey_prompt":
		return fmt.Sprintf("Inspect with 'scion look %s' and dismiss the feedback survey prompt", target)
	case tmuxdeliver.ReadyReasonPaneUnmatched:
		return fmt.Sprintf("Inspect with 'scion look %s' (clear any text in the input box or blocking prompt) or restart the agent", target)
	case tmuxdeliver.ReadyReasonNoSession:
		return fmt.Sprintf("Restart the agent (tmux session not found); inspect with 'scion look %s'", target)
	default:
		return fmt.Sprintf("Inspect with 'scion look %s' or restart the agent", target)
	}
}

// readinessStreakAttention returns one warning per listed agent with repeated
// not_ready delivery failures, plus one for agents beyond the cap or past the
// scan limit, or one "not available" warning when the section could not be
// read. Readiness streaks are caller-scoped and never change the overall status.
func readinessStreakAttention(sec *HealthSummaryReadinessStreaks) []HealthAttentionItem {
	if sec == nil {
		return []HealthAttentionItem{{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentReadiness,
			Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
			Message:  "Agent readiness streak data not available",
		}}
	}
	out := make([]HealthAttentionItem, 0, len(sec.Items)+1)
	for _, it := range sec.Items {
		label := it.AgentName
		if label == "" {
			label = it.AgentID
		}
		if it.ProjectSlug != "" {
			label = it.ProjectSlug + " / " + label
		}
		reasonPart := ""
		switch {
		case it.LastReason != "" && it.LastReasonHint != "":
			reasonPart = fmt.Sprintf(" (last reason: %s [%s])", it.LastReasonHint, it.LastReason)
		case it.LastReason != "":
			reasonPart = fmt.Sprintf(" (last reason: [%s])", it.LastReason)
		}
		msg := fmt.Sprintf("Agent %s has %d consecutive not_ready delivery failures%s", label, it.Consecutive, reasonPart)
		if it.Remedy != "" {
			msg += ". " + it.Remedy
		}
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentReadiness,
			Subject: HealthAttentionSubject{
				Type:      HealthSubjectAgent,
				ID:        it.AgentID,
				Name:      it.AgentName,
				ProjectID: it.ProjectID,
			},
			Message: msg,
		})
	}
	more := sec.Total - len(sec.Items)
	msg := ""
	switch {
	case more > 0 && sec.ScanLimited:
		msg = "At least " + pluralCount(more, "more agent has", "more agents have") + " repeated not_ready delivery failures"
	case more > 0:
		msg = pluralCount(more, "more agent has", "more agents have") + " repeated not_ready delivery failures"
	case sec.ScanLimited:
		msg = "More agents may have repeated not_ready delivery failures"
	}
	if msg != "" {
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentReadiness,
			Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
			Message:  msg,
		})
	}
	return out
}
