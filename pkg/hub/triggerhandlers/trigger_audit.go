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

package triggerhandlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Trigger authoring mutation audit kinds (ptone/scion#9827).
// Pause ("trigger_pause"), delete ("trigger_delete"), role-change
// ("trigger_agent_role_change"), and backfill detail
// ("trigger_installation_role_backfill") keep their existing records.
const (
	TriggerMutationTypeCreate    = "trigger_create"
	TriggerMutationTypeUpdate    = "trigger_update"
	TriggerMutationTypeResume    = "trigger_resume"
	TriggerMutationTypeNormalise = "trigger_normalise"
)

// Content-free field classes recorded in TriggerAuthoringAuditSummary.ChangedFields.
// Never record field values, rule text, payloads, or argv.
const (
	TriggerAuditFieldName                 = "name"
	TriggerAuditFieldDescription          = "description"
	TriggerAuditFieldSource               = "source"
	TriggerAuditFieldMatch                = "match"
	TriggerAuditFieldMatchForm            = "match_form"
	TriggerAuditFieldSubject              = "subject"
	TriggerAuditFieldActions              = "actions"
	TriggerAuditFieldLimits               = "limits"
	TriggerAuditFieldMaxEventAge          = "max_event_age"
	TriggerAuditFieldIncludeAgentMessages = "include_agent_messages"
	TriggerAuditFieldNotify               = "notify"
	TriggerAuditFieldStatus               = "status"
)

const (
	triggerAuditActorPrincipal = "principal"
	triggerAuditActorSystem    = "system"
)

// TriggerExecActionAuditSummary is the content-free audit projection of one
// exec trigger action.
//
// CommandSHA256 is the lowercase hex SHA-256 of argv encoded as a canonical
// JSON array of strings (compact separators, HTML escaping disabled via
// json.Encoder.SetEscapeHTML(false) so '&', '<', and '>' stay raw UTF-8),
// computed by agentcontrol.ExecArgvDigest. It is never a prefix or raw argv
// string.
type TriggerExecActionAuditSummary struct {
	Argc          int    `json:"argc"`
	CommandSHA256 string `json:"command_sha256"`
}

// TriggerAuthoringAuditSummary is the canonical content-free JSON payload
// stored in MutationAuditRecord.AfterSummary for trigger_create,
// trigger_update, trigger_resume, and trigger_normalise records.
//
// Never include trigger name, description, rule text, match.form, action
// payloads/templates/tasks/messages, target agent names, secrets, error text,
// or exec argv.
type TriggerAuthoringAuditSummary struct {
	TriggerID      string                          `json:"trigger_id"`
	ProjectID      string                          `json:"project_id"`
	Kind           string                          `json:"kind"`
	ChangedFields  []string                        `json:"changed_fields"`
	RevisionBefore int64                           `json:"revision_before"`
	RevisionAfter  int64                           `json:"revision_after"`
	Actor          string                          `json:"actor"`
	Reattributed   bool                            `json:"reattributed"`
	SourceKind     string                          `json:"source_kind"`
	SourceID       string                          `json:"source_id,omitempty"`
	ActionTypes    []string                        `json:"action_types,omitempty"`
	TargetAgentIDs []string                        `json:"target_agent_ids,omitempty"`
	ExecActions    []TriggerExecActionAuditSummary `json:"exec_actions,omitempty"`
	ProposalID     string                          `json:"proposal_id,omitempty"`
	DecisionRef    string                          `json:"decision_ref,omitempty"`
}

// TriggerAuthoringAuditInput describes one trigger authoring or system
// normalisation mutation to audit via WriteTriggerAuthoringAudit.
type TriggerAuthoringAuditInput struct {
	Trigger        *store.Trigger
	ChangedFields  []string
	RevisionBefore int64
	RevisionAfter  int64
	SystemActor    bool
	Reattributed   bool
	AuditCause     *TriggerAuditCause
}

// WriteTriggerAuthoringAudit is the sole writer for trigger_create,
// trigger_update, trigger_resume, and trigger_normalise mutation audit records
// (ptone/scion#9827). Every trigger create, PATCH, resume, and system
// normalisation site calls this helper directly inside its mutation transaction
// immediately after the store write, passing kind as a direct parameter so
// authzop's catalog event-type scanner resolves the written mutation types.
//
// WriteTriggerAuthoringAudit never calls any trigger-mutating store method; it
// only writes the content-free MutationAuditRecord via tx.CreateMutationAudit.
func WriteTriggerAuthoringAudit(
	ctx context.Context,
	tx store.Store,
	kind string,
	applyActor func(context.Context, *store.MutationAuditRecord),
	input TriggerAuthoringAuditInput,
) error {
	if tx == nil {
		return errors.New("trigger authoring audit: store transaction is nil")
	}
	if input.Trigger == nil || input.Trigger.ID == "" {
		return errors.New("trigger authoring audit: trigger is nil or missing ID")
	}
	switch kind {
	case TriggerMutationTypeCreate,
		TriggerMutationTypeUpdate,
		TriggerMutationTypeResume,
		TriggerMutationTypeNormalise:
	default:
		return fmt.Errorf("trigger authoring audit: unsupported kind %q", kind)
	}

	actorLabel := triggerAuditActorPrincipal
	if input.SystemActor {
		actorLabel = triggerAuditActorSystem
	}

	actionTypes, targetAgentIDs, execActions := extractTriggerAuditActionMetadata(*input.Trigger)

	summary := TriggerAuthoringAuditSummary{
		TriggerID:      input.Trigger.ID,
		ProjectID:      input.Trigger.ProjectID,
		Kind:           kind,
		ChangedFields:  normalizeAuditFieldClasses(input.ChangedFields),
		RevisionBefore: input.RevisionBefore,
		RevisionAfter:  input.RevisionAfter,
		Actor:          actorLabel,
		Reattributed:   input.Reattributed,
		SourceKind:     input.Trigger.SourceKind,
		SourceID:       input.Trigger.SourceID,
		ActionTypes:    actionTypes,
		TargetAgentIDs: targetAgentIDs,
		ExecActions:    execActions,
	}
	if input.AuditCause != nil {
		summary.ProposalID = input.AuditCause.ProposalID
		summary.DecisionRef = input.AuditCause.DecisionRef
	}

	summaryBytes, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("trigger authoring audit: marshal summary: %w", err)
	}

	rec := &store.MutationAuditRecord{
		MutationType:      kind,
		TargetType:        permissions.ResourceTrigger,
		TargetID:          input.Trigger.ID,
		Timestamp:         time.Now(),
		CanDelegateResult: "allow",
		AfterSummary:      string(summaryBytes),
	}
	if input.SystemActor {
		rec.ActorPrincipalKind = triggerAuditActorSystem
		rec.ActorPrincipalID = triggerAuditActorSystem
	} else {
		if applyActor != nil {
			applyActor(ctx, rec)
		}
		if rec.ActorPrincipalKind == "" {
			rec.ActorPrincipalKind = "hub"
			rec.ActorPrincipalID = "hub"
		}
	}

	return tx.CreateMutationAudit(ctx, rec)
}

