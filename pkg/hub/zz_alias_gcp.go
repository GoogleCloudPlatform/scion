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
// github.com/GoogleCloudPlatform/scion/pkg/hub/gcp
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	AgentClaimsView                   = gcp.AgentClaimsView
	DeleteGCPServiceAccountResponse   = gcp.DeleteGCPServiceAccountResponse
	EmbeddedBrokerView                = gcp.EmbeddedBrokerView
	GCPAuditActor                     = gcp.GCPAuditActor
	GCPAuditSink                      = gcp.GCPAuditSink
	GCPConfig                         = gcp.GCPConfig
	GCPMintQuotaInfo                  = gcp.GCPMintQuotaInfo
	GCPQuotaProjectInfo               = gcp.GCPQuotaProjectInfo
	GCPQuotaResponse                  = gcp.GCPQuotaResponse
	GCPServiceAccountAgents           = gcp.GCPServiceAccountAgents
	GCPServiceAccountAssignStatus     = gcp.GCPServiceAccountAssignStatus
	GCPServiceAccountAuditEvent       = gcp.GCPServiceAccountAuditEvent
	GCPServiceAccountAuditEventType   = gcp.GCPServiceAccountAuditEventType
	GCPServiceAccountBinding          = gcp.GCPServiceAccountBinding
	GCPServiceAccountBindingTarget    = gcp.GCPServiceAccountBindingTarget
	GCPServiceAccountDefault          = gcp.GCPServiceAccountDefault
	GCPServiceAccountImpact           = gcp.GCPServiceAccountImpact
	GCPServiceAccountImpactAgent      = gcp.GCPServiceAccountImpactAgent
	GCPServiceAccountImpactDefault    = gcp.GCPServiceAccountImpactDefault
	GCPServiceAccountImpactMapping    = gcp.GCPServiceAccountImpactMapping
	GCPServiceAccountMappingSummary   = gcp.GCPServiceAccountMappingSummary
	GCPServiceAccountNextStep         = gcp.GCPServiceAccountNextStep
	GCPServiceAccountProfileBinding   = gcp.GCPServiceAccountProfileBinding
	GCPServiceAccountProfileMapping   = gcp.GCPServiceAccountProfileMapping
	GCPServiceAccountStatus           = gcp.GCPServiceAccountStatus
	GCPServiceAccountStatusIdentity   = gcp.GCPServiceAccountStatusIdentity
	GCPServiceAccountVerification     = gcp.GCPServiceAccountVerification
	GCPServiceAccountWithCapabilities = gcp.GCPServiceAccountWithCapabilities
	GCPTokenEvent                     = gcp.GCPTokenEvent
	GCPTokenEventLogger               = gcp.GCPTokenEventLogger
	GCPTokenEventType                 = gcp.GCPTokenEventType
	GCPTokenMetrics                   = gcp.GCPTokenMetrics
	GCPTokenMetricsRecorder           = gcp.GCPTokenMetricsRecorder
	GCPTokenMetricsSnapshot           = gcp.GCPTokenMetricsSnapshot
	GCPTokenRateLimiter               = gcp.GCPTokenRateLimiter
	GCSLinkFetchEvent                 = gcp.GCSLinkFetchEvent
	GCSLinkFetchReason                = gcp.GCSLinkFetchReason
	GCSLinkRuntime                    = gcp.GCSLinkRuntime
	ListGCPServiceAccountsResponse    = gcp.ListGCPServiceAccountsResponse
	OTelGCPTokenMetrics               = gcp.OTelGCPTokenMetrics
	SAAssignOutcome                   = gcp.SAAssignOutcome
	SAMappingDecision                 = gcp.SAMappingDecision
	defaultTier                       = gcp.DefaultTier
	gcpAuthz                          = gcp.GcpAuthz
	gcpService                        = gcp.Service
	gcpServiceAccountAuditor          = gcp.GcpServiceAccountAuditor
	gcpServiceDeps                    = gcp.Deps
	gcsSourceFactory                  = gcp.GcsSourceFactory
	hubSAMappingViewCache             = gcp.HubSAMappingViewCache
	identityMappingError              = gcp.IdentityMappingError
	identityNotMappedPrecheck         = gcp.IdentityNotMappedPrecheck
	kubernetesProfileMappings         = gcp.KubernetesProfileMappings
	wiRoleMembersCache                = gcp.WiRoleMembersCache
	workloadIdentityTargetDrops       = gcp.WorkloadIdentityTargetDrops
)

