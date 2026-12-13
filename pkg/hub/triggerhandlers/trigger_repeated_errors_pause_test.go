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

//go:build !no_sqlite

package triggerhandlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestPauseTriggerForRepeatedErrors(t *testing.T) {
	var (
		hook     *hubstorefakes.HookStore
		rawStore store.Store
	)
	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		hook = h
		rawStore = h.Store
	}))
	require.NotNil(t, hook)
	require.NotNil(t, rawStore)
	ctx := context.Background()
	ts := rawStore.(store.TriggerStore)

	now := time.Now().UTC().Truncate(time.Microsecond)
	mkTrigger := func(name, status, reason string, count int, lastErr string) *store.Trigger {
		t.Helper()
		var since *time.Time
		if count > 0 {
			since = &now
		}
		tr := &store.Trigger{
			ID:                    api.NewUUID(),
			ProjectID:             f.projectID,
			Name:                  name,
			SourceKind:            store.TriggerSourceKindWebhook,
			SourceID:              api.NewUUID(),
			MatchTypes:            []string{"webhook.received"},
			ActionType:            store.TriggerActionMessage,
			ActionPayload:         `{"agentId":"x","message":"secret-payload"}`,
			Status:                status,
			StatusReason:          reason,
			LastFireStatus:        store.TriggerFireStatusFailed,
			LastFireError:         lastErr,
			ConsecutiveErrorCount: count,
			ConsecutiveErrorSince: since,
		}
		require.NoError(t, ts.CreateTrigger(ctx, tr))
		return tr
	}

	svc := f.svc

	// 1. Below threshold -> no pause, no audit.
	below := mkTrigger("below-threshold", store.TriggerStatusActive, "", TriggerAutoPauseThreshold-1, "err")
	pausedTr, ok := svc.PauseTriggerForRepeatedErrors(ctx, below.ID, TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
	assert.Nil(t, pausedTr)
	got, err := ts.GetTrigger(ctx, below.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)

	// 2. At threshold -> pauses with repeated_errors, preserves consecutive count,
	// writes exactly one content-free trigger_auto_paused audit in the same tx, and logs IDs/counts only.
	const triggerNameCanary = "CANARY_TRIGGER_NAME_77889_SECRET"
	atThresh := mkTrigger(triggerNameCanary, store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "SECRET_ERROR_TEXT_NEVER_LOG")
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	pausedTr, ok = svc.PauseTriggerForRepeatedErrors(ctx, atThresh.ID, TriggerAutoPauseThreshold, log)
	assert.True(t, ok)
	require.NotNil(t, pausedTr)
	assert.Equal(t, atThresh.ID, pausedTr.ID)
	assert.Equal(t, store.TriggerStatusPaused, pausedTr.Status)
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, pausedTr.StatusReason)
	got, err = ts.GetTrigger(ctx, atThresh.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, got.Status)
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, got.StatusReason)
	assert.Equal(t, TriggerAutoPauseThreshold, got.ConsecutiveErrorCount, "pause must preserve diagnostic count")
	assert.Contains(t, logBuf.String(), "trigger auto-paused")
	assert.Contains(t, logBuf.String(), atThresh.ID)
	assert.NotContains(t, logBuf.String(), "SECRET_ERROR_TEXT_NEVER_LOG")
	assert.NotContains(t, logBuf.String(), "secret-payload")
	assert.NotContains(t, logBuf.String(), triggerNameCanary)

	audits, _, err := rawStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     atThresh.ID,
		MutationType: TriggerMutationTypeAutoPause,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1, "expected exactly one trigger_auto_paused audit")
	assert.Equal(t, TriggerMutationTypeAutoPause, audits[0].MutationType)
	assert.Equal(t, "system", audits[0].ActorPrincipalKind)
	assert.Equal(t, "hub", audits[0].ActorPrincipalID)
	assertAuditExcludesCanaries(t, audits[0], "SECRET_ERROR_TEXT_NEVER_LOG", "secret-payload", triggerNameCanary)
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &summary))
	assert.Equal(t, atThresh.ID, summary["trigger_id"])
	_, hasTriggerName := summary["trigger_name"]
	assert.False(t, hasTriggerName, "trigger_auto_paused audit AfterSummary must not include trigger_name")
	assert.Equal(t, f.projectID, summary["project_id"])
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, summary["status_reason"])
	assert.Equal(t, float64(TriggerAutoPauseThreshold), summary["consecutive_errors"])
	assert.Equal(t, store.TriggerFireStatusFailed, summary["last_fire_status"])
	assert.Equal(t, float64(TriggerAutoPauseThreshold), summary["threshold"])
	assert.Equal(t, float64(int(TriggerAutoPauseWindow/time.Second)), summary["window_seconds"])

	// 3. Already paused -> no-op, reason untouched, no audit.
	alreadyPaused := mkTrigger("already-paused", store.TriggerStatusPaused, store.TriggerStatusReasonSourceDeleted, TriggerAutoPauseThreshold+2, "err")
	pausedTr, ok = svc.PauseTriggerForRepeatedErrors(ctx, alreadyPaused.ID, TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
	assert.Nil(t, pausedTr)
	got, err = ts.GetTrigger(ctx, alreadyPaused.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusReasonSourceDeleted, got.StatusReason)

	// 4. Concurrent edit racing the pause bumps revision and resets count -> CAS fails, pause dropped, 0 audits.
	raced := mkTrigger("raced-edit", store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "err")
	injected := false
	hook.OnWithTx = func(c context.Context, fn func(store.Store) error) error {
		if !injected {
			injected = true
			// Simulate concurrent author edit clearing consecutive errors and bumping revision
			// right before the pause transaction starts.
			editCopy := *raced
			editCopy.Description = "concurrent fix"
			require.NoError(t, ts.UpdateTrigger(c, &editCopy, store.TriggerFieldMask{Description: true}, raced.Revision, nil))
		}
		return rawStore.WithTx(c, fn)
	}
	defer func() { hook.OnWithTx = nil }()

	pausedTr, ok = svc.PauseTriggerForRepeatedErrors(ctx, raced.ID, TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
	assert.Nil(t, pausedTr)
	assert.True(t, injected)
	got, err = ts.GetTrigger(ctx, raced.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "concurrent edit must drop auto-pause")
	assert.Equal(t, "concurrent fix", got.Description)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)
	racedAudits, _, err := rawStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     raced.ID,
		MutationType: TriggerMutationTypeAutoPause,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.Empty(t, racedAudits, "dropped pause must not write an audit")
	hook.OnWithTx = nil

	// 5. Audit write failure inside WithTx rolls back the pause atomically.
	auditFail := mkTrigger("audit-fail", store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "err")
	hook.OnWithTx = func(c context.Context, fn func(store.Store) error) error {
		return rawStore.WithTx(c, func(tx store.Store) error {
			txHook := &hubstorefakes.HookStore{Store: tx}
			txHook.OnCreateMutationAudit = func(_ context.Context, _ *store.MutationAuditRecord) error {
				return errors.New("audit insert failed")
			}
			return fn(txHook)
		})
	}
	pausedTr, ok = svc.PauseTriggerForRepeatedErrors(ctx, auditFail.ID, TriggerAutoPauseThreshold, nil)
	hook.OnWithTx = nil
	assert.False(t, ok, "failed audit must roll back pause")
	assert.Nil(t, pausedTr)
	got, err = ts.GetTrigger(ctx, auditFail.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "trigger must remain active when audit fails")
	failAudits, _, err := rawStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     auditFail.ID,
		MutationType: TriggerMutationTypeAutoPause,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.Empty(t, failAudits)

	// 6. CAS conflict retry logs and audits the post-CAS refreshed read (REV-N3).
	retried := mkTrigger("retried-cas", store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "err")
	retryInjected := false
	hook.OnWithTx = func(c context.Context, fn func(store.Store) error) error {
		if !retryInjected {
			retryInjected = true
			// Simulate a concurrent revision conflict where a subsequent read shows count=7
			// (still active and >= threshold) by returning ErrRevisionConflict once after
			// flushing another error to advance ConsecutiveErrorCount.
			ev := &store.TriggerEvent{
				ID:         api.NewUUID(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   retried.SourceID,
				Type:       "webhook.received",
				Subject:    "s",
				DedupKey:   api.NewUUID(),
				Status:     store.TriggerEventStatusProcessed,
				OccurredAt: now.Add(time.Second),
				ReceivedAt: now.Add(time.Second),
			}
			require.NoError(t, rawStore.CreateTriggerEvent(c, ev))
			require.NoError(t, ts.FlushTriggerEventCounters(c, retried.ID, ev.ID, now.Add(time.Second), store.TriggerFireStatusRefused, "concurrent-refusal"))
			return store.ErrRevisionConflict
		}
		return rawStore.WithTx(c, fn)
	}
	var retryLogBuf bytes.Buffer
	retryLog := slog.New(slog.NewTextHandler(&retryLogBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	pausedTr, ok = svc.PauseTriggerForRepeatedErrors(ctx, retried.ID, TriggerAutoPauseThreshold, retryLog)
	hook.OnWithTx = nil
	assert.True(t, ok, "CAS retry with still-matching trigger must succeed")
	require.NotNil(t, pausedTr)
	assert.Equal(t, TriggerAutoPauseThreshold+1, pausedTr.ConsecutiveErrorCount)
	assert.Equal(t, store.TriggerFireStatusRefused, pausedTr.LastFireStatus)
	assert.Contains(t, retryLogBuf.String(), "consecutive_errors=6", "must log post-CAS refreshed count (REV-N3)")
	assert.Contains(t, retryLogBuf.String(), "last_fire_status=refused", "must log post-CAS refreshed last_fire_status (REV-N3)")
	retryAudits, _, err := rawStore.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     retried.ID,
		MutationType: TriggerMutationTypeAutoPause,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, retryAudits, 1, "CAS retry must produce exactly one audit")
	assert.Equal(t, "system", retryAudits[0].ActorPrincipalKind)
	assert.Equal(t, "hub", retryAudits[0].ActorPrincipalID)
	var retrySummary map[string]any
	require.NoError(t, json.Unmarshal([]byte(retryAudits[0].AfterSummary), &retrySummary))
	assert.Equal(t, float64(TriggerAutoPauseThreshold+1), retrySummary["consecutive_errors"])
	assert.Equal(t, store.TriggerFireStatusRefused, retrySummary["last_fire_status"])

	// 7. Missing trigger and invalid arguments return false safely.
	_, ok = svc.PauseTriggerForRepeatedErrors(ctx, api.NewUUID(), TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
	_, ok = svc.PauseTriggerForRepeatedErrors(ctx, "", TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
	_, ok = svc.PauseTriggerForRepeatedErrors(ctx, below.ID, 0, nil)
	assert.False(t, ok)
	_, ok = (Service{}).PauseTriggerForRepeatedErrors(ctx, below.ID, TriggerAutoPauseThreshold, nil)
	assert.False(t, ok)
}

// TestPauseTriggersWithAuthority_ZeroPrincipalNoop verifies fail-closed
// hardening: an empty or half-empty principal returns immediately without
// scanning triggers and pauses nothing, including legacy triggers with no
// recorded authority.
func TestPauseTriggersWithAuthority_ZeroPrincipalNoop(t *testing.T) {
	var (
		hook      *hubstorefakes.HookStore
		rawStore  store.Store
		listCalls int
	)
	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		hook = h
		rawStore = h.Store
	}))
	require.NotNil(t, hook)
	require.NotNil(t, rawStore)
	ctx := context.Background()
	ts := rawStore.(store.TriggerStore)

	// Legacy trigger with no recorded authority (zero InitiatorAttribution).
	legacy := &store.Trigger{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Name:          "legacy-no-authority",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      api.NewUUID(),
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"x","message":"m"}`,
		Status:        store.TriggerStatusActive,
	}
	require.NoError(t, ts.CreateTrigger(ctx, legacy))

	// Trigger with an attributed user principal.
	attributed := &store.Trigger{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Name:          "attributed-user",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      api.NewUUID(),
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"x","message":"m"}`,
		Status:        store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	require.NoError(t, ts.CreateTrigger(ctx, attributed))

	hook.OnListTriggers = func(c context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error) {
		listCalls++
		return rawStore.ListTriggers(c, filter, opts)
	}
	defer func() { hook.OnListTriggers = nil }()

	// Empty and half-empty principals (Kind only, ID only) must short-circuit
	// before scanning triggers.
	f.svc.PauseTriggersWithAuthority(ctx, f.projectID, store.ScheduleAuthorityPrincipal{}, nil)
	f.svc.PauseTriggersWithAuthority(ctx, "", store.ScheduleAuthorityPrincipal{}, nil)
	f.svc.PauseTriggersWithAuthority(ctx, f.projectID, store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser}, nil)
	f.svc.PauseTriggersWithAuthority(ctx, "", store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser}, nil)
	f.svc.PauseTriggersWithAuthority(ctx, f.projectID, store.ScheduleAuthorityPrincipal{ID: f.owner.ID}, nil)
	f.svc.PauseTriggersWithAuthority(ctx, "", store.ScheduleAuthorityPrincipal{ID: f.owner.ID}, nil)

	assert.Equal(t, 0, listCalls, "empty and half-empty principals must return before ListTriggers")

	gotLegacy, err := ts.GetTrigger(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotLegacy.Status, "zero principal must not pause legacy trigger")
	assert.Equal(t, store.TriggerStatusReasonNone, gotLegacy.StatusReason)

	gotAttr, err := ts.GetTrigger(ctx, attributed.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotAttr.Status, "zero principal must not pause attributed trigger")
	assert.Equal(t, store.TriggerStatusReasonNone, gotAttr.StatusReason)
}

