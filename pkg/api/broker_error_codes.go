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

package api

// Runtime broker error codes the hub or CLI matches on, to relay or show a
// specific broker refusal instead of folding it into a generic dispatch
// failure. They live here so the broker (which writes them) and the hub
// and CLI (which read them) share one definition without importing
// pkg/runtimebroker.
const (
	// BrokerErrCodeSkillResolution marks a create whose required skills
	// could not be resolved.
	BrokerErrCodeSkillResolution = "skill_resolution_failed"

	// BrokerErrCodeWorkspaceStorageUnconfigured marks a create whose
	// workspace was uploaded to bucket storage (workspaceStoragePath set)
	// when neither the request nor the broker names the bucket to download
	// it from (ptone/scion#3422).
	BrokerErrCodeWorkspaceStorageUnconfigured = "workspace_storage_unconfigured"

	// BrokerErrCodeWorkspaceDownloadModeUnsupported marks a create whose
	// workspaceDownloadMode this broker does not know (422). The broker
	// never falls back to another download for it.
	BrokerErrCodeWorkspaceDownloadModeUnsupported = "workspace_download_mode_unsupported"

	// BrokerErrCodeHarnessConfigUnusable marks a dispatch whose
	// harness-config provisioner cannot run (422). It is a configuration
	// error the caller must fix (ptone/scion#3132).
	BrokerErrCodeHarnessConfigUnusable = "harness_config_unusable"
	// BrokerErrCodeProjectPathNotInitialized marks a create, start or
	// restart of a plain project whose explicit project path (a provider's
	// LocalPath) holds no .scion directory or marker (409). The operator must
	// initialize the path as a project (ptone/scion#6647).
	BrokerErrCodeProjectPathNotInitialized = "project_path_not_initialized"
	// BrokerErrCodeGitConfigRefused marks an agent create, start or restart
	// the broker refuses (422) because the repository's git config sets keys
	// agents may not be given. The message names every refused key and how
	// to remove it, never a value or a host path (ptone/scion#6835).
	BrokerErrCodeGitConfigRefused = LaunchCodeGitConfigRefused

	// BrokerErrCodeStorageMigrationRequired marks an agent start the broker
	// refuses (422) because its storage would be placed differently than
	// configured before server.project_storage: its profile or runtime
	// entry sets a removed storage override, or its per-agent shared-dir
	// record pins nfs while the layout is not shared. The message names
	// the keys and the migration (ptone/scion#6371).
	BrokerErrCodeStorageMigrationRequired = "storage_migration_required"

	// BrokerErrCodeProjectStorageUnavailable marks an agent create, start
	// or restart the broker refuses (503) because it does not see the
	// project storage share. The message names configuration fields, never
	// the path, and gives the remedy (ptone/scion#5823).
	BrokerErrCodeProjectStorageUnavailable = "project_storage_unavailable"

	// BrokerErrCodeIdentityNotMapped marks a dispatch in GCP identity mode
	// "assign" on the Kubernetes runtime whose GCP service account has no
	// kubernetes_service_account_mappings entry on the selected profile
	// (400). The error details name the account, profile, runtime entry
	// and broker so the hub can say who must add the mapping
	// (ptone/scion#4024).
	BrokerErrCodeIdentityNotMapped = "identity_not_mapped"

	// BrokerErrCodeIdentityKSAMismatch marks the same kind of dispatch
	// whose explicitly requested Kubernetes ServiceAccount differs from the
	// one mapped to its GCP service account (400). The details also name
	// the requested and mapped Kubernetes ServiceAccounts.
	BrokerErrCodeIdentityKSAMismatch = "identity_ksa_mismatch"

	// BrokerErrCodeIdentityKSAConflict marks a dispatch in GCP identity mode
	// "assign" on the Kubernetes runtime where opt-in broker KSA creation
	// found an existing Kubernetes ServiceAccount at the conventional
	// <gsa-account-id> name whose iam.gke.io/gcp-service-account annotation
	// does not match the target GCP service account (400). The existing KSA
	// is never modified; the details name it and the namespace so the Hub can
	// tell the operator how to resolve the collision (ptone/scion#7966).
	BrokerErrCodeIdentityKSAConflict = "identity_ksa_conflict"

	// BrokerErrCodePriorStartInProgress marks a create refused because an
	// earlier start of the same agent name on the broker was still
	// finishing its failure cleanup when the broker's supersede wait ended
	// (503, with Retry-After). Retrying the same create shortly is expected
	// to succeed (ptone/scion#2632).
	BrokerErrCodePriorStartInProgress = "prior_start_in_progress"

	// BrokerErrCodeStartCancelled marks a create whose start was cancelled
	// on the broker before it took the agent name: a stop or delete of the
	// agent, or a newer start of the same name, reached the broker first
	// (409). Retry only if the create is still wanted (ptone/scion#2632).
	BrokerErrCodeStartCancelled = "start_cancelled"

	// BrokerErrCodeBrokerDraining marks a create, start or restart the
	// broker refused because it is shutting down (503, with Retry-After).
	// The handlers refuse at entry, before any work. An async create can
	// also be refused later, in admission, after its start context (and
	// so possibly its worktree) was prepared but before the launch was
	// accepted, like the other pre-acceptance refusals (start_cancelled,
	// prior_start_in_progress). Either way no agent was started; retrying
	// shortly, against the restarted broker, is expected to succeed
	// (ptone/scion#4668).
	BrokerErrCodeBrokerDraining = "broker_draining"

	// BrokerErrCodeStorageInvalid marks an agent create, start or restart
	// refused because the broker's project storage settings are invalid
	// (422). The broker started without storage; the operator must fix
	// server.project_storage on the broker host and restart it. Stop and
	// delete keep working.
	BrokerErrCodeStorageInvalid = "storage_invalid"

	// BrokerErrCodeLocalWorktreeRefused marks a worktree-per-agent dispatch
	// for a linked checkout that the co-located broker refused because the
	// checkout failed verification (409). Nothing was created. The hub
	// relays it like any other broker failure; the CLI reads
	// BrokerErrDetailReason from its details to show the cause and the fix.
	BrokerErrCodeLocalWorktreeRefused = "local_worktree_refused"

	// BrokerErrCodeUnsupportedCapability marks a create, start or restart
	// refused (412) because the resolved runtime does not support a required
	// capability such as the project's workspace sharing mode (for example
	// worktree-per-agent on Cloud Run). Nothing was provisioned or started;
	// the hub relays the 412 refusal unchanged.
	BrokerErrCodeUnsupportedCapability = "unsupported_capability"

	// BrokerErrCodeRetainedFilesRefused marks a PurgeRetainedQueryParam
	// delete that removed nothing because the files are not, or may not
	// be, the retained files of a soft-deleted agent (409): a runtime entry
	// still holds the agent, a start of it is in flight, its project
	// directory is unknown, its agent-info.json carries no soft-delete mark,
	// or one of its directories is a symlink (ptone/scion#4744). The cause
	// is in BrokerErrDetailReason. A retry gets the same answer while that
	// state lasts.
	BrokerErrCodeRetainedFilesRefused = "retained_files_refused"

	// BrokerErrCodeRetainedPurgeInProgress marks a start, restart or create
	// the broker refused because a removal of the agent's retained files
	// (PurgeRetainedQueryParam) is running there (409, with Retry-After).
	// Nothing was started or written. Retry after the removal ends.
	BrokerErrCodeRetainedPurgeInProgress = "retained_purge_in_progress"

	// BrokerErrCodeMoveTargetNotFresh marks a forced move's provision
	// (moved-agent expectation "fresh-agent-dir") the broker refused before
	// creating anything, because it has files for the agent or cannot
	// confirm that it has none (409). The message names no host path. The
	// hub then rolls the move back without removing anything on that
	// broker: the files there were not created by the move
	// (ptone/scion#5441).
	BrokerErrCodeMoveTargetNotFresh = "move_target_not_fresh"

	// BrokerErrCodeMoveMarkerMismatch marks a forced move's rollback delete
	// (MoveReincarnationIDQueryParam) that removed nothing because an agent
	// directory on the broker exists without that move's marker: the files
	// were not created by the move (409). The message names no host path.
	BrokerErrCodeMoveMarkerMismatch = "move_marker_mismatch"

	// BrokerErrCodeCapturePending marks a CaptureHoldQueryParam delete that
	// kept the agent's files intact because the pre_delete harvest left
	// harvestable trajectory bytes or deliverable usage events after a
	// transient failure (409, Tokenomics P6.2, ptone/scion#9254). The Hub
	// holds the delete and retries with backoff until the harvest succeeds
	// or a privileged force delete overrides it.
	BrokerErrCodeCapturePending = "capture_pending"

	// BrokerErrCodeMoveBundleJobConflict marks a move-bundle export or import
	// POST refused (409) because a job for a different reincarnation ID is
	// currently running for the same agent, or a start/restart refused (409,
	// with Retry-After) while a move-bundle job is running for that agent.
	BrokerErrCodeMoveBundleJobConflict = "move_bundle_job_conflict"

	// BrokerErrCodeMoveBundleAlreadyImported marks a move-bundle import POST
	// refused (409) because the agent directory already carries the imported
	// marker for this reincarnation ID.
	BrokerErrCodeMoveBundleAlreadyImported = "move_bundle_already_imported"

	// BrokerErrCodeMoveBundleUnsupported marks a move-bundle signed-URL
	// request refused (409) because hub object storage cannot issue HTTP(S)
	// signed URLs, or a broker export refused (409) on a non-durable runtime.
	BrokerErrCodeMoveBundleUnsupported = "move_bundle_unsupported"

	// BrokerErrCodeMoveBundleHomeRecordMissing marks a move-bundle export
	// refused (409) because the broker-owned start record
	// (.scion-move-bundle-home.json) is missing or invalid; the agent must be
	// restarted once to record its resolved home and secret exclusions.
	BrokerErrCodeMoveBundleHomeRecordMissing = "move_bundle_home_record_missing"

	// BrokerErrDetailHomeReset is the error detail key every error answer
	// to a create request with resetHome carries, whatever its status
	// (ptone/scion#7757): BrokerHomeResetIntact when the broker did not
	// move the agent's home aside, BrokerHomeResetApplied when it did. The
	// hub treats an answer without it (a proxy page, a timeout) as a reset.
	BrokerErrDetailHomeReset = "homeReset"
	BrokerHomeResetIntact    = "intact"
	BrokerHomeResetApplied   = "applied"

	// BrokerErrCodeReloadUnconfirmed marks a reset-auth that wrote the new
	// credential into the agent container but could not deliver the reload
	// signal to the agent's init process (502), so the running agent did not
	// confirm the reload. The credential file is in place; the hub relays the
	// code to the caller.
	BrokerErrCodeReloadUnconfirmed = "reload_unconfirmed"

	// BrokerErrCodeAgentSlugHeld marks a create, start or restart refused
	// because the agent's slug is held in the project by another agent of a
	// flat Runtime Broker instance: this instance, or another instance of the
	// same host (409). The error details carry "slug", "holderAgentId" (the
	// holding agent's ID) and "runtimeBrokerId" (the instance holding it). A
	// slug still held by an unconfirmed delete, or a reservation that cannot
	// be read, does not use this code.
	BrokerErrCodeAgentSlugHeld = "agent_slug_held"

	// BrokerErrCodeSharedDirStorageUnconfigured marks a Kubernetes create,
	// start, or restart refused (422) because a declared shared directory
	// requires a new PVC and neither shared project storage (NFS) nor
	// shared_dir_storage_class is configured.
	BrokerErrCodeSharedDirStorageUnconfigured = LaunchCodeSharedDirStorageUnconfigured
)