func (svc Service) auditActorApplier() func(context.Context, *store.MutationAuditRecord) {
	if svc.d == nil {
		return nil
	}
	return svc.d.ApplyAuditActor
}

// ChangedFieldsFromMask maps a store.TriggerFieldMask to sorted, deduplicated
// content-free field classes.
func ChangedFieldsFromMask(mask store.TriggerFieldMask) []string {
	var out []string
	if mask.Name {
		out = append(out, TriggerAuditFieldName)
	}
	if mask.Description {
		out = append(out, TriggerAuditFieldDescription)
	}
	if mask.SourceKind || mask.SourceID {
		out = append(out, TriggerAuditFieldSource)
	}
	if mask.MatchTypes || mask.MatchDialect || mask.MatchRule || mask.MatchRules {
		out = append(out, TriggerAuditFieldMatch)
	}
	if mask.MatchForm {
		out = append(out, TriggerAuditFieldMatchForm)
	}
	if mask.SubjectDialect || mask.SubjectRule || mask.SubjectMode || mask.CoalesceWindowSeconds {
		out = append(out, TriggerAuditFieldSubject)
	}
	if mask.Actions || mask.ActionType || mask.ActionPayload {
		out = append(out, TriggerAuditFieldActions)
	}
	if mask.MaxFiresPerMinute || mask.MaxConcurrentDispatches {
		out = append(out, TriggerAuditFieldLimits)
	}
	if mask.MaxEventAgeSeconds {
		out = append(out, TriggerAuditFieldMaxEventAge)
	}
	if mask.IncludeAgentMessages {
		out = append(out, TriggerAuditFieldIncludeAgentMessages)
	}
	if mask.Notify {
		out = append(out, TriggerAuditFieldNotify)
	}
	if mask.Status {
		out = append(out, TriggerAuditFieldStatus)
	}
	return normalizeAuditFieldClasses(out)
}

