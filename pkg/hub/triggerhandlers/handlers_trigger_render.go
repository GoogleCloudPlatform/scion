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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
)

// TriggerRenderUsedVar describes one placeholder path expanded while rendering
// a trigger slot. Values are never attached to this DTO.
type TriggerRenderUsedVar struct {
	Path  string `json:"path"`
	Class string `json:"class"`
}

// TriggerRenderSlotResult holds the rendered text and used variables for one slot.
type TriggerRenderSlotResult struct {
	Rendered string                 `json:"rendered"`
	Used     []TriggerRenderUsedVar `json:"used"`
}

// TriggerRenderSlots holds rendered slot outputs keyed by slot name.
type TriggerRenderSlots struct {
	Task         *TriggerRenderSlotResult           `json:"task,omitempty"`
	Name         *TriggerRenderSlotResult           `json:"name,omitempty"`
	Branch       *TriggerRenderSlotResult           `json:"branch,omitempty"`
	Labels       map[string]TriggerRenderSlotResult `json:"labels,omitempty"`
	ReuseMessage *TriggerRenderSlotResult           `json:"reuseMessage,omitempty"`
	Message      *TriggerRenderSlotResult           `json:"message,omitempty"`
	Body         *TriggerRenderSlotResult           `json:"body,omitempty"`
	Emoji        *TriggerRenderSlotResult           `json:"emoji,omitempty"`
}

// TriggerRenderError describes one content-free compile or render failure for a slot.
type TriggerRenderError struct {
	Slot    string `json:"slot"`
	Path    string `json:"path,omitempty"`
	Kind    string `json:"kind"`
	Message string `json:"message,omitempty"`
}

// TriggerRenderResponse is the API representation of
// POST /api/v1/projects/{projectId}/triggers/{id}/render?eventId=<id> (Stage 2 §5.8).
// Expanded event values appear only in this response and are never logged.
type TriggerRenderResponse struct {
	Slots              TriggerRenderSlots   `json:"slots"`
	Errors             []TriggerRenderError `json:"errors"`
	Notes              []string             `json:"notes,omitempty"`
	EffectiveAgentRole string               `json:"effectiveAgentRole,omitempty"`
	StoredAgentRole    string               `json:"storedAgentRole,omitempty"`
	AgentRoleSource    string               `json:"agentRoleSource,omitempty"`
}

