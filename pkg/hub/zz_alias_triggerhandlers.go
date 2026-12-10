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

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"encoding/json"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

type (
	AgentAuthoringFlipOutcome                 = triggerhandlers.AgentAuthoringFlipOutcome
	AgentAuthoringFlipRequest                 = triggerhandlers.AgentAuthoringFlipRequest
	CreateTriggerRequest                      = triggerhandlers.CreateTriggerRequest
	FireActionPreview                         = triggerhandlers.FireActionPreview
	ListTriggerEventsResponse                 = triggerhandlers.ListTriggerEventsResponse
	ListTriggerFiresResponse                  = triggerhandlers.ListTriggerFiresResponse
	ListTriggersResponse                      = triggerhandlers.ListTriggersResponse
	ListWebhookEndpointsResponse              = triggerhandlers.ListWebhookEndpointsResponse
	ProjectGitHubTriggerPrimaryRef            = triggerhandlers.ProjectGitHubTriggerPrimaryRef
	ProjectGitHubTriggerRoutingView           = triggerhandlers.ProjectGitHubTriggerRoutingView
	ProjectGitHubTriggerSettingsResponse      = triggerhandlers.ProjectGitHubTriggerSettingsResponse
	ProjectGitHubTriggerSettingsUpdateRequest = triggerhandlers.ProjectGitHubTriggerSettingsUpdateRequest
	SimulateEventSummary                      = triggerhandlers.SimulateEventSummary
	SimulateTriggersRequest                   = triggerhandlers.SimulateTriggersRequest
	SimulateTriggersResponse                  = triggerhandlers.SimulateTriggersResponse
	TriggerActionSpec                         = triggerhandlers.TriggerActionSpec
	TriggerAuditCause                         = triggerhandlers.TriggerAuditCause
	TriggerDialectCapability                  = triggerhandlers.TriggerDialectCapability
	TriggerDispatchActionPairing              = triggerhandlers.TriggerDispatchActionPairing
	TriggerDispatchRoleChangeRecord           = triggerhandlers.TriggerDispatchRoleChangeRecord
	TriggerElementFailure                     = triggerhandlers.TriggerElementFailure
	TriggerEventDetailResponse                = triggerhandlers.TriggerEventDetailResponse
	TriggerEventPublisher                     = triggerhandlers.TriggerEventPublisher
	TriggerEventSummaryResponse               = triggerhandlers.TriggerEventSummaryResponse
	TriggerFireResponse                       = triggerhandlers.TriggerFireResponse
	TriggerLintWarning                        = triggerhandlers.TriggerLintWarning
	TriggerMatchFormPatch                     = triggerhandlers.TriggerMatchFormPatch
	TriggerMatchPatchSpec                     = triggerhandlers.TriggerMatchPatchSpec
	TriggerMatchRuleSpec                      = triggerhandlers.TriggerMatchRuleSpec
	TriggerMatchSpec                          = triggerhandlers.TriggerMatchSpec
	TriggerMatchValidationOpts                = triggerhandlers.TriggerMatchValidationOpts
	TriggerNotifyPatchSpec                    = triggerhandlers.TriggerNotifyPatchSpec
	TriggerNotifySpec                         = triggerhandlers.TriggerNotifySpec
	TriggerPresetCompileErrorView             = triggerhandlers.TriggerPresetCompileErrorView
	TriggerPresetFieldErrorView               = triggerhandlers.TriggerPresetFieldErrorView
	TriggerRenderError                        = triggerhandlers.TriggerRenderError
	TriggerRenderResponse                     = triggerhandlers.TriggerRenderResponse
	TriggerRenderSlotResult                   = triggerhandlers.TriggerRenderSlotResult
	TriggerRenderSlots                        = triggerhandlers.TriggerRenderSlots
	TriggerRenderUsedVar                      = triggerhandlers.TriggerRenderUsedVar
	TriggerResponse                           = triggerhandlers.TriggerResponse
	TriggerRevealer                           = triggerhandlers.TriggerRevealer
	TriggerRuleTrace                          = triggerhandlers.TriggerRuleTrace
	TriggerRuleTraceElement                   = triggerhandlers.TriggerRuleTraceElement
	TriggerSourceSpec                         = triggerhandlers.TriggerSourceSpec
	TriggerSubjectPatchSpec                   = triggerhandlers.TriggerSubjectPatchSpec
	TriggerSubjectSpec                        = triggerhandlers.TriggerSubjectSpec
	TriggerTxHooks                            = triggerhandlers.TriggerTxHooks
	UpdateTriggerRequest                      = triggerhandlers.UpdateTriggerRequest
	ValidateTriggerMatchRequest               = triggerhandlers.ValidateTriggerMatchRequest
	ValidateTriggerMatchResponse              = triggerhandlers.ValidateTriggerMatchResponse
	WebhookEndpointBoundAgent                 = triggerhandlers.WebhookEndpointBoundAgent
	WebhookEndpointCreatedResponse            = triggerhandlers.WebhookEndpointCreatedResponse
	WebhookEndpointRateLimitSpec              = triggerhandlers.WebhookEndpointRateLimitSpec
	WebhookEndpointResponse                   = triggerhandlers.WebhookEndpointResponse
	WebhookEndpointRotatedResponse            = triggerhandlers.WebhookEndpointRotatedResponse
	noOpTriggerRevealer                       = triggerhandlers.NoOpTriggerRevealer
	triggerAuthz                              = triggerhandlers.TriggerAuthz
	triggerService                            = triggerhandlers.Service
	triggerServiceDeps                        = triggerhandlers.Deps
)

