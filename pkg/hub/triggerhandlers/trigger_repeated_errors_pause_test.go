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

	// 1. Below threshold -> no pause.
	below := mkTrigger("below-threshold", store.TriggerStatusActive, "", TriggerAutoPauseThreshold-1, "err")
	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, below.ID, TriggerAutoPauseThreshold, nil))
	got, err := ts.GetTrigger(ctx, below.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status)

	// 2. At threshold -> pauses with repeated_errors, preserves consecutive count, logs IDs/counts only.
	atThresh := mkTrigger("at-threshold", store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "SECRET_ERROR_TEXT_NEVER_LOG")
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	assert.True(t, svc.PauseTriggerForRepeatedErrors(ctx, atThresh.ID, TriggerAutoPauseThreshold, log))
	got, err = ts.GetTrigger(ctx, atThresh.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, got.Status)
	assert.Equal(t, store.TriggerStatusReasonRepeatedErrors, got.StatusReason)
	assert.Equal(t, TriggerAutoPauseThreshold, got.ConsecutiveErrorCount, "pause must preserve diagnostic count")
	assert.Contains(t, logBuf.String(), "trigger auto-paused")
	assert.Contains(t, logBuf.String(), atThresh.ID)
	assert.NotContains(t, logBuf.String(), "SECRET_ERROR_TEXT_NEVER_LOG")
	assert.NotContains(t, logBuf.String(), "secret-payload")

	// 3. Already paused -> no-op, reason untouched.
	alreadyPaused := mkTrigger("already-paused", store.TriggerStatusPaused, store.TriggerStatusReasonSourceDeleted, TriggerAutoPauseThreshold+2, "err")
	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, alreadyPaused.ID, TriggerAutoPauseThreshold, nil))
	got, err = ts.GetTrigger(ctx, alreadyPaused.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusReasonSourceDeleted, got.StatusReason)

	// 4. Concurrent edit racing the pause bumps revision and resets count -> CAS fails, pause dropped.
	raced := mkTrigger("raced-edit", store.TriggerStatusActive, "", TriggerAutoPauseThreshold, "err")
	injected := false
	hook.OnUpdateTrigger = func(c context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
		if tr.ID == raced.ID && !injected {
			injected = true
			// Simulate concurrent author edit clearing consecutive errors and bumping revision.
			editCopy := *raced
			editCopy.Description = "concurrent fix"
			require.NoError(t, ts.UpdateTrigger(c, &editCopy, store.TriggerFieldMask{Description: true}, raced.Revision, nil))
		}
		return rawStore.UpdateTrigger(c, tr, fields, expectedRev, attr)
	}
	defer func() { hook.OnUpdateTrigger = nil }()

	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, raced.ID, TriggerAutoPauseThreshold, nil))
	assert.True(t, injected)
	got, err = ts.GetTrigger(ctx, raced.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, got.Status, "concurrent edit must drop auto-pause")
	assert.Equal(t, "concurrent fix", got.Description)
	assert.Equal(t, 0, got.ConsecutiveErrorCount)

	// 5. Missing trigger and invalid arguments return false safely.
	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, api.NewUUID(), TriggerAutoPauseThreshold, nil))
	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, "", TriggerAutoPauseThreshold, nil))
	assert.False(t, svc.PauseTriggerForRepeatedErrors(ctx, below.ID, 0, nil))
	assert.False(t, (Service{}).PauseTriggerForRepeatedErrors(ctx, below.ID, TriggerAutoPauseThreshold, nil))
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
