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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	dryRunActionPreviewer          = triggerhandlers.DryRunActionPreviewer
	dryRunLimitsPreviewer          = triggerhandlers.DryRunLimitsPreviewer
	dryRunRecordedAuthorityChecker = triggerhandlers.DryRunRecordedAuthorityChecker
	dryRunSourceAuthorizer         = triggerhandlers.DryRunSourceAuthorizer
	dryRunSourceEnricher           = triggerhandlers.DryRunSourceEnricher
)

const (
	githubTriggerSettingsAuditMutation         = triggerhandlers.GithubTriggerSettingsAuditMutation
	maxTriggerMatchFormBytes                   = triggerhandlers.MaxTriggerMatchFormBytes
	neutralEventContentType                    = triggerhandlers.NeutralEventContentType
	triggerAutoPauseMaxAttempts                = triggerhandlers.TriggerAutoPauseMaxAttempts
	triggerCategoryAgentSystemOnePrefixChanged = triggerhandlers.TriggerCategoryAgentSystemOnePrefixChanged
	triggerCategorySystemOneAuthority          = triggerhandlers.TriggerCategorySystemOneAuthority
	triggerDialectSystemOne                    = triggerhandlers.TriggerDialectSystemOne
	triggerDispatchPairByIndex                 = triggerhandlers.TriggerDispatchPairByIndex
	triggerMessageOfflineStart                 = triggerhandlers.TriggerMessageOfflineStart
	triggerMsgSystemOneReattributionRequires   = triggerhandlers.TriggerMsgSystemOneReattributionRequires
	triggerMutationTypeDelete                  = triggerhandlers.TriggerMutationTypeDelete
	triggerMutationTypePause                   = triggerhandlers.TriggerMutationTypePause
	triggerReasonAgentNotAllowed               = triggerhandlers.TriggerReasonAgentNotAllowed
	triggerReuseMessagePermission              = triggerhandlers.TriggerReuseMessagePermission
	triggerReuseWakePermission                 = triggerhandlers.TriggerReuseWakePermission
)

func buildTriggerEventDetailResponse(p0 store.TriggerEvent) triggerhandlers.TriggerEventDetailResponse {
	return triggerhandlers.BuildTriggerEventDetailResponse(p0)
}

func buildTriggerEventSummaryResponse(p0 store.TriggerEvent) triggerhandlers.TriggerEventSummaryResponse {
	return triggerhandlers.BuildTriggerEventSummaryResponse(p0)
}

func buildTriggerFireResponse(p0 store.TriggerFire) triggerhandlers.TriggerFireResponse {
	return triggerhandlers.BuildTriggerFireResponse(p0)
}

func githubTriggerResource(p0 *store.Project) authzkernel.Resource {
	return triggerhandlers.GithubTriggerResource(p0)
}

func triggerSourceLimitMessage(p0 triggerhandlers.Deps, p1 string) string {
	return triggerhandlers.TriggerSourceLimitMessage(p0, p1)
}

func validateUnmatchedCommandText(p0 string) error {
	return triggerhandlers.ValidateUnmatchedCommandText(p0)
}

func writeCorruptTriggerMatchRulesError(p0 http.ResponseWriter) {
	triggerhandlers.WriteCorruptTriggerMatchRulesError(p0)
}

func writeTriggerRuleError(p0 http.ResponseWriter, p1 string, p2 error) {
	triggerhandlers.WriteTriggerRuleError(p0, p1, p2)
}