const (
	ErrCodeIdentityAssignDenied                  = gcp.ErrCodeIdentityAssignDenied
	ErrCodeIdentityDefaultInvalid                = gcp.ErrCodeIdentityDefaultInvalid
	ErrCodeIdentityNotVerified                   = gcp.ErrCodeIdentityNotVerified
	ErrCodeIdentityReserved                      = gcp.ErrCodeIdentityReserved
	ErrCodeSAInUse                               = gcp.ErrCodeSAInUse
	GCPSAAuditDelete                             = gcp.GCPSAAuditDelete
	GCPSAAuditRegister                           = gcp.GCPSAAuditRegister
	GCPSAAuditVerify                             = gcp.GCPSAAuditVerify
	GCPSABindingBound                            = gcp.GCPSABindingBound
	GCPSABindingNotBound                         = gcp.GCPSABindingNotBound
	GCPSABindingReasonBrokerTooOld               = gcp.GCPSABindingReasonBrokerTooOld
	GCPSABindingReasonIAMClientUnconfigured      = gcp.GCPSABindingReasonIAMClientUnconfigured
	GCPSABindingReasonIAMReadFailed              = gcp.GCPSABindingReasonIAMReadFailed
	GCPSABindingReasonNoKubernetesTargets        = gcp.GCPSABindingReasonNoKubernetesTargets
	GCPSABindingReasonNoPool                     = gcp.GCPSABindingReasonNoPool
	GCPSABindingReasonNoPoolReported             = gcp.GCPSABindingReasonNoPoolReported
	GCPSABindingReasonNotChecked                 = gcp.GCPSABindingReasonNotChecked
	GCPSABindingReasonNotMinted                  = gcp.GCPSABindingReasonNotMinted
	GCPSABindingReasonPermissionDenied           = gcp.GCPSABindingReasonPermissionDenied
	GCPSABindingTargetStaleBrokerHeartbeat       = gcp.GCPSABindingTargetStaleBrokerHeartbeat
	GCPSABindingTargetStaleBrokerNoLongerReports = gcp.GCPSABindingTargetStaleBrokerNoLongerReports
	GCPSABindingUnknown                          = gcp.GCPSABindingUnknown
	GCPSADefaultHub                              = gcp.GCPSADefaultHub
	GCPSADefaultProfile                          = gcp.GCPSADefaultProfile
	GCPSADefaultProject                          = gcp.GCPSADefaultProject
	GCPSADefaultTierBroker                       = gcp.GCPSADefaultTierBroker
	GCPSADefaultTierHub                          = gcp.GCPSADefaultTierHub
	GCPSADefaultTierProfile                      = gcp.GCPSADefaultTierProfile
	GCPSADefaultTierProject                      = gcp.GCPSADefaultTierProject
	GCPSAMappingCreatable                        = gcp.GCPSAMappingCreatable
	GCPSAMappingMapped                           = gcp.GCPSAMappingMapped
	GCPSAMappingNotMapped                        = gcp.GCPSAMappingNotMapped
	GCPSAMappingNotReported                      = gcp.GCPSAMappingNotReported
	GCPSAMappingUnknown                          = gcp.GCPSAMappingUnknown
	GCPSANextStepNone                            = gcp.GCPSANextStepNone
	GCPSANextStepNotBound                        = gcp.GCPSANextStepNotBound
	GCPSANextStepNotMapped                       = gcp.GCPSANextStepNotMapped
	GCPSANextStepNotVerified                     = gcp.GCPSANextStepNotVerified
	GCPTokenEventAccessToken                     = gcp.GCPTokenEventAccessToken
	GCPTokenEventIdentityToken                   = gcp.GCPTokenEventIdentityToken
	GCPTokenEventMintSA                          = gcp.GCPTokenEventMintSA
	GCPTokenEventWIBinding                       = gcp.GCPTokenEventWIBinding
	GCSLinkReasonBadRequest                      = gcp.GCSLinkReasonBadRequest
	GCSLinkReasonFeatureOff                      = gcp.GCSLinkReasonFeatureOff
	GCSLinkReasonGCSDenied                       = gcp.GCSLinkReasonGCSDenied
	GCSLinkReasonGCSNotFound                     = gcp.GCSLinkReasonGCSNotFound
	GCSLinkReasonMessageNotFound                 = gcp.GCSLinkReasonMessageNotFound
	GCSLinkReasonMessageNotReadable              = gcp.GCSLinkReasonMessageNotReadable
	GCSLinkReasonMintFailed                      = gcp.GCSLinkReasonMintFailed
	GCSLinkReasonNativeIdentity                  = gcp.GCSLinkReasonNativeIdentity
	GCSLinkReasonNoSA                            = gcp.GCSLinkReasonNoSA
	GCSLinkReasonNotUser                         = gcp.GCSLinkReasonNotUser
	GCSLinkReasonOK                              = gcp.GCSLinkReasonOK
	GCSLinkReasonRateLimited                     = gcp.GCSLinkReasonRateLimited
	GCSLinkReasonSALookupFailed                  = gcp.GCSLinkReasonSALookupFailed
	GCSLinkReasonSANotAdmissible                 = gcp.GCSLinkReasonSANotAdmissible
	GCSLinkReasonSAUseNotAuthorized              = gcp.GCSLinkReasonSAUseNotAuthorized
	GCSLinkReasonSenderNotAgent                  = gcp.GCSLinkReasonSenderNotAgent
	GCSLinkReasonTooLarge                        = gcp.GCSLinkReasonTooLarge
	GCSLinkReasonURINotInBody                    = gcp.GCSLinkReasonURINotInBody
	GCSLinkReasonUpstreamError                   = gcp.GCSLinkReasonUpstreamError
	SAMappingReasonAmbiguousMapping              = gcp.SAMappingReasonAmbiguousMapping
	SAMappingReasonNoAccount                     = gcp.SAMappingReasonNoAccount
	SAMappingReasonNoBroker                      = gcp.SAMappingReasonNoBroker
	SAMappingReasonNoProfile                     = gcp.SAMappingReasonNoProfile
	SAMappingReasonProfileNotOnBroker            = gcp.SAMappingReasonProfileNotOnBroker
	SAMappingReasonReportIncomplete              = gcp.SAMappingReasonReportIncomplete
	SAMappingReasonReportMissing                 = gcp.SAMappingReasonReportMissing
	SAMappingReasonReportOldVersion              = gcp.SAMappingReasonReportOldVersion
	SAMappingReasonReportStale                   = gcp.SAMappingReasonReportStale
	SAMappingReasonRuntimeUnrecognized           = gcp.SAMappingReasonRuntimeUnrecognized
	SAMappingStateCreatable                      = gcp.SAMappingStateCreatable
	SAMappingStateMapped                         = gcp.SAMappingStateMapped
	SAMappingStateNotMapped                      = gcp.SAMappingStateNotMapped
	SAMappingStateNotRequired                    = gcp.SAMappingStateNotRequired
	SAMappingStateUnknown                        = gcp.SAMappingStateUnknown
	SurfaceAgentGCPTokenMint                     = gcp.SurfaceAgentGCPTokenMint
	SurfaceGCSLinkFetch                          = gcp.SurfaceGCSLinkFetch
	cloudRunProfileType                          = gcp.CloudRunProfileType
	gcsLinkGlobalConcurrency                     = gcp.GcsLinkGlobalConcurrency
	gcsLinkRateLimitPerMinute                    = gcp.GcsLinkRateLimitPerMinute
	kubernetesIdentityMappingDocsURL             = gcp.KubernetesIdentityMappingDocsURL
	maxWorkloadIdentityTargets                   = gcp.MaxWorkloadIdentityTargets
	profileSAReportConfirmInterval               = gcp.ProfileSAReportConfirmInterval
)