// ReloadUnconfirmedMessage is the caller-facing text for
// BrokerErrCodeReloadUnconfirmed, shared by the broker, the hub and the CLI.
// It must stay true whether or not the agent also reloads the credential on
// its own (for example from a credential file watch, where present).
const ReloadUnconfirmedMessage = "credential issued and written; the running agent did not confirm the reload. " +
	"If it keeps failing to authenticate, restart the agent"

// BrokerErrDetailReason is the details key of a
// BrokerErrCodeLocalWorktreeRefused error (the client-facing message, with
// any remote shown without credentials) and of a
// BrokerErrCodeRetainedFilesRefused or BrokerErrCodeRetainedPurgeInProgress
// error (the cause, naming no host path).
const BrokerErrDetailReason = "reason"

// Values of details.cause on a broker runtime_error answer to a create
// whose runtime start failed with a Kubernetes API status the operator can
// act on (ptone/scion#4555). Each is a fixed code: the broker never puts the
// API server message or any namespace, ServiceAccount or object name in the
// body. The hub relays details.cause only when it is one of these.
const (
	// BrokerRuntimeCauseForbidden: the runtime's credentials may not
	// perform a call the start needs (for example, the namespace
	// ServiceAccount may not get or list pods).
	BrokerRuntimeCauseForbidden = "runtime_forbidden"
	// BrokerRuntimeCauseUnauthorized: the runtime's own credentials were
	// refused (expired or invalid).
	BrokerRuntimeCauseUnauthorized = "runtime_unauthorized"
	// BrokerRuntimeCauseGCPPermissionDenied: a broker-side GCP/GCS API call
	// failed with HTTP 403 Permission Denied (ptone/scion#3935). Fixed code
	// only — never includes bucket, object, project, or service account details.
	BrokerRuntimeCauseGCPPermissionDenied = "gcp_permission_denied"

	// BrokerRuntimeCauseFileOwnershipMismatch: agent or project file deletion
	// failed with EACCES because files inside the agent directory are owned by
	// a different host UID than the runtime broker process (ptone/scion#10032).
	// Matched directly by pkg/hub/agent_delete_engine.go (not in
	// IsBrokerRuntimeCause, which is the launch-report cause allowlist).
	BrokerRuntimeCauseFileOwnershipMismatch = "file_ownership_mismatch"
)