func assertAuditExcludesCanaries(t *testing.T, rec *store.MutationAuditRecord, canaries ...string) {
	t.Helper()
	require.NotNil(t, rec)
	fields := map[string]string{
		"ID":                          rec.ID,
		"MutationType":                rec.MutationType,
		"ActorPrincipalKind":          rec.ActorPrincipalKind,
		"ActorPrincipalID":            rec.ActorPrincipalID,
		"ActorCredentialID":           rec.ActorCredentialID,
		"ActorCredentialType":         rec.ActorCredentialType,
		"TargetType":                  rec.TargetType,
		"TargetID":                    rec.TargetID,
		"BeforeSummary":               rec.BeforeSummary,
		"AfterSummary":                rec.AfterSummary,
		"CanDelegateResult":           rec.CanDelegateResult,
		"CanDelegateReason":           rec.CanDelegateReason,
		"CredentialName":              rec.CredentialName,
		"CredentialBoundaryKind":      rec.CredentialBoundaryKind,
		"CredentialBoundaryProjectID": rec.CredentialBoundaryProjectID,
		"CredentialLabels":            rec.CredentialLabels,
		"CorrelationID":               rec.CorrelationID,
	}
	for field, val := range fields {
		for _, c := range canaries {
			assert.NotContains(t, val, c, "audit.%s must not contain canary %q", field, c)
		}
	}
}
