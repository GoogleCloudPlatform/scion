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
	"net/http"
	"time"

	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	createGCPServiceAccountResponse = gcp.CreateGCPServiceAccountResponse
	defaultSAUnusableError          = gcp.DefaultSAUnusableError
	errGCPSAAmbiguous               = gcp.ErrGCPSAAmbiguous
	gcpSACandidate                  = gcp.GcpSACandidate
	gcpServiceAccountWithWarnings   = gcp.GcpServiceAccountWithWarnings
	gcsClientSource                 = gcp.GcsClientSource
	gcsObjectSource                 = gcp.GcsObjectSource
	projectSAMappingView            = gcp.ProjectSAMappingView
	workloadIdentityMintTarget      = gcp.WorkloadIdentityMintTarget
	workloadIdentityMissing         = gcp.WorkloadIdentityMissing
)

const (
	cloudRunRefusalBrokerUpgrade              = gcp.CloudRunRefusalBrokerUpgrade
	cloudRunRefusalNoBlockAccount             = gcp.CloudRunRefusalNoBlockAccount
	cloudRunRefusalNotAttachable              = gcp.CloudRunRefusalNotAttachable
	cloudRunRefusalPassthrough                = gcp.CloudRunRefusalPassthrough
	cloudRunRefusalProfileUnknown             = gcp.CloudRunRefusalProfileUnknown
	cloudRunRefusalReportStale                = gcp.CloudRunRefusalReportStale
	cloudRunRefusalUnsupported                = gcp.CloudRunRefusalUnsupported
	cloudRunSAReportMinVersion                = gcp.CloudRunSAReportMinVersion
	gcpAnnotationDefaultIdentityMode          = gcp.GcpAnnotationDefaultIdentityMode
	gcpAnnotationDefaultIdentitySAID          = gcp.GcpAnnotationDefaultIdentitySAID
	gcpAnnotationDefaultIdentitySAIDByBroker  = gcp.GcpAnnotationDefaultIdentitySAIDByBroker
	gcpAnnotationDefaultIdentitySAIDByProfile = gcp.GcpAnnotationDefaultIdentitySAIDByProfile
	gcpSAAuditOutcomeRefusedInUse             = gcp.GcpSAAuditOutcomeRefusedInUse
	gcpSAAuditOutcomeVerified                 = gcp.GcpSAAuditOutcomeVerified
	gcpSAAuditOutcomeVerifyFailed             = gcp.GcpSAAuditOutcomeVerifyFailed
	gcpSABrokerHostIdentityFlagError          = gcp.GcpSABrokerHostIdentityFlagError
	gcpSAHubIdentityFlagError                 = gcp.GcpSAHubIdentityFlagError
	gcpSAWIBindingCacheTTL                    = gcp.GcpSAWIBindingCacheTTL
	gcsErrCodeTooLarge                        = gcp.GcsErrCodeTooLarge
	gcsLinkMaxBytes                           = gcp.GcsLinkMaxBytes
	gcsLinkReadOnlyScope                      = gcp.GcsLinkReadOnlyScope
	gcsLinkRequestDeadline                    = gcp.GcsLinkRequestDeadline
	gcsObjectNotFoundBody                     = gcp.GcsObjectNotFoundBody
	hubSAMappingCacheTTL                      = gcp.HubSAMappingCacheTTL
	identityCheckedByHubReport                = gcp.IdentityCheckedByHubReport
	kubernetesSAReportMinVersion              = gcp.KubernetesSAReportMinVersion
	maxLoggedAudienceLen                      = gcp.MaxLoggedAudienceLen
	maxWorkloadIdentityDetailLen              = gcp.MaxWorkloadIdentityDetailLen
	msgGCPMintNotAuthorized                   = gcp.MsgGCPMintNotAuthorized
	profileSAReportFreshFor                   = gcp.ProfileSAReportFreshFor
	roleWorkloadIdentityUser                  = gcp.RoleWorkloadIdentityUser
	wiMissingNotConfigured                    = gcp.WiMissingNotConfigured
	wiMissingTooOld                           = gcp.WiMissingTooOld
)

func assignStatusBrokerFor(p0 *store.RuntimeBroker) gcp.AssignStatusBroker {
	return gcp.AssignStatusBrokerFor(p0)
}

func assignStatusForWithCreate(p0 gcp.AssignStatusBroker, p1 string, p2 string, p3 bool, p4 time.Time) *gcp.GCPServiceAccountAssignStatus {
	return gcp.AssignStatusForWithCreate(p0, p1, p2, p3, p4)
}

func bodyReferencesGCSURI(p0 string, p1 string, p2 string) bool {
	return gcp.BodyReferencesGCSURI(p0, p1, p2)
}

func classifyGCSError(p0 error) gcp.GCSLinkFetchReason {
	return gcp.ClassifyGCSError(p0)
}

func clearProjectDefaultsReferencing(p0 *store.Project, p1 string) {
	gcp.ClearProjectDefaultsReferencing(p0, p1)
}

func cloudRunIdentityRefusal(p0 *store.RuntimeBroker, p1 string, p2 string, p3 *store.GCPIdentityConfig, p4 time.Time) *gcp.IdentityNotMappedPrecheck {
	return gcp.CloudRunIdentityRefusal(p0, p1, p2, p3, p4)
}