// IsBrokerRuntimeCause reports whether code is one of the
// BrokerRuntimeCause values.
func IsBrokerRuntimeCause(code string) bool {
	switch code {
	case BrokerRuntimeCauseForbidden, BrokerRuntimeCauseUnauthorized, BrokerRuntimeCauseGCPPermissionDenied:
		return true
	}
	return false
}

// Detail keys of a broker identity_not_mapped, identity_ksa_mismatch, or
// identity_ksa_conflict error. The broker writes them and the hub reads them
// to build its own message.
const (
	BrokerErrDetailServiceAccount = "serviceAccount"
	BrokerErrDetailProfile        = "profile"
	BrokerErrDetailRuntimeEntry   = "runtimeEntry"
	BrokerErrDetailBroker         = "broker"
	BrokerErrDetailRequestedKSA   = "requestedKubernetesServiceAccount"
	BrokerErrDetailMappedKSA      = "mappedKubernetesServiceAccount"
	BrokerErrDetailConflictingKSA = "conflictingKubernetesServiceAccount"

	// BrokerErrDetailKSASource says where the Kubernetes ServiceAccount
	// named by BrokerErrDetailMappedKSA came from: BrokerKSASourceMapped
	// (kubernetes_service_account_mappings), BrokerKSASourceDiscovered
	// (the iam.gke.io/gcp-service-account annotation), or
	// BrokerKSASourceCreated (created or reused by opt-in broker KSA
	// creation). Absent means mapped.
	BrokerErrDetailKSASource = "kubernetesServiceAccountSource"

	// BrokerErrDetailDiscovery is the result of looking for a Kubernetes
	// ServiceAccount by annotation when no mapping names the GCP service
	// account, on an identity_not_mapped refusal: one of the
	// BrokerKSADiscovery values. BrokerErrDetailNamespace names the
	// namespace that was searched.
	BrokerErrDetailDiscovery = "kubernetesServiceAccountDiscovery"
	BrokerErrDetailNamespace = "namespace"

	// BrokerErrDetailMissingPermission names the Kubernetes RBAC permission
	// that failed with 403 Forbidden during opt-in KSA creation on an
	// identity_not_mapped refusal (ptone/scion#7966): one of the
	// BrokerKSAPermission values.
	BrokerErrDetailMissingPermission = "missingPermission"
)