// RenderTrigger handles POST /api/v1/projects/{projectId}/triggers/{id}/render?eventId=<id>.
// It requires trigger.read on the trigger and read access on the event under the
// caller's own identity, exercises no recorded authority, creates nothing, and
// never logs event or rendered values (Stage 2 §5.8, §9.2).
func (svc Service) RenderTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}
	ctx := r.Context()

	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
		return
	}

	eventID := strings.TrimSpace(r.URL.Query().Get("eventId"))
	if eventID == "" {
		apierr.ValidationError(w, "eventId query parameter is required", nil)
		return
	}

	ev, err := st.GetTriggerEvent(ctx, eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "Trigger event")
			return
		}
		slog.ErrorContext(ctx, "trigger render: failed to load trigger event",
			"project_id", projectID, "trigger_id", triggerID, "event_id", eventID, "error", err)
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if ev == nil || ev.ProjectID != projectID {
		apierr.NotFound(w, "Trigger event")
		return
	}
	if policy, ok := trigger.LookupSourceKind(ev.SourceKind); ok && policy.HideStoredEvents {
		apierr.NotFound(w, "Trigger event")
		return
	}
	if !svc.d.AuthorizeTriggerEventRow(w, r, projectID, authzkernel.ActionRead, ev) {
		return
	}
	if trigger.DirectChatEventExcluded(tr, trigger.FireEventFromStored(ev, nil)) {
		apierr.Forbidden(w)
		return
	}

	project, pErr := st.GetProject(ctx, projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			apierr.NotFound(w, "Project")
			return
		}
		slog.ErrorContext(ctx, "trigger render: failed to load project",
			"project_id", projectID, "trigger_id", triggerID, "event_id", eventID, "error", pErr)
		apierr.WriteErrorFromErr(w, pErr, "")
		return
	}
	if project == nil {
		apierr.NotFound(w, "Project")
		return
	}
	projectName := project.Name

	sourceName := ""
	signatureMode := ""
	var ep *store.WebhookEndpoint
	if ev.SourceKind == store.TriggerSourceKindWebhook && ev.SourceID != "" {
		if loaded, epErr := st.GetWebhookEndpoint(ctx, ev.SourceID); epErr == nil && loaded != nil && loaded.ProjectID == projectID {
			ep = loaded
			sourceName = loaded.Name
		}
	}
	if sourceName == "" && ev.Attributes != nil {
		sourceName = ev.Attributes["endpoint_name"]
	}
	if ev.SourceKind == store.TriggerSourceKindWebhook {
		signatureMode = trigger.WebhookEventVerificationMode(ev.Attributes, ep)
	} else if ev.Attributes != nil {
		signatureMode = ev.Attributes["signature_mode"]
	}

	fireReq := hubfire.FireRequest{
		ProjectID: projectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
		},
		Event: trigger.FireEventFromStored(ev, &hubfire.FireTriggerRef{
			ID:          tr.ID,
			Name:        tr.Name,
			SubjectMode: tr.SubjectMode,
		}),
	}
	vars := svc.d.BuildDispatchTemplateVars(fireReq, projectName, sourceName, signatureMode)

	resp := TriggerRenderResponse{
		Errors: []TriggerRenderError{},
	}

	actions, actErr := TriggerActions(*tr)
	if actErr != nil || len(actions) == 0 {
		resp.Errors = append(resp.Errors, TriggerRenderError{
			Slot:    "action",
			Kind:    "invalid_payload",
			Message: "stored trigger actions could not be decoded",
		})
		apierr.WriteJSON(w, http.StatusOK, resp)
		return
	}
	actionIdx := 0
	if rawIdx := strings.TrimSpace(r.URL.Query().Get("actionIndex")); rawIdx != "" {
		parsedIdx, pErr := strconv.Atoi(rawIdx)
		if pErr != nil || parsedIdx < 0 || parsedIdx >= len(actions) {
			apierr.ValidationError(w, "actionIndex out of range", map[string]any{"field": "actionIndex"})
			return
		}
		actionIdx = parsedIdx
	}
	selectedAction := actions[actionIdx]

	switch selectedAction.Type {
	case store.TriggerActionDispatchAgent:
		var p firepayload.DispatchAgentEventPayload
		if err := json.Unmarshal([]byte(selectedAction.Payload), &p); err != nil {
			resp.Errors = append(resp.Errors, TriggerRenderError{
				Slot:    "action",
				Kind:    "invalid_payload",
				Message: "stored dispatch_agent action payload could not be decoded",
			})
			apierr.WriteJSON(w, http.StatusOK, resp)
			return
		}

		// Render stays authority-free: compute the GitHub-unavailable trailer
		// note from the stored githubToken mode and the project's GitHub App
		// installation without evaluating the trigger's recorded FireAuthority.
		effectiveGitHubToken := svc.d.ResolveEffectiveDispatchGitHubToken(p.GithubToken, ev.SourceKind)
		resp.EffectiveAgentRole, resp.StoredAgentRole, resp.AgentRoleSource = svc.d.ResolveEffectiveDispatchRole(project, p, effectiveGitHubToken)
		githubAccessUnavailable := effectiveGitHubToken == firepayload.DispatchAgentGitHubTokenInstallation &&
			!svc.d.HasProjectGitHubMintInstallation(project)
		frameOpt := triggertemplate.WithFrame(svc.d.BuildDispatchFrameContext(
			ev.SourceKind,
			sourceName,
			signatureMode,
			ev.ID,
			githubAccessUnavailable,
		))
		resp.Notes = append(resp.Notes,
			"Preview is authority-free: it does not evaluate the trigger's recorded author standing, parent-agent role/githubToken caps, delegation ceiling, or live GitHub App token minting.")

		if res, rErr := renderSlotPreview(p.Task, triggertemplate.SlotTask, vars, p.UntrustedVars, frameOpt); rErr != nil {
			resp.Errors = append(resp.Errors, toTriggerRenderError(triggertemplate.SlotTask, rErr))
		} else {
			resp.Slots.Task = &res
		}

		if p.AgentName != "" {
			if res, rErr := renderSlotPreview(p.AgentName, triggertemplate.SlotName, vars, p.UntrustedVars); rErr != nil {
				resp.Errors = append(resp.Errors, toTriggerRenderError(triggertemplate.SlotName, rErr))
			} else {
				resp.Slots.Name = &res
			}
		}

		if p.Branch != "" {
			if res, rErr := renderSlotPreview(p.Branch, triggertemplate.SlotBranch, vars, p.UntrustedVars); rErr != nil {
				resp.Errors = append(resp.Errors, toTriggerRenderError(triggertemplate.SlotBranch, rErr))
			} else {
				if trimmed, cut := strings.CutPrefix(res.Rendered, "refs/heads/"); cut {
					if err := gitref.ValidBranch(trimmed); err != nil {
						resp.Errors = append(resp.Errors, TriggerRenderError{
							Slot:    triggertemplate.SlotBranch,
							Kind:    string(triggertemplate.KindValueRejected),
							Message: "rendered branch failed validation after stripping refs/heads/ prefix",
						})
					} else {
						res.Rendered = trimmed
						resp.Slots.Branch = &res
					}
				} else {
					resp.Slots.Branch = &res
				}
			}
		}

		if len(p.Labels) > 0 {
			keys := make([]string, 0, len(p.Labels))
			for k := range p.Labels {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			renderedLabels := make(map[string]TriggerRenderSlotResult, len(keys))
			merged := make(map[string]string, len(keys)+firepayload.HubAppliedTriggerLabelCount)
			allLabelsOK := true
			for _, k := range keys {
				res, rErr := renderSlotPreview(p.Labels[k], triggertemplate.SlotLabel, vars, p.UntrustedVars)
				if rErr != nil {
					allLabelsOK = false
					resp.Errors = append(resp.Errors, toTriggerRenderError(triggertemplate.SlotLabel+"."+k, rErr))
					continue
				}
				renderedLabels[k] = res
				merged[k] = res.Rendered
			}
			if len(renderedLabels) > 0 {
				resp.Slots.Labels = renderedLabels
			}
			if allLabelsOK {
				merged[firepayload.TriggerLabelKeyTrigger] = tr.ID
				merged[firepayload.TriggerLabelKeyTriggerEvent] = ev.ID
				merged[firepayload.TriggerLabelKeyTriggerSource] = ev.SourceKind
				if err := labels.Validate(merged); err != nil {
					resp.Errors = append(resp.Errors, TriggerRenderError{
						Slot:    triggertemplate.SlotLabel,
						Kind:    string(triggertemplate.KindValueRejected),
						Message: "rendered labels failed validation",
					})
				}
			}
		}

		if p.ReuseMessage != "" {
			if res, rErr := renderSlotPreview(p.ReuseMessage, triggertemplate.SlotMessage, vars, p.UntrustedVars); rErr != nil {
				resp.Errors = append(resp.Errors, toTriggerRenderError("reuseMessage", rErr))
			} else {
				resp.Slots.ReuseMessage = &res
			}
		}

	case store.TriggerActionMessage:
		var p firepayload.MessageEventPayload
		if err := json.Unmarshal([]byte(selectedAction.Payload), &p); err != nil {
			resp.Errors = append(resp.Errors, TriggerRenderError{
				Slot:    "action",
				Kind:    "invalid_payload",
				Message: "stored message action payload could not be decoded",
			})
			apierr.WriteJSON(w, http.StatusOK, resp)
			return
		}
		if res, rErr := renderSlotPreview(p.Message, triggertemplate.SlotMessage, vars, p.UntrustedVars); rErr != nil {
			resp.Errors = append(resp.Errors, toTriggerRenderError(triggertemplate.SlotMessage, rErr))
		} else {
			if p.Plain {
				hasUntrusted := false
				for _, u := range res.Used {
					if u.Class == string(triggertemplate.ClassUntrusted) {
						hasUntrusted = true
						break
					}
				}
				if hasUntrusted {
					resp.Errors = append(resp.Errors, TriggerRenderError{
						Slot:    triggertemplate.SlotMessage,
						Kind:    "plain_with_untrusted",
						Message: "plain message delivery cannot be combined with untrusted event placeholders",
					})
					break
				}
			}
			resp.Slots.Message = &res
		}

	case store.TriggerActionGitHubComment:
		var p github.CommentActionPayload
		if err := json.Unmarshal([]byte(selectedAction.Payload), &p); err != nil {
			resp.Errors = append(resp.Errors, TriggerRenderError{
				Slot:    "action",
				Kind:    "invalid_payload",
				Message: "stored github.comment action payload could not be decoded",
			})
			apierr.WriteJSON(w, http.StatusOK, resp)
			return
		}
		commentVars := svc.d.BuildGitHubCommentTemplateVars(fireReq.Event, project)
		if res, rErr := renderSlotPreview(p.Body, firepayload.TriggerTemplateSlotGitHubCommentBody, commentVars, p.UntrustedVars); rErr != nil {
			resp.Errors = append(resp.Errors, toTriggerRenderError(firepayload.TriggerTemplateSlotGitHubCommentBody, rErr))
		} else {
			resp.Slots.Body = &res
		}

	case store.TriggerActionReact:
		var p struct {
			Emoji     string            `json:"emoji,omitempty"`
			EmojiName string            `json:"emojiName,omitempty"`
			ByAnswer  map[string]string `json:"by_answer,omitempty"`
		}
		if err := json.Unmarshal([]byte(selectedAction.Payload), &p); err != nil || (strings.TrimSpace(p.Emoji) == "" && len(p.ByAnswer) == 0) {
			resp.Errors = append(resp.Errors, TriggerRenderError{
				Slot:    "action",
				Kind:    "invalid_payload",
				Message: "stored react action payload could not be decoded",
			})
			apierr.WriteJSON(w, http.StatusOK, resp)
			return
		}
		var rendered string
		if len(p.ByAnswer) > 0 {
			keys := make([]string, 0, len(p.ByAnswer))
			for k := range p.ByAnswer {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%s", k, p.ByAnswer[k]))
			}
			rendered = strings.Join(parts, ", ")
			if p.Emoji != "" {
				if p.EmojiName != "" {
					rendered = fmt.Sprintf("%s (fallback: %s (%s))", rendered, p.Emoji, p.EmojiName)
				} else {
					rendered = fmt.Sprintf("%s (fallback: %s)", rendered, p.Emoji)
				}
			}
		} else {
			rendered = p.Emoji
			if p.EmojiName != "" {
				rendered = fmt.Sprintf("%s (%s)", p.Emoji, p.EmojiName)
			}
		}
		resp.Slots.Emoji = &TriggerRenderSlotResult{
			Rendered: rendered,
			Used:     []TriggerRenderUsedVar{},
		}

	default:
		resp.Errors = append(resp.Errors, TriggerRenderError{
			Slot:    "action",
			Kind:    "unsupported_action",
			Message: "trigger action type does not support template rendering",
		})
	}

	apierr.WriteJSON(w, http.StatusOK, resp)
}

