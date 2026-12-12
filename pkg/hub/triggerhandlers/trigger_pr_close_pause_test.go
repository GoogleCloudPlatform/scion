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
