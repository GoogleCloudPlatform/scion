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

package voice

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ProactiveStore is the narrow persistence interface for Voice Mode proactive
// updates (ptone/scion#12549). Implemented by entadapter.VoiceProactiveStore
// and exposed via (*entadapter.CompositeStore).VoiceProactive() so it does not
// bloat pkg/store/store.go.
type ProactiveStore interface {
	// Per-owner serialization lock (must be acquired first inside write
	// transactions that check preferences/duplicates or allocate cursor_seq).
	LockOwner(ctx context.Context, ownerUserID string) error

	// Account-level preferences.
	GetPreferences(ctx context.Context, ownerUserID string) (*store.VoiceProactivePreferences, error)
	SavePreferences(ctx context.Context, prefs *store.VoiceProactivePreferences, expectedRevision int64) (*store.VoiceProactivePreferences, error)
	MuteAgentSource(ctx context.Context, ownerUserID, agentID string) (*store.VoiceProactivePreferences, error)

	// Per-browser-profile device permissions.
	GetDevicePermission(ctx context.Context, ownerUserID, installationID string) (*store.VoiceDevicePermission, error)
	SaveDevicePermission(ctx context.Context, perm *store.VoiceDevicePermission, expectedRevision int64) (*store.VoiceDevicePermission, error)
	TouchDeviceLastSeen(ctx context.Context, ownerUserID, installationID string, now time.Time) error

	// Proactive updates.
	FindDuplicateUpdate(ctx context.Context, ownerUserID, projectID, senderAgentID, category, idempotencyKey, topic string, prevRev *int64, topicState, summary string) (*store.VoiceProactiveUpdate, error)
	GetLatestTopicUpdate(ctx context.Context, ownerUserID, projectID, senderAgentID, topic string) (*store.VoiceProactiveUpdate, error)
	SupersedeTopicUpdates(ctx context.Context, ownerUserID, projectID, senderAgentID, topic, newStatus string, now time.Time) error
	CreateUpdate(ctx context.Context, u *store.VoiceProactiveUpdate) (*store.VoiceProactiveUpdate, error)
	GetUpdate(ctx context.Context, ownerUserID, updateID string) (*store.VoiceProactiveUpdate, error)
	ListUpdates(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error)
	UpdateItemCAS(ctx context.Context, u *store.VoiceProactiveUpdate, expectedRevision int64) (*store.VoiceProactiveUpdate, error)
	CancelPendingSpeechForUser(ctx context.Context, ownerUserID string, now time.Time) error

	// Stage 2 speech scheduling, atomic lease + rate-budget claim, attempt
	// settlement, catch-up window, and retention sweepers.
	ListPendingUpdatesForSpeech(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error)
	ListUpdatesForDigest(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error)
	CountActionableUpdates(ctx context.Context, ownerUserID string) (int, error)
	CheckRateBudget(ctx context.Context, ownerUserID string) (bool, error)
	ClaimForSpeech(ctx context.Context, in store.VoiceProactiveSpeechClaimInput) (*store.VoiceProactiveSpeechClaimResult, error)
	ClaimForManualSpeech(ctx context.Context, in store.VoiceProactiveSpeechClaimInput) (*store.VoiceProactiveSpeechClaimResult, error)
	ClaimDigestOffer(ctx context.Context, in store.VoiceProactiveDigestClaimInput) (*store.VoiceProactiveDigestClaimResult, error)
	CompleteSpeechAttempt(ctx context.Context, ownerUserID, updateID, attemptID string, leaseGen int64, now time.Time) (*store.VoiceProactiveUpdate, error)
	InterruptSpeechAttempt(ctx context.Context, ownerUserID, updateID, attemptID string, leaseGen int64, now time.Time) (*store.VoiceProactiveUpdate, error)
	SettleDigestAttempt(ctx context.Context, ownerUserID, attemptID string, completed bool, now time.Time) error
	AbandonStaleSpeechAttempt(ctx context.Context, ownerUserID string, beforeLeaseGen int64, now time.Time) (int, error)
	MarkUpdateCardOnly(ctx context.Context, ownerUserID, updateID string, now time.Time) (*store.VoiceProactiveUpdate, error)
	MoveExpiredPendingToCatchUp(ctx context.Context, ownerUserID string, cutoff time.Time, now time.Time) (int, error)
	PruneRateEvents(ctx context.Context, now time.Time) (int, error)
	SweepExpiredUpdates(ctx context.Context, ownerUserID string, now time.Time) (int, error)

	// Cleanup.
	DeleteUserProactiveData(ctx context.Context, ownerUserID string) error
}