func gcpIdentityStartRefusalText(p0 string, p1 error) (int, string, string) {
	return gcp.GcpIdentityStartRefusalText(p0, p1)
}

func gcpSAMappedCountFor(p0 string, p1 bool, p2 []gcp.KubernetesProfileMappings, p3 time.Time) (int, int, int) {
	return gcp.GcpSAMappedCountFor(p0, p1, p2, p3)
}

func gcpSANextStepForBinding(p0 bool, p1 []gcp.GCPServiceAccountProfileMapping, p2 []gcp.GCPServiceAccountDefault, p3 gcp.GCPServiceAccountBinding) gcp.GCPServiceAccountNextStep {
	return gcp.GcpSANextStepForBinding(p0, p1, p2, p3)
}

func gcpSAProfileMappingsFor(p0 string, p1 bool, p2 []gcp.KubernetesProfileMappings, p3 time.Time) []gcp.GCPServiceAccountProfileMapping {
	return gcp.GcpSAProfileMappingsFor(p0, p1, p2, p3)
}

func gcpServiceAccountEmailsEqual(p0 string, p1 string) bool {
	return gcp.GcpServiceAccountEmailsEqual(p0, p1)
}

func gcsContentDisposition(p0 string) string {
	return gcp.GcsContentDisposition(p0)
}

func gcsLinkEffectiveRequestDeadline(p0 gcp.GCSLinkRuntime) time.Duration {
	return gcp.GcsLinkEffectiveRequestDeadline(p0)
}

func gcsObjectBasename(p0 string) string {
	return gcp.GcsObjectBasename(p0)
}

func isKubernetesBrokerProfile(p0 store.BrokerProfile) bool {
	return gcp.IsKubernetesBrokerProfile(p0)
}

func isValidGCPServiceAccountEmail(p0 string) bool {
	return gcp.IsValidGCPServiceAccountEmail(p0)
}

func kubernetesIdentityNotMappedWithCreate(p0 *store.RuntimeBroker, p1 string, p2 *store.GCPIdentityConfig, p3 bool, p4 time.Time) *gcp.IdentityNotMappedPrecheck {
	return gcp.KubernetesIdentityNotMappedWithCreate(p0, p1, p2, p3, p4)
}

func mappingViewFrom(p0 string, p1 []gcp.KubernetesProfileMappings) gcp.ProjectSAMappingView {
	return gcp.MappingViewFrom(p0, p1)
}

func mintCreateErrorMessage(p0 error, p1 string) string {
	return gcp.MintCreateErrorMessage(p0, p1)
}

func newGCSClientSource(p0 *storage.Client) *gcp.GcsClientSource {
	return gcp.NewGCSClientSource(p0)
}

func newWorkloadIdentityMintPlan(p0 []gcp.WorkloadIdentityMintTarget, p1 []gcp.WorkloadIdentityMissing) gcp.WorkloadIdentityMintPlan {
	return gcp.NewWorkloadIdentityMintPlan(p0, p1)
}

func newWorkloadIdentityMintTarget(p0 string, p1 string, p2 []string) gcp.WorkloadIdentityMintTarget {
	return gcp.NewWorkloadIdentityMintTarget(p0, p1, p2)
}

func newWorkloadIdentityMissing(p0 []string, p1 gcp.WorkloadIdentityMissingReason) gcp.WorkloadIdentityMissing {
	return gcp.NewWorkloadIdentityMissing(p0, p1)
}

func newWorkloadIdentityTargetDrops(p0 int, p1 int, p2 int) gcp.WorkloadIdentityTargetDrops {
	return gcp.NewWorkloadIdentityTargetDrops(p0, p1, p2)
}

func parseGCSObjectQuery(p0 *http.Request) (string, string, string, bool) {
	return gcp.ParseGCSObjectQuery(p0)
}

func profileSAMappingDecisionOnWithCreate(p0 string, p1 *store.BrokerProfile, p2 string, p3 bool, p4 bool, p5 string, p6 time.Time) gcp.SAMappingDecision {
	return gcp.ProfileSAMappingDecisionOnWithCreate(p0, p1, p2, p3, p4, p5, p6)
}

func profileSAMappingDecisionWithCreate(p0 *store.RuntimeBroker, p1 string, p2 string, p3 bool, p4 time.Time) gcp.SAMappingDecision {
	return gcp.ProfileSAMappingDecisionWithCreate(p0, p1, p2, p3, p4)
}

func shellSingleQuote(p0 string) string {
	return gcp.ShellSingleQuote(p0)
}

func validateGCSObjectParams(p0 string, p1 string, p2 string) bool {
	return gcp.ValidateGCSObjectParams(p0, p1, p2)
}

func workloadIdentityManualStep(p0 string, p1 string) string {
	return gcp.WorkloadIdentityManualStep(p0, p1)
}

func workloadIdentityMintPlanFor(p0 []*store.RuntimeBroker) gcp.WorkloadIdentityMintPlan {
	return gcp.WorkloadIdentityMintPlanFor(p0)
}
