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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// mutationTypeTriggerInstallationRoleBackfill is the MutationAuditRecord
	// mutation_type emitted for each pre-existing installation-token trigger
	// whose empty agentRole is backfilled at startup (ptone/scion#9837 §4.1).
	mutationTypeTriggerInstallationRoleBackfill = "trigger_installation_role_backfill"

	// triggerInstallationRoleBackfillPageSize bounds per-page reads so large
	// installations progress observably with bounded memory.
	triggerInstallationRoleBackfillPageSize = 200
)

// TriggerInstallationRoleBackfillSkip records a trigger skipped during the
// startup backfill pass and the reason.
type TriggerInstallationRoleBackfillSkip struct {
	TriggerID string
	Reason    string
}

// TriggerInstallationRoleBackfillResult summarizes one startup backfill pass.
type TriggerInstallationRoleBackfillResult struct {
	Examined int
	Updated  []string
	Skipped  []TriggerInstallationRoleBackfillSkip
}

type triggerInstallationRoleBackfillAuditAction struct {
	ActionIndex     int    `json:"action_index"`
	AgentRole       string `json:"agent_role,omitempty"`
	AgentRoleSource string `json:"agent_role_source,omitempty"`
	GithubToken     string `json:"github_token,omitempty"`
}

type triggerInstallationRoleBackfillAuditSummary struct {
	TriggerID      string                                       `json:"trigger_id"`
	ProjectID      string                                       `json:"project_id"`
	UpdatedActions []triggerInstallationRoleBackfillAuditAction `json:"updated_actions"`
}

