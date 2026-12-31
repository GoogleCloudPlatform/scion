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

package store

import (
	"os"
	"regexp"
	"testing"
)

// testLockClassID is a per-object class ID used only by tests. It is outside
// the range of production keys and must not be declared in concurrency.go.
const testLockClassID AdvisoryLockKey = 0x5C10F001

// Retired per-object class ID values (see concurrency.go). They stay
// reserved so that no new key reuses them.
const (
	retiredWorkspaceProvisionKey AdvisoryLockKey = 0x5C101001
	retiredAgentHomeStartKey     AdvisoryLockKey = 0x5C101003
)

// StableProjectHash must be deterministic: same input → same output.
func TestStableProjectHash_Deterministic(t *testing.T) {
	id := "550e8400-e29b-41d4-a716-446655440000"
	h1 := StableProjectHash(id)
	h2 := StableProjectHash(id)
	if h1 != h2 {
		t.Errorf("StableProjectHash not deterministic: %d vs %d", h1, h2)
	}
}

// Different project IDs should (almost certainly) produce different hashes.
func TestStableProjectHash_DifferentInputs(t *testing.T) {
	h1 := StableProjectHash("project-aaa")
	h2 := StableProjectHash("project-bbb")
	if h1 == h2 {
		t.Errorf("StableProjectHash collision: %q and %q both hash to %d",
			"project-aaa", "project-bbb", h1)
	}
}

// The hash must cover the full int32 range (including negative values from
// uint32 → int32 wrap). This is fine — pg_try_advisory_lock(int4, int4)
// accepts any int4 value.
func TestStableProjectHash_AcceptsNegativeRange(t *testing.T) {
	// Just verify it doesn't panic and returns a value.
	h := StableProjectHash("test-id")
	_ = h // any int32 is valid
}

// Empty string is a valid input (degenerate but must not panic).
func TestStableProjectHash_EmptyString(t *testing.T) {
	h := StableProjectHash("")
	_ = h // must not panic
}