var (
	LogGCPIdentityTokenGeneration = gcp.LogGCPIdentityTokenGeneration
	LogGCPTokenGeneration         = gcp.LogGCPTokenGeneration
	NewGCPTokenMetrics            = gcp.NewGCPTokenMetrics
	NewGCPTokenRateLimiter        = gcp.NewGCPTokenRateLimiter
	NewOTelGCPTokenMetrics        = gcp.NewOTelGCPTokenMetrics
)

func brokerDefaultSAIDsFromAnnotations(p0 map[string]string) map[string]string {
	return gcp.BrokerDefaultSAIDsFromAnnotations(p0)
}

func brokerDefaultTier(p0 string, p1 string) gcp.DefaultTier {
	return gcp.BrokerDefaultTier(p0, p1)
}

func brokerRunsNativeCloudRun(p0 *store.RuntimeBroker) bool {
	return gcp.BrokerRunsNativeCloudRun(p0)
}

func cloudRunIdentityPrecheck(p0 context.Context, p1 store.Store, p2 *slog.Logger, p3 *store.Agent, p4 []string) error {
	return gcp.CloudRunIdentityPrecheck(p0, p1, p2, p3, p4)
}

func cloudRunProfileReportsNativeIdentity(p0 *store.BrokerProfile) bool {
	return gcp.CloudRunProfileReportsNativeIdentity(p0)
}

