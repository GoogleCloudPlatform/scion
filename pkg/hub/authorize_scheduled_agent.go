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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
)

// scheduleAuthoringCredentialRefusedMessage is the message of the refusal
// written by authorizeScheduleAuthoringCredential.
const scheduleAuthoringCredentialRefusedMessage = "this credential kind cannot create, update or resume scheduled events or schedules"

// triggerAuthoringCredentialRefusedMessage is the message of the refusal
// written by authorizeDeferredAuthoringCredential on trigger and webhook
// endpoint authoring routes.
const triggerAuthoringCredentialRefusedMessage = "this credential kind cannot create, update or resume triggers or webhook endpoints"

// allowedMutationCredential reports whether kind is in the closed set of
// credential kinds permitted for user mutation endpoints.
func allowedMutationCredential(kind principal.CredentialKind) bool {
	switch kind {
	case principal.CredentialKindInteractive, principal.CredentialKindDev:
		return true
	default:
		return false
	}
}

// deferredAuthoringCredentialAllowed reports whether the request's
// credential may author deferred work: create a scheduled event, recurring
// schedule, or trigger, or update or resume a schedule or trigger. The rule is
// an allowlist of (identity type, credential kind) pairs:
//   - an agent identity with an agent JWT;
//   - a user or dev identity with an interactive session or a dev
//     credential (sessionCredentialAllowed), or with a broker credential
//     acting on the user's behalf;
//   - a scoped user identity with a user access token;
//   - a federated user identity with a federation credential.
//
// Any other credential kind, including an empty or unknown one, is refused.
// A context with no credential record falls back to the identity's own
// credential classification, as AuthzRequestFromContext does.
//
// An admitted user access token is then held to its ceiling and boundary by
// the resource permission check (authorizeScheduledEventAccess /
// authorizeTriggerAccess) and by the action type's target checks, and the
// revision records the token's ceiling and boundary (revisionAuthorityCeiling).
func deferredAuthoringCredentialAllowedWith(r *http.Request, callers hubdeps.Callers, cls hubdeps.IdentityClassifier) bool {
	if callers == nil {
		return false
	}
	ctx := r.Context()
	identity := callers.Identity(ctx)
	if isNilIdentity(identity) {
		return false
	}
	credential := GetCredentialContextFromContext(ctx)
	if credential.Kind == "" {
		credential = ClassifyCredential(identity, cls)
	}
	if IsScopedUserIdentity(identity) {
		return credential.Kind == CredentialKindUAT
	}
	switch identity.Type() {
	case "agent":
		return credential.Kind == CredentialKindAgentJWT
	case "user", "dev":
		if _, ok := identity.(UserIdentity); !ok {
			return false
		}
		return allowedMutationCredential(credential.Kind) || credential.Kind == CredentialKindBroker
	case "federated_user":
		if _, ok := identity.(UserIdentity); !ok {
			return false
		}
		return credential.Kind == CredentialKindFederation
	default:
		return false
	}
}

func scheduleAuthoringCredentialAllowedWith(r *http.Request, callers hubdeps.Callers, cls hubdeps.IdentityClassifier) bool {
	return deferredAuthoringCredentialAllowedWith(r, callers, cls)
}

// authorizeDeferredAuthoringCredentialWith is the credential gate of deferred
// work authoring (deferredAuthoringCredentialAllowedWith). It runs before any
// target lookup or body read. On a refusal it writes 401 for a request with
// no identity, otherwise 403, and returns false.
func authorizeDeferredAuthoringCredentialWith(w http.ResponseWriter, r *http.Request, callers hubdeps.Callers, cls hubdeps.IdentityClassifier) bool {
	if callers == nil || callers.Identity(r.Context()) == nil {
		Unauthorized(w)
		return false
	}
	if !deferredAuthoringCredentialAllowedWith(r, callers, cls) {
		writeForbidden(w, triggerAuthoringCredentialRefusedMessage)
		return false
	}
	return true
}

// authorizeScheduleAuthoringCredentialWith enforces the authoring credential
// allowlist for scheduled event and schedule routes.
func authorizeScheduleAuthoringCredentialWith(w http.ResponseWriter, r *http.Request, callers hubdeps.Callers, cls hubdeps.IdentityClassifier) bool {
	if callers == nil || callers.Identity(r.Context()) == nil {
		Unauthorized(w)
		return false
	}
	if !scheduleAuthoringCredentialAllowedWith(r, callers, cls) {
		writeForbidden(w, scheduleAuthoringCredentialRefusedMessage)
		return false
	}
	return true
}

// authorizeScheduledDispatchAgentAuthoring is the authoring precondition of
// a dispatch_agent scheduled event or schedule (create, any update, resume or
// re-target that changes what a future dispatch does or who it runs as): the
// request must carry an identity whose credential may author scheduled work
// (authorizeScheduleAuthoringCredential).
//
// An admitted revision records its author's frozen effect ceiling with its
// attribution (revisionAuthorityCeiling), and each fire bounds the scheduled
// child's delegation edge by that ceiling (resolveRecordedAuthority,
// scheduledEffectCeiling). The caller's own authorization is checked
// separately: create, update and resume also require authorizeAgentCreate.
func (s *authorizeService) authorizeScheduledDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request) bool {
	return authorizeScheduleAuthoringCredentialWith(w, r, s.callers(), s.classifier())
}