// Verify the key constants are in the expected ranges and non-overlapping.
func TestAdvisoryLockKeys_NonOverlapping(t *testing.T) {
	singletonKeys := []AdvisoryLockKey{
		LockScheduleEvaluator,
		LockAgentHeartbeatTimeout,
		LockAgentStalledDetection,
		LockSoftDeletePurge,
		LockGitHubAppHealthCheck,
		LockBrokerAffinityReap,
		LockBrokerHeartbeatTimeout,
		LockBrokerMessageSweep,
		LockSchemaMigration,
		LockGitHubResolutionCacheEviction,
		LockDiscordGateway,
		LockTelegramWebhook,
		LockA2ABridgeSweep,
		LockHubSettingsSeed,
		LockExposedPortsSweep,
		LockStorageMigration,
		LockBundledResources,
		LockRecoveryAuthz,
		LockPluginSecretsMigration,
		LockNonceCacheEviction,
		LockChatLinkCodeEviction,
		LockWebchatMigration,
		LockDataMigrations,
		LockReleaseUpdateCheck,
		LockFailedMessageRetention,
		LockBrokerQuotaReconcile,
		LockReincarnationSweep,
		LockConduitRegistryReap,
		LockStartClaimReaper,
		LockMembershipStandingSweep,
		LockMembershipExpiryScan,
		LockMembershipStopRetry,
		LockAgentLaunchDeadline,
		LockBrokerJoinTokenCleanup,
		LockTelegramSchema,
		LockNotificationOrphanGC,
		LockHubInstancePrune,
		LockTestIdentityIssuance,
		LockTestIdentityReaper,
		LockAgentDelegatedCredentialPurge,
		LockChatRetention,
		LockInvitedHubRoleGuard,
		LockPendingSecretExpiry,
		LockSecretRequestExpiry,
		LockScheduledExecRunSweep,
		LockScheduledExecPollClaim,
		LockAgentIdleSuspend,
		LockNFSOrphanScan,
		LockAuditRecordCleanup,
		LockReleaseAutoUpdate,
		LockCommandRunSweep,
		LockDecisionRetention,
		LockUsageRetention,
		LockUsageGroupSeedReconcile,
		LockDeletionHoldRetry,
		LockAnalyticsExport,
		LockCloudLoggingUsageForwarder,
		LockRuleProposalExpiry,
		LockPricingConfig,
		LockTrajectoryManifestRepair,
		LockSCIMTokenIssuance,
		LockChatSearchTrigramIndex,
		LockMaintenanceClaimReaper,
		LockAgentCredentialPurge,
		LockCLIReleaseMirror,
		LockCLIReleaseWrite,
		LockLowVolumeRetention,
		LockTableRetentionSweep,
		LockTrajectoryRetention,
		LockAgentEODShutoff,
		LockJiraHealthCheck,
	}

	seen := make(map[AdvisoryLockKey]bool, len(singletonKeys)+2)
	for _, k := range singletonKeys {
		if seen[k] {
			t.Errorf("duplicate singleton key: 0x%X", int64(k))
		}
		seen[k] = true
	}

	// Per-object class IDs must not collide with singletons or each other.
	classIDs := []AdvisoryLockKey{
		LockQuotaEnforcement,
		LockNeverSuspendQuota,
		LockPendingSecretOwnerWrite,
		LockScheduledEventQuota,
		LockScheduledExecOverlap,
		LockTriggerQuota,
		LockTriggerSubjectOverlap,
		LockTriggerOfflineQueue,
		LockCommandRequestQuota,
		LockUsageGroupEpisode,
		LockJiraASAMutation,
		LockTrajectoryGeneration,
		LockSecretMutation,
		LockUserPresenceUser,
		LockBrokerBudget,
		testLockClassID,
	}
	for _, k := range classIDs {
		if seen[k] {
			t.Errorf("class ID 0x%X collides with a singleton key", int64(k))
		}
		seen[k] = true
	}

	// Verify singletons are in the expected 0x5C10_0xxx range.
	for _, k := range singletonKeys {
		if int64(k)&0xFFFF0000 != 0x5C100000 {
			t.Errorf("singleton key 0x%X not in expected range 0x5C10_0xxx", int64(k))
		}
	}
	// Class IDs should be >= 0x5C10_1000 to separate from singletons.
	for _, k := range classIDs {
		if int64(k) < 0x5C101000 {
			t.Errorf("class ID 0x%X should be >= 0x5C10_1000 to separate from singletons", int64(k))
		}
	}
}