func renderSlotPreview(raw, slot string, vars triggertemplate.Vars, allowed []string, opts ...triggertemplate.RenderOption) (TriggerRenderSlotResult, error) {
	tmpl, err := triggertemplate.Parse(raw, slot)
	if err != nil {
		return TriggerRenderSlotResult{}, err
	}
	rendered, report, err := tmpl.Render(vars, allowed, opts...)
	if err != nil {
		return TriggerRenderSlotResult{}, err
	}
	used := make([]TriggerRenderUsedVar, len(report.Used))
	for i, u := range report.Used {
		used[i] = TriggerRenderUsedVar{
			Path:  u.Path,
			Class: string(u.Class),
		}
	}
	return TriggerRenderSlotResult{
		Rendered: rendered,
		Used:     used,
	}, nil
}

func toTriggerRenderError(slot string, err error) TriggerRenderError {
	var re *triggertemplate.RenderError
	if errors.As(err, &re) {
		return TriggerRenderError{
			Slot:    slot,
			Path:    re.Path,
			Kind:    string(re.Kind),
			Message: re.Reason,
		}
	}
	var ue *triggertemplate.UntrustedVarError
	if errors.As(err, &ue) {
		return TriggerRenderError{
			Slot:    slot,
			Path:    ue.Path,
			Kind:    "untrusted_var_not_allowed",
			Message: ue.Error(),
		}
	}
	var pe *triggertemplate.ParseError
	if errors.As(err, &pe) {
		return TriggerRenderError{
			Slot:    slot,
			Kind:    "invalid_template",
			Message: pe.Message,
		}
	}
	return TriggerRenderError{
		Slot:    slot,
		Kind:    string(triggertemplate.KindValueRejected),
		Message: "template render failed",
	}
}
