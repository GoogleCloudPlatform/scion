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
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestCIPresetTriggerPinsPR(t *testing.T) {
	const (
		presetID = "github.ci_completed"
		prRef    = "octo-org/octo-repo#42"
	)

	cases := []struct {
		name      string
		matchForm string
		presetID  string
		prRef     string
		want      bool
	}{
		{
			name:      "exact match",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42","conclusions":["success"]}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      true,
		},
		{
			name:      "absent MatchForm",
			matchForm: "",
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "whitespace MatchForm",
			matchForm: "   ",
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "malformed JSON",
			matchForm: `{"preset":"github.ci_completed","fields":{"pr":`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "non-object JSON",
			matchForm: `["github.ci_completed"]`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "wrong preset",
			matchForm: `{"preset":"github.pr_opened","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "missing fields",
			matchForm: `{"preset":"github.ci_completed","version":1}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "null fields",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":null}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "non-string pr field",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":42}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "empty pr field",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":""}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "pr number mismatch",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#43"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "repo mismatch",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/other-repo#42"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "case mismatch in owner/repo",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"Octo-Org/octo-repo#42"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "case mismatch in preset",
			matchForm: `{"preset":"GitHub.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "subject prefix in pr field",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"github:octo-org/octo-repo#42"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "leading zero in pr number",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#042"}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "surrounding whitespace in pr field",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":" octo-org/octo-repo#42 "}}`,
			presetID:  presetID,
			prRef:     prRef,
			want:      false,
		},
		{
			name:      "empty target prRef never wildcard-matches",
			matchForm: `{"preset":"github.ci_completed","version":1,"fields":{"pr":""}}`,
			presetID:  presetID,
			prRef:     "",
			want:      false,
		},
		{
			name:      "empty target presetID never wildcard-matches",
			matchForm: `{"preset":"","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
			presetID:  "",
			prRef:     prRef,
			want:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ciPresetTriggerPinsPR(store.Trigger{MatchForm: tc.matchForm}, tc.presetID, tc.prRef)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestPauseCIPresetTriggersForClosedPR_ConflictRetryAndSourceIDInvariant verifies:
//   - concurrent metadata-only edit -> CAS retry lands the pause (preserving edit);
//   - concurrent MatchForm detachment/retargeting -> skipped silently, stays active;
//   - concurrent delete (ErrNotFound on update or on re-read) -> skipped silently;
//   - retry bound exhausted (3 consecutive ErrRevisionConflict) -> Warn log with trigger_id;
//   - SourceID invariant: SourceID == "" and SourceID == sourceID are paused, while
//     a trigger pinned to a different SourceID stays active.
func TestPauseCIPresetTriggersForClosedPR_ConflictRetryAndSourceIDInvariant(t *testing.T) {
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

	const (
		presetID = "github.ci_completed"
		prRef    = "octo-org/octo-repo#42"
		sourceID = "987654"
	)
	matchingForm := `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`

	mkTrigger := func(name, trSourceID, matchForm string) *store.Trigger {
		t.Helper()
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindGitHub,
			SourceID:       trSourceID,
			MatchTypes:     []string{"github.check_suite"},
			MatchDialect:   store.TriggerDialectCEL,
			MatchForm:      matchForm,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"ci"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedBy:      f.owner.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		return tr
	}

	trMeta := mkTrigger("pr-close-meta-edit", "", matchingForm)
	trDetached := mkTrigger("pr-close-detached", "", matchingForm)
	trDelUpdate := mkTrigger("pr-close-del-update", "", matchingForm)
	trDelReread := mkTrigger("pr-close-del-reread", "", matchingForm)
	trExhaust := mkTrigger("pr-close-exhaust", "", matchingForm)
	trExactSource := mkTrigger("pr-close-exact-source", sourceID, matchingForm)
	trOtherSource := mkTrigger("pr-close-other-source", "111222", matchingForm)

	attempts := map[string]int{}
	hook.OnUpdateTrigger = func(callCtx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
		attempts[tr.ID]++
		n := attempts[tr.ID]
		switch tr.ID {
		case trMeta.ID:
			if n == 1 {
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.Description = "concurrent-meta-edit"
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
		case trDetached.ID:
			if n == 1 {
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.MatchForm = ""
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{MatchForm: true}, cur.Revision, nil))
			}
		case trDelUpdate.ID:
			if n == 1 {
				require.NoError(t, rawStore.DeleteTrigger(callCtx, tr.ID, 0))
			}
		case trDelReread.ID:
			if n == 1 {
				require.NoError(t, rawStore.DeleteTrigger(callCtx, tr.ID, 0))
				return store.ErrRevisionConflict
			}
		case trExhaust.ID:
			cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
			require.NoError(t, gErr)
			cur.Description = "concurrent-edit-" + string(rune('0'+n))
			require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
		}
		return rawStore.UpdateTrigger(callCtx, tr, fields, expectedRev, attr)
	}
	defer func() { hook.OnUpdateTrigger = nil }()

	logHandler := &triggerPauseLogHandler{}
	origLogger := f.deps.logger
	f.deps.logger = slog.New(logHandler)
	defer func() { f.deps.logger = origLogger }()

	paused := f.svc.PauseCIPresetTriggersForClosedPR(ctx, f.projectID, store.TriggerSourceKindGitHub, sourceID, presetID, prRef)
	assert.Equal(t, 2, paused, "expected only trMeta and trExactSource to be paused")

	// 1. Metadata-only edit: pause landed on retry (attempt 2), preserving edit.
	assert.Equal(t, 2, attempts[trMeta.ID], "metadata-only conflict must retry and succeed on attempt 2")
	gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotMeta.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotMeta.StatusReason)
	assert.Equal(t, "concurrent-meta-edit", gotMeta.Description)
	assert.Equal(t, int64(3), gotMeta.Revision)
	assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

	// 2. MatchForm detached concurrently: skipped after re-read, stays active, no Warn.
	assert.Equal(t, 1, attempts[trDetached.ID])
	gotDetached, err := rawStore.GetTrigger(ctx, trDetached.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotDetached.Status)
	assert.Empty(t, gotDetached.MatchForm)
	assert.Empty(t, logHandler.warnsWithTriggerID(trDetached.ID))

	// 3. Deleted concurrently (on update or re-read): skipped silently, no Warn.
	assert.Equal(t, 1, attempts[trDelUpdate.ID])
	assert.Equal(t, 1, attempts[trDelReread.ID])
	assert.Empty(t, logHandler.warnsWithTriggerID(trDelUpdate.ID))
	assert.Empty(t, logHandler.warnsWithTriggerID(trDelReread.ID))

	// 4. Exhausted retry bound (3 attempts): Warn logged with trigger_id, stays active.
	assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
	gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotExhaust.Status)
	require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID),
		"exhausting retry bound must log a Warn with trigger_id")

	// 5. SourceID invariant: exact matching sourceID is paused; different sourceID stays active.
	gotExact, err := rawStore.GetTrigger(ctx, trExactSource.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotExact.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotExact.StatusReason)

	assert.Equal(t, 0, attempts[trOtherSource.ID], "trigger pinned to another sourceID must not be updated")
	gotOther, err := rawStore.GetTrigger(ctx, trOtherSource.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotOther.Status)
}

// TestResumeCIPresetTriggersForReopenedPR_ConflictRetryAndReasonGate verifies:
//   - concurrent metadata-only edit -> CAS retry lands the resume (preserving edit);
//   - concurrent user pause (StatusReason cleared to "") -> skipped silently, stays paused;
//   - concurrent target_deleted / creator_deleted -> skipped silently, stays paused;
//   - concurrent MatchForm detachment -> skipped silently, stays paused;
//   - concurrent delete (ErrNotFound on update or re-read) -> skipped silently;
//   - retry bound exhausted (3 consecutive ErrRevisionConflict) -> Warn log with trigger_id;
//   - SourceID invariant: "" and exact sourceID are resumed, while a different SourceID stays paused.
func TestResumeCIPresetTriggersForReopenedPR_ConflictRetryAndReasonGate(t *testing.T) {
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

	const (
		presetID = "github.ci_completed"
		prRef    = "octo-org/octo-repo#42"
		sourceID = "987654"
	)
	matchingForm := `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`

	mkPausedTrigger := func(name, trSourceID, reason, matchForm string) *store.Trigger {
		t.Helper()
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindGitHub,
			SourceID:       trSourceID,
			MatchTypes:     []string{"github.check_suite"},
			MatchDialect:   store.TriggerDialectCEL,
			MatchForm:      matchForm,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"ci"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusPaused,
			StatusReason:   reason,
			CreatedBy:      f.owner.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		return tr
	}

	trMeta := mkPausedTrigger("reopen-meta-edit", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trUserPauseRace := mkPausedTrigger("reopen-user-pause-race", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trTargetDelRace := mkPausedTrigger("reopen-target-del-race", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trDetached := mkPausedTrigger("reopen-detached", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trDelUpdate := mkPausedTrigger("reopen-del-update", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trDelReread := mkPausedTrigger("reopen-del-reread", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trExhaust := mkPausedTrigger("reopen-exhaust", "", store.TriggerStatusReasonPRClosed, matchingForm)
	trExactSource := mkPausedTrigger("reopen-exact-source", sourceID, store.TriggerStatusReasonPRClosed, matchingForm)
	trOtherSource := mkPausedTrigger("reopen-other-source", "111222", store.TriggerStatusReasonPRClosed, matchingForm)
	trUserPausedInit := mkPausedTrigger("reopen-user-paused-init", "", store.TriggerStatusReasonNone, matchingForm)
	trCreatorDelInit := mkPausedTrigger("reopen-creator-del-init", "", store.TriggerStatusReasonCreatorDeleted, matchingForm)

	attempts := map[string]int{}
	hook.OnWithTx = func(txCtx context.Context, fn func(tx store.Store) error) error {
		var postRollback func()
		err := rawStore.WithTx(txCtx, func(tx store.Store) error {
			wrappedTx := &hubstorefakes.HookStore{
				Store: tx,
				Fault: hook.Fault,
				OnUpdateTriggerStatus: func(callCtx context.Context, id, status, reason string, expectedRev int64) (int64, error) {
					attempts[id]++
					n := attempts[id]
					switch id {
					case trMeta.ID:
						if n == 1 {
							postRollback = func() {
								cur, gErr := rawStore.GetTrigger(callCtx, id)
								require.NoError(t, gErr)
								cur.Description = "concurrent-meta-edit"
								require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
							}
							return 0, store.ErrRevisionConflict
						}
					case trUserPauseRace.ID:
						if n == 1 {
							postRollback = func() {
								_, uErr := rawStore.UpdateTriggerStatus(callCtx, id, store.TriggerStatusPaused, store.TriggerStatusReasonNone, 0)
								require.NoError(t, uErr)
							}
							return 0, store.ErrRevisionConflict
						}
					case trTargetDelRace.ID:
						if n == 1 {
							postRollback = func() {
								_, uErr := rawStore.UpdateTriggerStatus(callCtx, id, store.TriggerStatusPaused, store.TriggerStatusReasonTargetDeleted, 0)
								require.NoError(t, uErr)
							}
							return 0, store.ErrRevisionConflict
						}
					case trDetached.ID:
						if n == 1 {
							postRollback = func() {
								cur, gErr := rawStore.GetTrigger(callCtx, id)
								require.NoError(t, gErr)
								cur.MatchForm = ""
								require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{MatchForm: true}, cur.Revision, nil))
							}
							return 0, store.ErrRevisionConflict
						}
					case trDelUpdate.ID:
						if n == 1 {
							postRollback = func() {
								require.NoError(t, rawStore.DeleteTrigger(callCtx, id, 0))
							}
							return 0, store.ErrNotFound
						}
					case trDelReread.ID:
						if n == 1 {
							postRollback = func() {
								require.NoError(t, rawStore.DeleteTrigger(callCtx, id, 0))
							}
							return 0, store.ErrRevisionConflict
						}
					case trExhaust.ID:
						postRollback = func() {
							cur, gErr := rawStore.GetTrigger(callCtx, id)
							require.NoError(t, gErr)
							cur.Description = "concurrent-edit-" + string(rune('0'+n))
							require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
						}
						return 0, store.ErrRevisionConflict
					}
					return tx.UpdateTriggerStatus(callCtx, id, status, reason, expectedRev)
				},
			}
			return fn(wrappedTx)
		})
		if postRollback != nil {
			postRollback()
		}
		return err
	}
	defer func() { hook.OnWithTx = nil }()

	logHandler := &triggerPauseLogHandler{}
	origLogger := f.deps.logger
	f.deps.logger = slog.New(logHandler)
	defer func() { f.deps.logger = origLogger }()

	resumed := f.svc.ResumeCIPresetTriggersForReopenedPR(ctx, f.projectID, store.TriggerSourceKindGitHub, sourceID, presetID, prRef)
	assert.Equal(t, 2, resumed, "expected only trMeta and trExactSource to be resumed")

	// 1. Metadata-only edit: resume landed on retry (attempt 2), preserving edit.
	assert.Equal(t, 2, attempts[trMeta.ID])
	gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotMeta.Status)
	assert.Empty(t, gotMeta.StatusReason)
	assert.Equal(t, "concurrent-meta-edit", gotMeta.Description)
	assert.Equal(t, int64(3), gotMeta.Revision)
	assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

	// 2. Concurrent user pause: never overwritten, stays paused with empty reason.
	assert.Equal(t, 1, attempts[trUserPauseRace.ID])
	gotUserRace, err := rawStore.GetTrigger(ctx, trUserPauseRace.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotUserRace.Status)
	assert.Empty(t, gotUserRace.StatusReason)
	assert.Empty(t, logHandler.warnsWithTriggerID(trUserPauseRace.ID))

	// 3. Concurrent target_deleted: never overwritten, stays paused with target_deleted.
	assert.Equal(t, 1, attempts[trTargetDelRace.ID])
	gotTargetRace, err := rawStore.GetTrigger(ctx, trTargetDelRace.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotTargetRace.Status)
	assert.Equal(t, store.TriggerStatusReasonTargetDeleted, gotTargetRace.StatusReason)
	assert.Empty(t, logHandler.warnsWithTriggerID(trTargetDelRace.ID))

	// 4. MatchForm detached concurrently: skipped after re-read, stays paused.
	assert.Equal(t, 1, attempts[trDetached.ID])
	gotDetached, err := rawStore.GetTrigger(ctx, trDetached.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotDetached.Status)
	assert.Empty(t, gotDetached.MatchForm)
	assert.Empty(t, logHandler.warnsWithTriggerID(trDetached.ID))

	// 5. Deleted concurrently (on update or re-read): skipped silently, no Warn.
	assert.Equal(t, 1, attempts[trDelUpdate.ID])
	assert.Equal(t, 1, attempts[trDelReread.ID])
	assert.Empty(t, logHandler.warnsWithTriggerID(trDelUpdate.ID))
	assert.Empty(t, logHandler.warnsWithTriggerID(trDelReread.ID))

	// 6. Exhausted retry bound: Warn logged with trigger_id, stays paused/pr_closed.
	assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
	gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotExhaust.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotExhaust.StatusReason)
	require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID))

	// 7. SourceID invariant and non-pr_closed initial rows.
	gotExact, err := rawStore.GetTrigger(ctx, trExactSource.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotExact.Status)
	assert.Empty(t, gotExact.StatusReason)

	assert.Equal(t, 0, attempts[trOtherSource.ID])
	gotOther, err := rawStore.GetTrigger(ctx, trOtherSource.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotOther.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotOther.StatusReason)

	assert.Equal(t, 0, attempts[trUserPausedInit.ID])
	gotUserInit, err := rawStore.GetTrigger(ctx, trUserPausedInit.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotUserInit.Status)
	assert.Empty(t, gotUserInit.StatusReason)

	assert.Equal(t, 0, attempts[trCreatorDelInit.ID])
	gotCreatorInit, err := rawStore.GetTrigger(ctx, trCreatorDelInit.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotCreatorInit.Status)
	assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotCreatorInit.StatusReason)
}

// TestCIPresetTriggers_MultiPagePauseAndResume verifies keyset pagination
// stability when pausing and resuming more than triggerCreatorPausePageSize
// (>200) matching triggers in one call.
func TestCIPresetTriggers_MultiPagePauseAndResume(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	const (
		presetID   = "github.ci_completed"
		prRef      = "octo-org/octo-repo#77"
		sourceID   = "987654"
		totalMatch = triggerCreatorPausePageSize + 5 // 205 > 200 -> 2 pages
	)
	matchingForm := `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#77"}}`
	otherPRForm := `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#88"}}`

	mkTrigger := func(name, status, reason, matchForm string) string {
		t.Helper()
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindGitHub,
			SourceID:       "",
			MatchTypes:     []string{"github.check_suite"},
			MatchDialect:   store.TriggerDialectCEL,
			MatchForm:      matchForm,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"ci"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         status,
			StatusReason:   reason,
			CreatedBy:      f.owner.ID,
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		return tr.ID
	}

	matchingIDs := make([]string, 0, totalMatch)
	for i := range totalMatch {
		matchingIDs = append(matchingIDs, mkTrigger(fmt.Sprintf("mp-ci-%03d", i), store.TriggerStatusActive, "", matchingForm))
	}
	otherPRID := mkTrigger("mp-other-pr", store.TriggerStatusActive, "", otherPRForm)
	userPausedID := mkTrigger("mp-user-paused", store.TriggerStatusPaused, store.TriggerStatusReasonNone, matchingForm)

	paused := f.svc.PauseCIPresetTriggersForClosedPR(ctx, f.projectID, store.TriggerSourceKindGitHub, sourceID, presetID, prRef)
	assert.Equal(t, totalMatch, paused, "every matching trigger across all pages must be paused")

	for _, id := range matchingIDs {
		got, err := f.store.GetTrigger(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, got.Status)
		assert.Equal(t, store.TriggerStatusReasonPRClosed, got.StatusReason)
	}
	gotOther, err := f.store.GetTrigger(ctx, otherPRID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotOther.Status)
	gotUserPaused, err := f.store.GetTrigger(ctx, userPausedID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotUserPaused.Status)
	assert.Empty(t, gotUserPaused.StatusReason)

	resumed := f.svc.ResumeCIPresetTriggersForReopenedPR(ctx, f.projectID, store.TriggerSourceKindGitHub, sourceID, presetID, prRef)
	assert.Equal(t, totalMatch, resumed, "every pr_closed trigger across all pages must be resumed")

	for _, id := range matchingIDs {
		got, err := f.store.GetTrigger(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, got.Status)
		assert.Empty(t, got.StatusReason)
	}
	gotUserPausedAfter, err := f.store.GetTrigger(ctx, userPausedID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotUserPausedAfter.Status)
	assert.Empty(t, gotUserPausedAfter.StatusReason)
}

// TestResumePRClosedTrigger_EnforcesPrecondition verifies that the unexported
// resumePRClosedTrigger leaf self-enforces Status==paused,
// StatusReason==pr_closed, and Revision>0 before calling UpdateTriggerStatus,
// and that resumeTriggerWithRetry logs at Warn and counts precondition failures
// as not-resumed.
func TestResumePRClosedTrigger_EnforcesPrecondition(t *testing.T) {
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

	mkRow := func(name, status, reason string) *store.Trigger {
		t.Helper()
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindGitHub,
			MatchTypes:     []string{"github.check_suite"},
			MatchDialect:   store.TriggerDialectCEL,
			MatchForm:      `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"ci"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         status,
			StatusReason:   reason,
			CreatedBy:      f.owner.ID,
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		got, err := rawStore.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.Greater(t, got.Revision, int64(0))
		return got
	}

	var writeCalls int
	hook.OnWithTx = func(txCtx context.Context, fn func(tx store.Store) error) error {
		return rawStore.WithTx(txCtx, func(tx store.Store) error {
			wrappedTx := &hubstorefakes.HookStore{
				Store: tx,
				Fault: hook.Fault,
				OnUpdateTriggerStatus: func(callCtx context.Context, id, status, reason string, expectedRev int64) (int64, error) {
					writeCalls++
					return tx.UpdateTriggerStatus(callCtx, id, status, reason, expectedRev)
				},
			}
			return fn(wrappedTx)
		})
	}
	defer func() { hook.OnWithTx = nil }()

	cases := []struct {
		name        string
		status      string
		reason      string
		overrideRev *int64
		wantStatus  string
		wantReason  string
	}{
		{
			name:       "active row",
			status:     store.TriggerStatusActive,
			reason:     store.TriggerStatusReasonNone,
			wantStatus: store.TriggerStatusActive,
			wantReason: store.TriggerStatusReasonNone,
		},
		{
			name:       "user paused (empty reason)",
			status:     store.TriggerStatusPaused,
			reason:     store.TriggerStatusReasonNone,
			wantStatus: store.TriggerStatusPaused,
			wantReason: store.TriggerStatusReasonNone,
		},
		{
			name:       "paused with target_deleted",
			status:     store.TriggerStatusPaused,
			reason:     store.TriggerStatusReasonTargetDeleted,
			wantStatus: store.TriggerStatusPaused,
			wantReason: store.TriggerStatusReasonTargetDeleted,
		},
		{
			name:       "paused with creator_deleted",
			status:     store.TriggerStatusPaused,
			reason:     store.TriggerStatusReasonCreatorDeleted,
			wantStatus: store.TriggerStatusPaused,
			wantReason: store.TriggerStatusReasonCreatorDeleted,
		},
		{
			name:        "pr_closed with revision 0",
			status:      store.TriggerStatusPaused,
			reason:      store.TriggerStatusReasonPRClosed,
			overrideRev: new(int64(0)),
			wantStatus:  store.TriggerStatusPaused,
			wantReason:  store.TriggerStatusReasonPRClosed,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := mkRow(fmt.Sprintf("precond-%d", i), tc.status, tc.reason)
			origRev := row.Revision
			arg := *row
			if tc.overrideRev != nil {
				arg.Revision = *tc.overrideRev
			}

			writeCalls = 0
			err := f.svc.resumePRClosedTrigger(ctx, f.store, arg)
			require.ErrorIs(t, err, errResumePRClosedPrecondition)
			assert.Equal(t, 0, writeCalls, "UpdateTriggerStatus must not be called on precondition failure")

			after, gErr := rawStore.GetTrigger(ctx, row.ID)
			require.NoError(t, gErr)
			assert.Equal(t, tc.wantStatus, after.Status)
			assert.Equal(t, tc.wantReason, after.StatusReason)
			assert.Equal(t, origRev, after.Revision)
		})
	}

	t.Run("caller logs Warn and counts as not-resumed on precondition failure", func(t *testing.T) {
		row := mkRow("precond-caller", store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		arg := *row
		arg.Revision = 0

		logHandler := &triggerPauseLogHandler{}
		log := slog.New(logHandler)

		writeCalls = 0
		resumed := f.svc.resumeTriggerWithRetry(ctx, f.store, arg, func(store.Trigger) bool { return true }, log, "Failed to resume trigger")
		assert.False(t, resumed)
		assert.Equal(t, 0, writeCalls)
		require.NotEmpty(t, logHandler.warnsWithTriggerID(row.ID))

		after, gErr := rawStore.GetTrigger(ctx, row.ID)
		require.NoError(t, gErr)
		assert.Equal(t, store.TriggerStatusPaused, after.Status)
		assert.Equal(t, store.TriggerStatusReasonPRClosed, after.StatusReason)
		assert.Equal(t, row.Revision, after.Revision)
	})

	t.Run("valid paused pr_closed row with positive revision succeeds", func(t *testing.T) {
		row := mkRow("precond-valid", store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)

		writeCalls = 0
		err := f.svc.resumePRClosedTrigger(ctx, f.store, *row)
		require.NoError(t, err)
		assert.Equal(t, 1, writeCalls)

		after, gErr := rawStore.GetTrigger(ctx, row.ID)
		require.NoError(t, gErr)
		assert.Equal(t, store.TriggerStatusActive, after.Status)
		assert.Empty(t, after.StatusReason)
		assert.Equal(t, row.Revision+1, after.Revision)
	})
}