const (
	AgentAuthoringFlipContinue             = triggerhandlers.AgentAuthoringFlipContinue
	AgentAuthoringFlipHandled              = triggerhandlers.AgentAuthoringFlipHandled
	AnnotationGitHubTriggersPrefix         = triggerhandlers.AnnotationGitHubTriggersPrefix
	AnnotationGitHubTriggersUnmatchedReply = triggerhandlers.AnnotationGitHubTriggersUnmatchedReply
	AnnotationGitHubTriggersUnmatchedText  = triggerhandlers.AnnotationGitHubTriggersUnmatchedText
	AnnotationGitHubTriggersUpdatedBy      = triggerhandlers.AnnotationGitHubTriggersUpdatedBy
	MaxGitHubTriggersUnmatchedTextBytes    = triggerhandlers.MaxGitHubTriggersUnmatchedTextBytes
	TriggerDialectReasonExperimentOff      = triggerhandlers.TriggerDialectReasonExperimentOff
	TriggerDialectReasonNoUsableInstance   = triggerhandlers.TriggerDialectReasonNoUsableInstance
	TriggerDialectReasonNotGranted         = triggerhandlers.TriggerDialectReasonNotGranted
	WarningGitHubTriggersMultiProjectRepo  = triggerhandlers.WarningGitHubTriggersMultiProjectRepo
	defaultTriggerSimulateRateWindow       = triggerhandlers.DefaultTriggerSimulateRateWindow
	defaultWebhookMatchType                = triggerhandlers.DefaultWebhookMatchType
	maxTriggerDescriptionLen               = triggerhandlers.MaxTriggerDescriptionLen
	maxTriggerRequestBodyBytes             = triggerhandlers.MaxTriggerRequestBodyBytes
)

func actionSpecIsDispatchClass(p0 triggerhandlers.TriggerActionSpec) bool {
	return triggerhandlers.ActionSpecIsDispatchClass(p0)
}

func actionSpecsHaveDispatchClass(p0 []triggerhandlers.TriggerActionSpec) bool {
	return triggerhandlers.ActionSpecsHaveDispatchClass(p0)
}

func actionsRequireReplayProtection(p0 []store.TriggerAction) bool {
	return triggerhandlers.ActionsRequireReplayProtection(p0)
}

func buildTriggerActionSpecRaw(p0 string, p1 string) triggerhandlers.TriggerActionSpec {
	return triggerhandlers.BuildTriggerActionSpecRaw(p0, p1)
}

func buildTriggerResponse(p0 triggerhandlers.TriggerRevealer, p1 store.Trigger) triggerhandlers.TriggerResponse {
	return triggerhandlers.BuildTriggerResponse(p0, p1)
}

func changesGitHubTriggerAnnotations(p0 map[string]string, p1 map[string]string) bool {
	return triggerhandlers.ChangesGitHubTriggerAnnotations(p0, p1)
}