// ChangedFieldsForCreate returns the sorted, content-free field classes
// populated on a newly created trigger.
func ChangedFieldsForCreate(tr *store.Trigger) []string {
	if tr == nil {
		return []string{}
	}
	fields := []string{
		TriggerAuditFieldName,
		TriggerAuditFieldSource,
		TriggerAuditFieldMatch,
		TriggerAuditFieldActions,
	}
	if tr.Description != "" {
		fields = append(fields, TriggerAuditFieldDescription)
	}
	if tr.MatchForm != "" {
		fields = append(fields, TriggerAuditFieldMatchForm)
	}
	if tr.SubjectRule != "" || (tr.SubjectMode != "" && tr.SubjectMode != store.TriggerSubjectModeNew) || tr.CoalesceWindowSeconds > 0 {
		fields = append(fields, TriggerAuditFieldSubject)
	}
	if tr.MaxFiresPerMinute > 0 || tr.MaxConcurrentDispatches > 0 {
		fields = append(fields, TriggerAuditFieldLimits)
	}
	if tr.MaxEventAgeSeconds > 0 {
		fields = append(fields, TriggerAuditFieldMaxEventAge)
	}
	if tr.IncludeAgentMessages {
		fields = append(fields, TriggerAuditFieldIncludeAgentMessages)
	}
	if tr.Notify != nil {
		fields = append(fields, TriggerAuditFieldNotify)
	}
	return normalizeAuditFieldClasses(fields)
}

func normalizeAuditFieldClasses(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, f := range in {
		if f == "" {
			continue
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func extractTriggerAuditActionMetadata(tr store.Trigger) (actionTypes []string, targetAgentIDs []string, execActions []TriggerExecActionAuditSummary) {
	actions, err := TriggerActions(tr)
	if err != nil || len(actions) == 0 {
		return nil, nil, nil
	}

	actionTypes = make([]string, 0, len(actions))
	targetSet := make(map[string]struct{})
	for _, act := range actions {
		if act.Type != "" {
			actionTypes = append(actionTypes, act.Type)
		}
		switch act.Type {
		case store.TriggerActionMessage:
			var p firepayload.MessageEventPayload
			if json.Unmarshal([]byte(act.Payload), &p) == nil && p.AgentID != "" {
				targetSet[p.AgentID] = struct{}{}
			}
		case store.TriggerActionExec:
			var p firepayload.ScheduledExecPayload
			if json.Unmarshal([]byte(act.Payload), &p) == nil {
				if p.AgentID != "" {
					targetSet[p.AgentID] = struct{}{}
				}
				execActions = append(execActions, TriggerExecActionAuditSummary{
					Argc:          len(p.Command),
					CommandSHA256: agentcontrol.ExecArgvDigest(p.Command),
				})
			}
		}
	}
	if len(targetSet) > 0 {
		targetAgentIDs = make([]string, 0, len(targetSet))
		for id := range targetSet {
			targetAgentIDs = append(targetAgentIDs, id)
		}
		sort.Strings(targetAgentIDs)
	}
	return actionTypes, targetAgentIDs, execActions
}
