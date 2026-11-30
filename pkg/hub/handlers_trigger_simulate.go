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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// SimulateTriggersRequest is the request body for
// POST /api/v1/projects/{projectId}/triggers/simulate (test-events-and-simulate-design §3.3).
type SimulateTriggersRequest struct {
	EventID       string   `json:"eventId"`
	TriggerIDs    []string `json:"triggerIds,omitempty"`
	IncludeValues *bool    `json:"includeValues,omitempty"`
}

// SimulateEventSummary describes the event evaluated by a simulate call.
// Subject and Attributes are omitted when includeValues is false.
type SimulateEventSummary struct {
	ID         string            `json:"id,omitempty"`
	Type       string            `json:"type"`
	Subject    string            `json:"subject,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Source     TriggerSourceSpec `json:"source"`
	Synthetic  bool              `json:"synthetic"`
	ReceivedAt *time.Time        `json:"receivedAt,omitempty"`
}

// SimulateTriggersResponse is the response body for
// POST /api/v1/projects/{projectId}/triggers/simulate (§3.3).
type SimulateTriggersResponse struct {
	Event        SimulateEventSummary     `json:"event"`
	Candidates   []trigger.CandidateTrace `json:"candidates"`
	Notes        []string                 `json:"notes,omitempty"`
	BudgetUsedMs int64                    `json:"budgetUsedMs"`
}

// SetTriggerSimulateAuditSink overrides the audit sink used for
// trigger.simulate records (primarily for tests). Passing nil restores the
// default SlogAuditSink.
func (s *Server) SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink) {
	if s == nil {
		return
	}
	s.triggers.mu.Lock()
	s.triggers.simulateAudit = sink
	s.triggers.mu.Unlock()
}

func (s *Server) triggerSimulateAudit() trigger.SimulateAuditSink {
	if s != nil {
		s.triggers.mu.Lock()
		sink := s.triggers.simulateAudit
		if sink == nil {
			sink = trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
			s.triggers.simulateAudit = sink
		}
		s.triggers.mu.Unlock()
		return sink
	}
	return trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
}

const defaultTriggerSimulateRateWindow = 250 * time.Millisecond

// SetTriggerSimulateRateWindow overrides the per-project replica rate window
// for POST /triggers/simulate (test helper). Zero uses the 250ms default; a
// negative duration disables the cap for tests that issue rapid sequential
// simulate calls against the same project.
func (s *Server) SetTriggerSimulateRateWindow(d time.Duration) {
	if s == nil {
		return
	}
	s.triggers.mu.Lock()
	s.triggers.simulateRateWindow = d
	s.triggers.simulateLastAt = nil
	s.triggers.mu.Unlock()
}

// allowTriggerSimulate enforces the design §3.3 hard cap of one simulate
// request per 250 ms per project per replica.
func (s *Server) allowTriggerSimulate(projectID string) bool {
	if s == nil || projectID == "" {
		return true
	}
	s.triggers.mu.Lock()
	defer s.triggers.mu.Unlock()

	win := s.triggers.simulateRateWindow
	if win < 0 {
		return true
	}
	if win == 0 {
		win = defaultTriggerSimulateRateWindow
	}
	now := time.Now()
	if s.triggers.simulateLastAt == nil {
		s.triggers.simulateLastAt = make(map[string]time.Time)
	}
	if last, ok := s.triggers.simulateLastAt[projectID]; ok && now.Sub(last) < win {
		return false
	}
	if len(s.triggers.simulateLastAt) >= 1000 {
		for k, ts := range s.triggers.simulateLastAt {
			if now.Sub(ts) >= win {
				delete(s.triggers.simulateLastAt, k)
			}
		}
	}
	s.triggers.simulateLastAt[projectID] = now
	return true
}

// simulateTriggers handles POST /api/v1/projects/{projectId}/triggers/simulate.
//
// Security invariant (dry-run side-effect-free):
//   - Requires trigger.read on the project and read visibility on the event.
//   - Never inserts or updates trigger_events, never creates trigger_fires,
//     never writes or releases trigger_subject_claims, never enqueues
//     durablequeue items, never invokes Core.Fire, and never invokes System One
//     / IO dialects.
//   - Emits one content-free trigger.simulate audit record (IDs and counts only).
//   - includeValues defaults to true for users and false for agents.
func (s *Server) simulateTriggers(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	if !s.allowTriggerSimulate(projectID) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited,
			"trigger simulate rate limit exceeded (max 1 request per 250ms per project)", nil)
		return
	}

	var req SimulateTriggersRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxTriggerRequestBodyBytes)
	if err := readJSON(r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, "request body exceeds maximum size", nil)
			return
		}
		ValidationError(w, "invalid JSON request body", nil)
		return
	}

	eventID := strings.TrimSpace(req.EventID)
	if eventID == "" {
		ValidationError(w, "eventId is required", map[string]any{"field": "eventId"})
		return
	}

	if len(req.TriggerIDs) > store.MaxTriggersPerProject {
		ValidationError(w, fmt.Sprintf("triggerIds exceeds maximum of %d", store.MaxTriggersPerProject), map[string]any{"field": "triggerIds"})
		return
	}

	// Default includeValues: true for users, false for agents (§3.3, §3.5).
	includeValues := GetAgentIdentityFromContext(ctx) == nil
	if req.IncludeValues != nil {
		includeValues = *req.IncludeValues
	}

	ev, err := s.store.GetTriggerEvent(ctx, eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Trigger event")
			return
		}
		slog.ErrorContext(ctx, "trigger simulate: failed to load trigger event",
			"project_id", projectID, "event_id", eventID, "error", err)
		writeErrorFromErr(w, err, "")
		return
	}
	if ev == nil || ev.ProjectID != projectID {
		NotFound(w, "Trigger event")
		return
	}
	if !s.authorizeTriggerEventRow(w, r, projectID, ActionRead, ev) {
		return
	}

	candidates, ok := s.loadSimulateCandidates(w, r, projectID, ev, req.TriggerIDs)
	if !ok {
		return
	}

	evalRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         trigger.FireEventFromStored(ev, nil),
		StoredEvent:   ev,
		Triggers:      candidates,
		Budget:        trigger.DefaultEventRuleBudget,
		CompileBudget: trigger.DefaultEventCompileBudget,
		Mode:          trigger.EvalDryRun,
		IncludeValues: includeValues,
	}, trigger.EvalDeps{
		Rules:                    s.TriggerRules(),
		Store:                    s.store,
		SubjectClaims:            trigger.NewSubjectClaims(s.store, s.store, nil),
		Experiment:               s.experimentEnabled,
		SourceAuthorizer:         dryRunSourceAuthorizer{srv: s},
		SourceEnricher:           dryRunSourceEnricher{srv: s},
		RecordedAuthorityChecker: dryRunRecordedAuthorityChecker{srv: s},
		PreFireRefuser:           serverTriggerCore{srv: s},
		ActionPreviewer:          dryRunActionPreviewer{srv: s},
		LimitsPreviewer:          dryRunLimitsPreviewer{srv: s},
	})
	if err != nil {
		slog.WarnContext(ctx, "trigger simulate: evaluation failed",
			"project_id", projectID, "event_id", eventID, "error", err)
		writeErrorFromErr(w, err, "")
		return
	}

	var (
		notes          []string
		rulesChanged   bool
		s1NotEvalCount int
		ioNotEvalCount int
		matchedCount   int
	)
	for _, c := range evalRes.Candidates {
		if c.Outcome == trigger.CandidateOutcomeMatched {
			matchedCount++
		}
		if !rulesChanged && !c.Trigger.UpdatedAt.IsZero() && !ev.ReceivedAt.IsZero() && c.Trigger.UpdatedAt.After(ev.ReceivedAt) {
			rulesChanged = true
		}
		for _, el := range c.Elements {
			if el.Class == triggerrule.MatchClassNotEvaluated {
				if el.Dialect == "system_one" {
					s1NotEvalCount++
				} else {
					ioNotEvalCount++
				}
			}
		}
	}
	if evalRes.SourceKindDisabled {
		notes = append(notes, "source kind is disabled; candidates not evaluated")
	}
	if rulesChanged {
		notes = append(notes, "rules changed since this event; trace reflects current rules")
	}
	if evalRes.EnrichmentStatus != "" {
		notes = append(notes, "enrichment: "+evalRes.EnrichmentStatus)
		if evalRes.EnrichmentStatus == trigger.EnrichmentStatusRun {
			notes = append(notes, "source enrichment run now, not as of the event")
		}
	}
	if s1NotEvalCount == 1 {
		notes = append(notes, "1 System One element not evaluated")
	} else if s1NotEvalCount > 1 {
		notes = append(notes, fmt.Sprintf("%d System One elements not evaluated", s1NotEvalCount))
	}
	if s1NotEvalCount > 0 {
		// D1 (instance allow-list) stays not_evaluated in dry run by design (J16e).
		notes = append(notes, "System One instance allow-list (D1) is not evaluated in dry run")
	}
	if ioNotEvalCount == 1 {
		notes = append(notes, "1 non-CEL element not evaluated")
	} else if ioNotEvalCount > 1 {
		notes = append(notes, fmt.Sprintf("%d non-CEL elements not evaluated", ioNotEvalCount))
	}

	evSummary := SimulateEventSummary{
		ID:   ev.ID,
		Type: ev.Type,
		Source: TriggerSourceSpec{
			Kind: ev.SourceKind,
			ID:   ev.SourceID,
		},
		Synthetic: false,
	}
	if !ev.ReceivedAt.IsZero() {
		ts := ev.ReceivedAt.UTC()
		evSummary.ReceivedAt = &ts
	}
	if includeValues {
		if evalRes.EnrichedEvent != nil {
			evSummary.Subject = evalRes.EnrichedEvent.Subject
			evSummary.Attributes = evalRes.EnrichedEvent.Attributes
		} else {
			evSummary.Subject = ev.Subject
			evSummary.Attributes = ev.Attributes
		}
	}

	s.triggerSimulateAudit().RecordSimulate(ctx, trigger.SimulateAuditRecord{
		ProjectID:      projectID,
		SourceKind:     ev.SourceKind,
		SourceID:       ev.SourceID,
		EventID:        ev.ID,
		Synthetic:      false,
		CandidateCount: len(evalRes.Candidates),
		MatchedCount:   matchedCount,
	})

	resp := SimulateTriggersResponse{
		Event:        evSummary,
		Candidates:   evalRes.Candidates,
		Notes:        notes,
		BudgetUsedMs: evalRes.BudgetUsed.Milliseconds(),
	}
	if resp.Candidates == nil {
		resp.Candidates = []trigger.CandidateTrace{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) loadSimulateCandidates(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	ev *store.TriggerEvent,
	triggerIDs []string,
) ([]*store.Trigger, bool) {
	ctx := r.Context()

	if len(triggerIDs) > 0 {
		seen := make(map[string]bool, len(triggerIDs))
		out := make([]*store.Trigger, 0, len(triggerIDs))
		for _, rawID := range triggerIDs {
			tid := strings.TrimSpace(rawID)
			if tid == "" || seen[tid] {
				continue
			}
			seen[tid] = true
			tr, ok := s.loadTriggerForProject(w, r, projectID, tid)
			if !ok {
				return nil, false
			}
			if !s.authorizeTriggerRow(w, r, projectID, ActionRead, triggerRowOf(tr)) {
				return nil, false
			}
			out = append(out, tr)
		}
		return out, true
	}

	filter := store.TriggerFilter{
		ProjectID:  projectID,
		SourceKind: ev.SourceKind,
		Status:     store.TriggerStatusActive,
	}
	if policy, ok := trigger.LookupSourceKind(ev.SourceKind); ok && policy.MatchesAnySourceID {
		if ev.SourceID == "" {
			filter.SourceIDs = []string{""}
		} else {
			filter.SourceIDs = []string{"", ev.SourceID}
		}
	} else {
		filter.SourceID = ev.SourceID
	}

	var (
		all    []store.Trigger
		cursor string
	)
	for {
		res, err := s.store.ListTriggers(ctx, filter, store.ListOptions{
			Limit:  store.MaxTriggersPerProject,
			Cursor: cursor,
		})
		if err != nil {
			slog.ErrorContext(ctx, "trigger simulate: failed to list candidate triggers",
				"project_id", projectID, "event_id", ev.ID, "error", err)
			writeErrorFromErr(w, err, "")
			return nil, false
		}
		all = append(all, res.Items...)
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}

	slices.SortFunc(all, func(a, b store.Trigger) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	isAgent := GetAgentIdentityFromContext(ctx) != nil
	out := make([]*store.Trigger, 0, len(all))
	for i := range all {
		tr := &all[i]
		if isAgent && !s.triggerAccessDecision(ctx, projectID, ActionRead, triggerRowOf(tr)).allowed {
			continue
		}
		out = append(out, tr)
	}
	return out, true
}

// dryRunSourceAuthorizer checks GitHub App installation association read-only
// without updating project.GitHubAppStatus in the store.
type dryRunSourceAuthorizer struct {
	srv *Server
}

func (a dryRunSourceAuthorizer) AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (bool, error) {
	if a.srv == nil {
		if ev == nil || ev.SourceKind != store.TriggerSourceKindGitHub {
			return true, nil
		}
		return false, nil
	}
	return a.srv.authorizeGitHubEventSource(withDryRunPreview(ctx), ev, false)
}

// dryRunSourceEnricher wraps serverTriggerCore's SourceEnricher with
// withDryRunPreview(ctx) so GitHub installation token minting never writes
// project.GitHubAppStatus or publishes project-updated events (R2, design rev 1.1 §9).
type dryRunSourceEnricher struct {
	srv *Server
}

func (e dryRunSourceEnricher) NeedsEnrichment(ev *hubfire.FireEvent) bool {
	return serverTriggerCore(e).NeedsEnrichment(ev)
}

func (e dryRunSourceEnricher) Enrich(ctx context.Context, ev *hubfire.FireEvent) (map[string]string, map[string][]string, error) {
	return serverTriggerCore(e).Enrich(withDryRunPreview(ctx), ev)
}

// dryRunRecordedAuthorityChecker runs M1 recorded-authority verification for
// System One-bearing triggers under withDryRunPreview(ctx) so dry-run simulate
// matches live refusals while suppressing decision-audit emissions.
type dryRunRecordedAuthorityChecker struct {
	srv *Server
}

func (c dryRunRecordedAuthorityChecker) CheckRecordedAuthority(ctx context.Context, tr *store.Trigger) (string, error) {
	return serverTriggerCore(c).CheckRecordedAuthority(withDryRunPreview(ctx), tr)
}

// dryRunActionPreviewer validates each action and checks the trigger's recorded
// authority without firing, mutating state, or emitting fire audit records.
type dryRunActionPreviewer struct {
	srv *Server
}

func (p dryRunActionPreviewer) PreviewAction(
	ctx context.Context,
	tr *store.Trigger,
	actionIdx int,
	act store.TriggerAction,
	ev *hubfire.FireEvent,
) trigger.CandidateActionTrace {
	evCopy := *ev
	evCopy.Trigger = &hubfire.FireTriggerRef{
		ID:                      tr.ID,
		Name:                    tr.Name,
		SubjectMode:             tr.SubjectMode,
		ActionIndex:             actionIdx,
		MaxFiresPerMinute:       tr.MaxFiresPerMinute,
		MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
	}
	req := hubfire.FireRequest{
		ProjectID: tr.ProjectID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
		},
		ActionType: act.Type,
		Payload:    act.Payload,
		Event:      &evCopy,
		FireAt:     ev.ReceivedAt,
	}

	prev := p.srv.previewFireAction(ctx, req)
	note := prev.Note
	if note == "" && prev.Validate == trigger.ActionCheckOK && prev.Authority == trigger.ActionCheckOK {
		note = summarizeActionPreviewNote(act)
	}
	return trigger.CandidateActionTrace{
		Index:     actionIdx,
		Type:      act.Type,
		Validate:  prev.Validate,
		Authority: prev.Authority,
		Note:      note,
	}
}

// summarizeActionPreviewNote builds an action-kind-level description without
// exposing secrets or template bodies (test-events-and-simulate-design §3.1, §3.5).
func summarizeActionPreviewNote(act store.TriggerAction) string {
	switch act.Type {
	case store.TriggerActionDispatchAgent:
		var p struct {
			Template string `json:"template"`
		}
		_ = json.Unmarshal([]byte(act.Payload), &p)
		if p.Template != "" {
			return fmt.Sprintf("would create agent from template %s", p.Template)
		}
		return "would dispatch agent"
	case store.TriggerActionMessage:
		var p struct {
			AgentName string `json:"agentName"`
			AgentID   string `json:"agentId"`
		}
		_ = json.Unmarshal([]byte(act.Payload), &p)
		if p.AgentName != "" {
			return fmt.Sprintf("would message agent %s", p.AgentName)
		}
		if p.AgentID != "" {
			return fmt.Sprintf("would message agent %s", p.AgentID)
		}
		return "would send message"
	case store.TriggerActionGitHubComment:
		return "would post GitHub comment"
	case store.TriggerActionExec:
		return "would execute command on agent"
	default:
		return fmt.Sprintf("would run %s", act.Type)
	}
}

// dryRunLimitsPreviewer checks rate and concurrency caps read-only without
// locking, recording rate decisions, or emitting notifications.
type dryRunLimitsPreviewer struct {
	srv *Server
}

func (l dryRunLimitsPreviewer) PreviewLimits(
	ctx context.Context,
	tr *store.Trigger,
	actions []store.TriggerAction,
) *trigger.CandidateLimitsTrace {
	if l.srv == nil || l.srv.store == nil || tr == nil {
		return nil
	}
	out := &trigger.CandidateLimitsTrace{
		Rate: trigger.LimitPreviewOK,
	}

	if tr.MaxFiresPerMinute > 0 {
		maxPerMin := min(tr.MaxFiresPerMinute, store.MaxTriggerFiresPerMinute)
		since := time.Now().UTC().Add(-time.Minute)
		if recent, err := l.srv.store.CountRecentTriggerFires(ctx, tr.ID, since, ""); err == nil && recent >= maxPerMin {
			out.Rate = trigger.LimitPreviewWouldSkip
		}
	}

	hasDispatch := false
	for _, a := range actions {
		if a.Type == store.TriggerActionDispatchAgent {
			hasDispatch = true
			break
		}
	}
	if hasDispatch {
		out.Concurrency = trigger.LimitPreviewOK
		maxConc := triggerMaxConcurrentDispatches(&hubfire.FireTriggerRef{
			MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
		})
		if liveForTrigger, err := l.srv.countLiveAgentsMatching(ctx, store.AgentFilter{
			ProjectID: tr.ProjectID,
			Labels:    map[string]string{triggerLabelKeyTrigger: tr.ID},
		}); err == nil && liveForTrigger >= maxConc {
			out.Concurrency = trigger.LimitPreviewWouldSkip
		} else if liveInProject, err := l.srv.countLiveAgentsMatching(ctx, store.AgentFilter{
			ProjectID: tr.ProjectID,
			LabelKeys: []string{triggerLabelKeyTrigger},
		}); err == nil && liveInProject >= store.MaxLiveTriggerAgentsPerProject {
			out.Concurrency = trigger.LimitPreviewWouldSkip
		}
	}

	return out
}