func copyTriggerStringListMap(p0 map[string][]string) map[string][]string {
	return triggerhandlers.CopyTriggerStringListMap(p0)
}

func formatTriggerCoalesceWindow(p0 int) string {
	return triggerhandlers.FormatTriggerCoalesceWindow(p0)
}

func hasAmbiguousScalarWithRules(p0 string, p1 string) bool {
	return triggerhandlers.HasAmbiguousScalarWithRules(p0, p1)
}

func isZeroTriggerActionSpec(p0 triggerhandlers.TriggerActionSpec) bool {
	return triggerhandlers.IsZeroTriggerActionSpec(p0)
}

func newTriggerService(p0 triggerhandlers.Deps) triggerhandlers.Service {
	return triggerhandlers.New(p0)
}

func normalizedTriggerRuleDialect(p0 string) string {
	return triggerhandlers.NormalizedTriggerRuleDialect(p0)
}

func readProjectGitHubTriggerSettings(p0 map[string]string) (bool, string) {
	return triggerhandlers.ReadProjectGitHubTriggerSettings(p0)
}

func readTriggerRequestJSON(p0 http.ResponseWriter, p1 *http.Request, p2 any) bool {
	return triggerhandlers.ReadTriggerRequestJSON(p0, p1, p2)
}

func resolveRequestTriggerActions(p0 http.ResponseWriter, p1 *triggerhandlers.TriggerActionSpec, p2 *[]triggerhandlers.TriggerActionSpec, p3 bool) ([]triggerhandlers.TriggerActionSpec, bool, bool) {
	return triggerhandlers.ResolveRequestTriggerActions(p0, p1, p2, p3)
}

func sanitizeEventContentType(p0 string) string {
	return triggerhandlers.SanitizeEventContentType(p0)
}

func triggerActions(p0 store.Trigger) ([]store.TriggerAction, error) {
	return triggerhandlers.TriggerActions(p0)
}

func triggerMatchRules(p0 store.Trigger) ([]triggerrule.Rule, error) {
	return triggerhandlers.TriggerMatchRules(p0)
}

func unsupportedTriggerSourceKindError(p0 http.ResponseWriter, p1 string) {
	triggerhandlers.UnsupportedTriggerSourceKindError(p0, p1)
}

func validateTriggerActionCrossFields(p0 http.ResponseWriter, p1 string, p2 *triggerhandlers.TriggerActionSpec) bool {
	return triggerhandlers.ValidateTriggerActionCrossFields(p0, p1, p2)
}

func validateTriggerChatFactsForDisplay(p0 []byte, p1 int, p2 string, p3 bool) json.RawMessage {
	return triggerhandlers.ValidateTriggerChatFactsForDisplay(p0, p1, p2, p3)
}

func validateTriggerDialectName(p0 string) error {
	return triggerhandlers.ValidateTriggerDialectName(p0)
}

func validateTriggerLimits(p0 bool, p1 int, p2 int) error {
	return triggerhandlers.ValidateTriggerLimits(p0, p1, p2)
}

func validateTriggerMatchForm(p0 json.RawMessage) (string, error) {
	return triggerhandlers.ValidateTriggerMatchForm(p0)
}

func validateTriggerName(p0 string) (string, error) {
	return triggerhandlers.ValidateTriggerName(p0)
}

func validateTriggerResourceDescription(p0 string, p1 int) error {
	return triggerhandlers.ValidateTriggerResourceDescription(p0, p1)
}

func validateTriggerResourceName(p0 string, p1 int) (string, error) {
	return triggerhandlers.ValidateTriggerResourceName(p0, p1)
}

func validateTriggerRuleExpr(p0 string, p1 string) error {
	return triggerhandlers.ValidateTriggerRuleExpr(p0, p1)
}

func writeAmbiguousTriggerMatchError(p0 http.ResponseWriter) {
	triggerhandlers.WriteAmbiguousTriggerMatchError(p0)
}

func writeTriggerMatchElementErrors(p0 http.ResponseWriter, p1 []triggerhandlers.TriggerElementFailure) {
	triggerhandlers.WriteTriggerMatchElementErrors(p0, p1)
}