// BackfillInstallationTriggerAgentRoles walks all stored triggers in bounded
// pages and backfills any pre-existing dispatch_agent action whose effective
// githubToken is "installation" (explicit "installation" or empty on a github
// source) and whose stored agentRole is empty (and noAuth is false).
//
// Binding invariants (ptone/scion#9837 §4.1):
//   - System normalization: writes via UpdateTrigger with attribution == nil so
//     InitiatorAttribution, AuthorityCeiling, and AuthorizationRevision remain
//     unchanged.
//   - Emits one MutationAuditRecord per updated trigger with actor=system
//     (never under a request principal) and no token values.
//   - Concurrent edits (store.ErrRevisionConflict) are logged at WARN and
//     counted as skipped without failing the pass or startup.
//   - Idempotent: re-running skips actions that already carry a non-empty
//     agentRole.
func (s *Server) BackfillInstallationTriggerAgentRoles(ctx context.Context) (TriggerInstallationRoleBackfillResult, error) {
	var res TriggerInstallationRoleBackfillResult
	if s == nil || s.store == nil {
		return res, errors.New("trigger installation role backfill: server not configured")
	}

	projects := make(map[string]*store.Project)
	loadProject := func(projectID string) (*store.Project, error) {
		if p, ok := projects[projectID]; ok {
			return p, nil
		}
		p, err := s.store.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				projects[projectID] = nil
				return nil, nil
			}
			return nil, err
		}
		projects[projectID] = p
		return p, nil
	}

	resolveAction := func(tr *store.Trigger, rawPayload string, proj *store.Project) (updatedPayload string, role AgentRole, source string, githubToken string, changed bool, skipReason string) {
		var p DispatchAgentEventPayload
		if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
			return rawPayload, "", "", "", false, "invalid_payload"
		}
		effectiveToken := resolveEffectiveDispatchGitHubToken(p.GithubToken, tr.SourceKind)
		tokenNormalized := false
		if p.GithubToken == "" {
			p.GithubToken = effectiveToken
			tokenNormalized = true
		}

		// Legacy explicit roles (non-empty agentRole or noAuth with empty
		// agentRoleSource) are stamped to "explicit" so empty source disappears
		// across all dispatch_agent rules (ptone/scion#9837 R1), and empty
		// githubToken is normalized on legacy rows so stored "" disappears (RQ1).
		if p.NoAuth {
			roleChanged := false
			if p.AgentRoleSource == "" {
				p.AgentRoleSource = AgentRoleSourceExplicit
				roleChanged = true
			}
			if !roleChanged && !tokenNormalized {
				return rawPayload, "", "", "", false, ""
			}
			encoded, err := json.Marshal(p)
			if err != nil {
				return rawPayload, "", "", "", false, "marshal_error"
			}
			effective := AgentRole(p.AgentRole)
			if effective == "" {
				effective = AgentRoleNone
			}
			return string(encoded), effective, p.AgentRoleSource, p.GithubToken, true, ""
		}
		if p.AgentRole != "" {
			roleChanged := false
			if p.AgentRoleSource == "" {
				p.AgentRoleSource = AgentRoleSourceExplicit
				roleChanged = true
			}
			if !roleChanged && !tokenNormalized {
				return rawPayload, "", "", "", false, ""
			}
			encoded, err := json.Marshal(p)
			if err != nil {
				return rawPayload, "", "", "", false, "marshal_error"
			}
			return string(encoded), AgentRole(p.AgentRole), p.AgentRoleSource, p.GithubToken, true, ""
		}
		if effectiveToken != DispatchAgentGitHubTokenInstallation {
			if !tokenNormalized {
				return rawPayload, "", "", "", false, ""
			}
			encoded, err := json.Marshal(p)
			if err != nil {
				return rawPayload, "", "", "", false, "marshal_error"
			}
			return string(encoded), "", p.AgentRoleSource, p.GithubToken, true, ""
		}
		if proj == nil {
			return rawPayload, "", "", "", false, "project_not_found"
		}

		preCap := minRole(s.projectDefaultInstallationAgentRole(proj), s.effectiveMaxAgentRole(proj))
		if tr.InitiatorPrincipalKind == store.DelegationPrincipalAgent && tr.InitiatorPrincipalID != "" {
			parentRole, _ := s.callerAgentRoleCeiling(ctx, tr.InitiatorPrincipalID)
			preCap = minRole(preCap, parentRole)
		}
		effectiveRole := preCap
		if tr.AuthorityCeiling.Kind != store.EffectCeilingUnrecorded {
			capped, _, fits := childRoleWithinCeiling(tr.AuthorityCeiling, preCap, false)
			if !fits {
				return rawPayload, "", "", "", false, "ceiling_no_usable_role"
			}
			effectiveRole = capped
		}

		p.AgentRole = string(effectiveRole)
		p.AgentRoleSource = AgentRoleSourceInstallationDefault
		encoded, err := json.Marshal(p)
		if err != nil {
			return rawPayload, "", "", "", false, "marshal_error"
		}
		return string(encoded), effectiveRole, AgentRoleSourceInstallationDefault, p.GithubToken, true, ""
	}

	cursor := ""
	for {
		page, err := s.store.ListTriggers(ctx, store.TriggerFilter{}, store.ListOptions{
			Limit:          triggerInstallationRoleBackfillPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return res, fmt.Errorf("listing triggers: %w", err)
		}
		if page == nil {
			return res, errors.New("listing triggers: nil result")
		}

		for i := range page.Items {
			tr := page.Items[i]
			res.Examined++

			if tr.ActionsCorrupt {
				res.Skipped = append(res.Skipped, TriggerInstallationRoleBackfillSkip{
					TriggerID: tr.ID,
					Reason:    "actions_corrupt",
				})
				continue
			}

			var (
				mask           store.TriggerFieldMask
				updatedActions []triggerInstallationRoleBackfillAuditAction
			)

			if len(tr.Actions) > 0 {
				nextActions := make([]store.TriggerAction, len(tr.Actions))
				copy(nextActions, tr.Actions)
				for idx, act := range nextActions {
					if act.Type != store.TriggerActionDispatchAgent {
						continue
					}
					proj, pErr := loadProject(tr.ProjectID)
					if pErr != nil {
						return res, fmt.Errorf("load project %q for trigger %q: %w", tr.ProjectID, tr.ID, pErr)
					}
					nextPayload, role, roleSource, ghToken, changed, sr := resolveAction(&tr, act.Payload, proj)
					if sr != "" {
						res.Skipped = append(res.Skipped, TriggerInstallationRoleBackfillSkip{
							TriggerID: tr.ID,
							Reason:    sr,
						})
						continue
					}
					if changed {
						nextActions[idx].Payload = nextPayload
						updatedActions = append(updatedActions, triggerInstallationRoleBackfillAuditAction{
							ActionIndex:     idx,
							AgentRole:       string(role),
							AgentRoleSource: roleSource,
							GithubToken:     ghToken,
						})
					}
				}
				if len(updatedActions) > 0 {
					tr.Actions = nextActions
					mask.Actions = true
				}
			} else if tr.ActionType == store.TriggerActionDispatchAgent && tr.ActionPayload != "" {
				proj, pErr := loadProject(tr.ProjectID)
				if pErr != nil {
					return res, fmt.Errorf("load project %q for trigger %q: %w", tr.ProjectID, tr.ID, pErr)
				}
				nextPayload, role, roleSource, ghToken, changed, sr := resolveAction(&tr, tr.ActionPayload, proj)
				if sr != "" {
					res.Skipped = append(res.Skipped, TriggerInstallationRoleBackfillSkip{
						TriggerID: tr.ID,
						Reason:    sr,
					})
				} else if changed {
					tr.ActionPayload = nextPayload
					mask.ActionPayload = true
					updatedActions = append(updatedActions, triggerInstallationRoleBackfillAuditAction{
						ActionIndex:     0,
						AgentRole:       string(role),
						AgentRoleSource: roleSource,
						GithubToken:     ghToken,
					})
				}
			}

			if len(updatedActions) == 0 {
				continue
			}

			prevRev := tr.AuthorizationRevision
			prevRevKnown := prevRev != 0
			if err := s.store.UpdateTrigger(ctx, &tr, mask, prevRev, prevRevKnown, nil); err != nil {
				if errors.Is(err, store.ErrRevisionConflict) || errors.Is(err, store.ErrNotFound) {
					slog.Warn("Trigger installation agentRole backfill: skipping trigger modified concurrently",
						"trigger_id", tr.ID, "project_id", tr.ProjectID, "error", err)
					res.Skipped = append(res.Skipped, TriggerInstallationRoleBackfillSkip{
						TriggerID: tr.ID,
						Reason:    "revision_conflict",
					})
					continue
				}
				return res, fmt.Errorf("updating trigger %q: %w", tr.ID, err)
			}

			res.Updated = append(res.Updated, tr.ID)
			summaryBytes, _ := json.Marshal(triggerInstallationRoleBackfillAuditSummary{
				TriggerID:      tr.ID,
				ProjectID:      tr.ProjectID,
				UpdatedActions: updatedActions,
			})
			s.emitMutationAudit(ctx, &store.MutationAuditRecord{
				MutationType:       mutationTypeTriggerInstallationRoleBackfill,
				ActorPrincipalKind: "system",
				ActorPrincipalID:   "system",
				TargetType:         "trigger",
				TargetID:           tr.ID,
				CanDelegateResult:  "allow",
				AfterSummary:       string(summaryBytes),
			})
		}

		slog.Info("Trigger installation agentRole backfill: page progress",
			"examined", res.Examined, "updated", len(res.Updated), "skipped", len(res.Skipped))

		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	return res, nil
}