func effectiveRuntimeProfileName(p0 string, p1 *store.Project) string {
	return gcp.EffectiveRuntimeProfileName(p0, p1)
}

func gcpServiceAccountAuditAttrs(p0 *gcp.GCPServiceAccountAuditEvent) []slog.Attr {
	return gcp.GcpServiceAccountAuditAttrs(p0)
}

func gcpServiceAccountAuditLevel(p0 *gcp.GCPServiceAccountAuditEvent) slog.Level {
	return gcp.GcpServiceAccountAuditLevel(p0)
}

func identityMappingScopeText(p0 string, p1 string, p2 string) string {
	return gcp.IdentityMappingScopeText(p0, p1, p2)
}

func identityVerifyRemedy(p0 string) string {
	return gcp.IdentityVerifyRemedy(p0)
}

func isBrokerGCPIdentityError(p0 string) bool {
	return gcp.IsBrokerGCPIdentityError(p0)
}

func isCloudRunProfileType(p0 string) bool {
	return gcp.IsCloudRunProfileType(p0)
}

func isEmailInSet(p0 map[string]struct{}, p1 string) bool {
	return gcp.IsEmailInSet(p0, p1)
}

func isKubernetesRuntimeType(p0 string) bool {
	return gcp.IsKubernetesRuntimeType(p0)
}

func kubernetesIdentityPrecheck(p0 context.Context, p1 store.Store, p2 *slog.Logger, p3 *store.Agent, p4 func() bool) error {
	return gcp.KubernetesIdentityPrecheck(p0, p1, p2, p3, p4)
}

func newGCPService(p0 gcp.Deps) gcp.Service {
	return gcp.New(p0)
}

func newGCSLinkBaseTransport() *http.Transport {
	return gcp.NewGCSLinkBaseTransport()
}

func normalizeWorkloadIdentityTargets(p0 []store.WorkloadIdentityTarget, p1 bool) ([]store.WorkloadIdentityTarget, gcp.WorkloadIdentityTargetDrops) {
	return gcp.NormalizeWorkloadIdentityTargets(p0, p1)
}

func pinResolvedProfile(p0 *store.AgentAppliedConfig, p1 string) {
	gcp.PinResolvedProfile(p0, p1)
}

func profileDefaultSAIDsFromAnnotations(p0 map[string]string) map[string]string {
	return gcp.ProfileDefaultSAIDsFromAnnotations(p0)
}

func profileDefaultTier(p0 string) gcp.DefaultTier {
	return gcp.ProfileDefaultTier(p0)
}

func projectIDFromServiceAccountEmail(p0 string) string {
	return gcp.ProjectIDFromServiceAccountEmail(p0)
}

func projectSAMappingViewFrom(p0 []gcp.KubernetesProfileMappings) gcp.ProjectSAMappingView {
	return gcp.ProjectSAMappingViewFrom(p0)
}

func resolveAgentRuntimeProfileType(p0 *store.RuntimeBroker, p1 string) (string, string, bool) {
	return gcp.ResolveAgentRuntimeProfileType(p0, p1)
}

func setBrokerDefaultSAIDsAnnotation(p0 map[string]string, p1 map[string]string) {
	gcp.SetBrokerDefaultSAIDsAnnotation(p0, p1)
}

func setProfileDefaultSAIDsAnnotation(p0 map[string]string, p1 map[string]string) {
	gcp.SetProfileDefaultSAIDsAnnotation(p0, p1)
}

func writeGCPSAAmbiguous(p0 http.ResponseWriter, p1 error) bool {
	return gcp.WriteGCPSAAmbiguous(p0, p1)
}
