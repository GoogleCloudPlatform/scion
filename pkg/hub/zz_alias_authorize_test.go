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
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
)

const (
	authorizedListBatchSize                   = authorize.AuthorizedListBatchSize
	remediationDelegationProvenanceAdoption   = authorize.RemediationDelegationProvenanceAdoption
	scheduleAuthoringCredentialRefusedMessage = authorize.ScheduleAuthoringCredentialRefusedMessage
	selfScopeReasonBoundary                   = authorize.SelfScopeReasonBoundary
	selfScopeReasonCeiling                    = authorize.SelfScopeReasonCeiling
	selfScopeReasonNotSelfPermission          = authorize.SelfScopeReasonNotSelfPermission
	selfScopeReasonOutsideProject             = authorize.SelfScopeReasonOutsideProject
	selfScopeReasonProjectAccess              = authorize.SelfScopeReasonProjectAccess
	triggerAuthoringCredentialRefusedMessage  = authorize.TriggerAuthoringCredentialRefusedMessage
)

var (
	agentTargetPermission = authorize.AgentTargetPermission
)

func messageAncestorFaultReason(p0 string) string {
	return authorize.MessageAncestorFaultReason(p0)
}

func pageSelfScopedRows[T any](p0 *authorize.SelfScopeCheck, p1 []T, p2 func(T) string, p3 string, p4 int) ([]T, int, string, error) {
	return authorize.PageSelfScopedRows[T](p0, p1, p2, p3, p4)
}

func scheduleAuthoringCredentialAllowedWith(p0 *http.Request, p1 hubdeps.Callers, p2 hubdeps.IdentityClassifier) bool {
	return authorize.ScheduleAuthoringCredentialAllowedWith(p0, p1, p2)
}