// Values of BrokerErrDetailKSASource.
const (
	BrokerKSASourceMapped     = "mapped"
	BrokerKSASourceDiscovered = "discovered"
	BrokerKSASourceCreated    = "created"
)

// Values of BrokerErrDetailMissingPermission.
const (
	BrokerKSAPermissionCreate = "create serviceaccounts"
	BrokerKSAPermissionGet    = "get serviceaccounts"
)

// BrokerSASourceCloudRunAllowlist is the Source of a service account report
// entry for a Cloud Run profile: the account is listed in the selected
// runtime entry's cloudrun.assignable_service_accounts in the broker's
// global settings. Such an entry carries only the GSA.
const BrokerSASourceCloudRunAllowlist = "cloudrun_allowlist"

// Values of BrokerErrDetailDiscovery.
const (
	// BrokerKSADiscoveryNoMatch: no ServiceAccount in the namespace carries
	// the annotation for the GCP service account.
	BrokerKSADiscoveryNoMatch = "no_match"
	// BrokerKSADiscoveryListFailed: the broker could not list the
	// ServiceAccounts in the namespace (for example, forbidden).
	BrokerKSADiscoveryListFailed = "list_failed"
	// BrokerKSADiscoveryUnavailable: the lookup could not run, for example
	// because the selected runtime has no Kubernetes client.
	BrokerKSADiscoveryUnavailable = "unavailable"
	// BrokerKSADiscoveryPending: no discovery result exists yet (the first
	// lookup for the namespace has not finished). Used only as a heartbeat
	// report's incomplete reason (hubclient.ProfileSAMappingsState).
	BrokerKSADiscoveryPending = "pending"
	// BrokerSAReportForceRuntime: the broker runs with ForceRuntime, so
	// dispatch ignores the profile and its report may not apply. Used only
	// as a heartbeat report's incomplete reason.
	BrokerSAReportForceRuntime = "force_runtime"
)