// TestAdvisoryLockKeys_AllUnique reads concurrency.go from disk, extracts
// every AdvisoryLockKey declaration with a regex, and verifies:
//  1. Every source-declared name appears in the test's compiled key list.
//  2. Every key value is unique (no two names share the same numeric value).
//
// This catches both value collisions (which the Go compiler permits — different
// const names with the same value are legal) and drift (a key added to the
// source but not to the test list). The previous version used a hardcoded
// count which never actually caught drift because both literals were updated
// in the same commit.
func TestAdvisoryLockKeys_AllUnique(t *testing.T) {
	type entry struct {
		name string
		key  AdvisoryLockKey
	}

	// Compiled key list — must stay in sync with concurrency.go.
	// The source-driven regex check below catches any drift.
	all := []entry{
		{"LockScheduleEvaluator", LockScheduleEvaluator},
		{"LockAgentHeartbeatTimeout", LockAgentHeartbeatTimeout},
		{"LockAgentStalledDetection", LockAgentStalledDetection},
		{"LockSoftDeletePurge", LockSoftDeletePurge},
		{"LockGitHubAppHealthCheck", LockGitHubAppHealthCheck},
		{"LockBrokerAffinityReap", LockBrokerAffinityReap},
		{"LockBrokerHeartbeatTimeout", LockBrokerHeartbeatTimeout},
		{"LockBrokerMessageSweep", LockBrokerMessageSweep},
		{"LockSchemaMigration", LockSchemaMigration},
		{"LockGitHubResolutionCacheEviction", LockGitHubResolutionCacheEviction},
		{"LockDiscordGateway", LockDiscordGateway},
		{"LockTelegramWebhook", LockTelegramWebhook},
		{"LockA2ABridgeSweep", LockA2ABridgeSweep},
		{"LockHubSettingsSeed", LockHubSettingsSeed},
		{"LockExposedPortsSweep", LockExposedPortsSweep},
		{"LockStorageMigration", LockStorageMigration},
		{"LockBundledResources", LockBundledResources},
		{"LockPluginSecretsMigration", LockPluginSecretsMigration},
		{"LockNonceCacheEviction", LockNonceCacheEviction},
		{"LockChatLinkCodeEviction", LockChatLinkCodeEviction},
		{"LockWebchatMigration", LockWebchatMigration},
		{"LockDataMigrations", LockDataMigrations},
		{"LockRecoveryAuthz", LockRecoveryAuthz},
		{"LockReincarnationSweep", LockReincarnationSweep},
		{"LockConduitRegistryReap", LockConduitRegistryReap},
		{"LockStartClaimReaper", LockStartClaimReaper},
		{"LockMembershipStandingSweep", LockMembershipStandingSweep},
		{"LockMembershipExpiryScan", LockMembershipExpiryScan},
		{"LockMembershipStopRetry", LockMembershipStopRetry},
		// Per-object class IDs (different range, but must not collide
		// with singletons or each other).
		{"LockQuotaEnforcement", LockQuotaEnforcement},
		{"LockNotificationDispatchSweep", LockNotificationDispatchSweep},
		{"LockReleaseUpdateCheck", LockReleaseUpdateCheck},
		{"LockFailedMessageRetention", LockFailedMessageRetention},
		{"LockBrokerQuotaReconcile", LockBrokerQuotaReconcile},
		{"LockAgentLaunchDeadline", LockAgentLaunchDeadline},
		{"LockBrokerJoinTokenCleanup", LockBrokerJoinTokenCleanup},
		{"LockTelegramSchema", LockTelegramSchema},
		{"LockNotificationOrphanGC", LockNotificationOrphanGC},
		{"LockHubInstancePrune", LockHubInstancePrune},
		{"LockTestIdentityIssuance", LockTestIdentityIssuance},
		{"LockTestIdentityReaper", LockTestIdentityReaper},
		{"LockAgentDelegatedCredentialPurge", LockAgentDelegatedCredentialPurge},
		{"LockChatRetention", LockChatRetention},
		{"LockInvitedHubRoleGuard", LockInvitedHubRoleGuard},
		{"LockHubSettingsGuardedBatch", LockHubSettingsGuardedBatch},
		{"LockPendingSecretExpiry", LockPendingSecretExpiry},
		{"LockSecretRequestExpiry", LockSecretRequestExpiry},
		{"LockScheduledExecRunSweep", LockScheduledExecRunSweep},
		{"LockScheduledExecPollClaim", LockScheduledExecPollClaim},
		{"LockAgentIdleSuspend", LockAgentIdleSuspend},
		{"LockNFSOrphanScan", LockNFSOrphanScan},
		{"LockAuditRecordCleanup", LockAuditRecordCleanup},
		{"LockReleaseAutoUpdate", LockReleaseAutoUpdate},
		{"LockCommandRunSweep", LockCommandRunSweep},
		{"LockDecisionRetention", LockDecisionRetention},
		{"LockUsageRetention", LockUsageRetention},
		{"LockUsageGroupSeedReconcile", LockUsageGroupSeedReconcile},
		{"LockDeletionHoldRetry", LockDeletionHoldRetry},
		{"LockAnalyticsExport", LockAnalyticsExport},
		{"LockCloudLoggingUsageForwarder", LockCloudLoggingUsageForwarder},
		{"LockRuleProposalExpiry", LockRuleProposalExpiry},
		{"LockPricingConfig", LockPricingConfig},
		{"LockTrajectoryManifestRepair", LockTrajectoryManifestRepair},
		{"LockSCIMTokenIssuance", LockSCIMTokenIssuance},
		{"LockChatSearchTrigramIndex", LockChatSearchTrigramIndex},
		{"LockMaintenanceClaimReaper", LockMaintenanceClaimReaper},
		{"LockAgentCredentialPurge", LockAgentCredentialPurge},
		{"LockCLIReleaseMirror", LockCLIReleaseMirror},
		{"LockCLIReleaseWrite", LockCLIReleaseWrite},
		{"LockTableRetentionSweep", LockTableRetentionSweep},
		{"LockTrajectoryRetention", LockTrajectoryRetention},
		{"LockAgentEODShutoff", LockAgentEODShutoff},
		{"LockPendingSecretOwnerWrite", LockPendingSecretOwnerWrite},
		{"LockScheduledEventQuota", LockScheduledEventQuota},
		{"LockScheduledExecOverlap", LockScheduledExecOverlap},
		{"LockTriggerQuota", LockTriggerQuota},
		{"LockTriggerSubjectOverlap", LockTriggerSubjectOverlap},
		{"LockTriggerOfflineQueue", LockTriggerOfflineQueue},
		{"LockNeverSuspendQuota", LockNeverSuspendQuota},
		{"LockCommandRequestQuota", LockCommandRequestQuota},
		{"LockUploadQuota", LockUploadQuota},
		{"LockUploadSessionSweep", LockUploadSessionSweep},
		{"LockUsageGroupEpisode", LockUsageGroupEpisode},
		{"LockJiraASAMutation", LockJiraASAMutation},
		{"LockTrajectoryGeneration", LockTrajectoryGeneration},
		{"LockSecretMutation", LockSecretMutation},
		{"LockJiraHealthCheck", LockJiraHealthCheck},
		{"LockLowVolumeRetention", LockLowVolumeRetention},
		{"LockUserPresenceSweep", LockUserPresenceSweep},
		{"LockUserPresenceUser", LockUserPresenceUser},
		{"LockBrokerBudget", LockBrokerBudget},
	}

	// --- Check 1: value uniqueness ---
	seen := make(map[AdvisoryLockKey]string, len(all))
	for _, e := range all {
		if prev, dup := seen[e.key]; dup {
			t.Errorf("duplicate advisory lock key value 0x%X: %s and %s", int64(e.key), prev, e.name)
		}
		seen[e.key] = e.name
	}

	// Retired values stay reserved and must not be reused, and the
	// test-only class ID must not be taken by a production key.
	reserved := []AdvisoryLockKey{retiredWorkspaceProvisionKey, retiredAgentHomeStartKey, testLockClassID}
	for _, k := range reserved {
		if name, used := seen[k]; used {
			t.Errorf("%s uses reserved advisory lock key value 0x%X", name, int64(k))
		}
	}

	// --- Check 2: completeness against source ---
	// Read concurrency.go from disk and extract every line that declares an
	// AdvisoryLockKey constant. The regex matches lines like:
	//     LockFoo AdvisoryLockKey = 0x5C100001
	src, err := os.ReadFile("concurrency.go")
	if err != nil {
		t.Fatalf("reading concurrency.go: %v", err)
	}

	re := regexp.MustCompile(`(\w+)\s+AdvisoryLockKey\s*=\s*0x[0-9A-Fa-f]+`)
	matches := re.FindAllStringSubmatch(string(src), -1)
	if len(matches) == 0 {
		t.Fatal("regex found zero AdvisoryLockKey declarations in concurrency.go")
	}

	// Build a set of names from the compiled test list.
	testNames := make(map[string]bool, len(all))
	for _, e := range all {
		testNames[e.name] = true
	}

	// Every name in the source file must appear in the test list.
	for _, m := range matches {
		name := m[1]
		if !testNames[name] {
			t.Errorf("concurrency.go declares %s but this test does not include it — add it to the 'all' slice", name)
		}
	}

	// Every name in the test list must appear in the source file.
	sourceNames := make(map[string]bool, len(matches))
	for _, m := range matches {
		sourceNames[m[1]] = true
	}
	for _, e := range all {
		if !sourceNames[e.name] {
			t.Errorf("test includes %s but concurrency.go does not declare it — remove it from the 'all' slice", e.name)
		}
	}
}