// BrokerSAReportVersion is the version of a broker's per-profile service
// account report (hubclient.ProfileSAMappingsState.ReportVersion). Version
// 2 means the broker reports a profile incomplete whenever dispatch would
// not use the profile's entries (BrokerSAReportForceRuntime). The Hub
// refuses a Kubernetes dispatch from a report only at version 2 or later;
// a report without a version is unknown.
//
// Version 3 adds a report for each Cloud Run profile: its
// cloudrun.assignable_service_accounts as entries with Source
// BrokerSASourceCloudRunAllowlist, whether the profile can run an instance
// as a per-dispatch identity, and whether a block account is configured
// (as a boolean only). With the hub.cloudrun_native_identity experiment
// on, the Hub refuses a Cloud Run dispatch from a profile whose report is
// missing or below version 3.
const BrokerSAReportVersion = 3

// Values of BrokerErrDetailReason on a broker 400 workspace_not_permitted
// refusal. Each is a fixed, path-free category code: the broker never includes
// host paths or permitted-root paths in the response, and the Hub maps only
// these allowlisted codes to client-facing messages with remediation hints.
const (
	// WorkspaceNotPermittedReasonProjectPathUnresolved: the target project's
	// directory could not be resolved on the broker (missing project identity,
	// unreadable path, or invalid project path).
	WorkspaceNotPermittedReasonProjectPathUnresolved = "project_path_unresolved"
	// WorkspaceNotPermittedReasonRootsUnresolved: the broker could not derive
	// any permitted containment root for the target project (e.g. global
	// settings or storage layout could not be resolved).
	WorkspaceNotPermittedReasonRootsUnresolved = "roots_unresolved"
	// WorkspaceNotPermittedReasonOutsidePermittedRoots: the requested absolute
	// workspace path falls outside the target project's permitted containment
	// roots on this broker.
	WorkspaceNotPermittedReasonOutsidePermittedRoots = "outside_permitted_roots"
	// WorkspaceNotPermittedReasonInvalidSource: the requested workspace path
	// failed input or workspace-source validation (e.g. invalid path syntax,
	// disallowed host floor, or control-path overlap).
	WorkspaceNotPermittedReasonInvalidSource = "invalid_source"
)

// NormalizeWorkspaceNotPermittedReason returns reason when it is one of the
// allowlisted WorkspaceNotPermittedReason values, and "" otherwise.
func NormalizeWorkspaceNotPermittedReason(reason string) string {
	switch reason {
	case WorkspaceNotPermittedReasonProjectPathUnresolved,
		WorkspaceNotPermittedReasonRootsUnresolved,
		WorkspaceNotPermittedReasonOutsidePermittedRoots,
		WorkspaceNotPermittedReasonInvalidSource:
		return reason
	default:
		return ""
	}
}

// WorkspaceNotPermittedMessage returns the fixed, path-free client-facing
// message and remediation hint for a workspace_not_permitted reason code.
// Unknown or empty reasons return the generic remediation message.
func WorkspaceNotPermittedMessage(reason string) string {
	switch reason {
	case WorkspaceNotPermittedReasonProjectPathUnresolved:
		return "the target project workspace path could not be resolved on this broker; verify the project is initialized or run scion doctor on the broker host"
	case WorkspaceNotPermittedReasonRootsUnresolved:
		return "the broker could not resolve the permitted workspace roots for this project; check the broker's project storage configuration or run scion doctor on the broker host"
	case WorkspaceNotPermittedReasonOutsidePermittedRoots:
		return "the agent's configured workspace is an absolute path outside this broker's permitted project workspace; remove it or use a project-relative path"
	case WorkspaceNotPermittedReasonInvalidSource:
		return "the agent's configured workspace path is not an allowed workspace source on this broker; remove it or use a project-relative path"
	default:
		return "the agent workspace path is not permitted; remove any absolute workspace path or use a project-relative path"
	}
}
