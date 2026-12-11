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

package entadapter_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestTriggerStore_MaxEventAgeSecondsRoundTripAndRevisionBump(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "max-age-proj",
		Slug: "max-age-" + projID[:8],
	}))

	// 1. Default 0 persists cleanly.
	trDefault := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   projID,
		Name:        "trig-default-age",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    uuid.NewString(),
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionMessage, Payload: `{"agentId":"a","message":"hi"}`}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
	}
	require.NoError(t, cs.CreateTrigger(ctx, trDefault))
	got, err := cs.GetTrigger(ctx, trDefault.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.MaxEventAgeSeconds)
	assert.Equal(t, int64(1), got.Revision)

	// 2. Explicit override persists on create.
	trOverride := &store.Trigger{
		ID:                 uuid.NewString(),
		ProjectID:          projID,
		Name:               "trig-explicit-age",
		SourceKind:         store.TriggerSourceKindWebhook,
		SourceID:           uuid.NewString(),
		MatchTypes:         []string{"webhook.received"},
		Actions:            []store.TriggerAction{{Type: store.TriggerActionMessage, Payload: `{"agentId":"a","message":"hi"}`}},
		SubjectMode:        store.TriggerSubjectModeNew,
		MaxEventAgeSeconds: 1800,
		Status:             store.TriggerStatusActive,
	}
	require.NoError(t, cs.CreateTrigger(ctx, trOverride))
	gotOverride, err := cs.GetTrigger(ctx, trOverride.ID)
	require.NoError(t, err)
	assert.Equal(t, 1800, gotOverride.MaxEventAgeSeconds)
	assert.Equal(t, int64(1), gotOverride.Revision)

	// 3. Updating MaxEventAgeSeconds persists new value and bumps Revision.
	gotOverride.MaxEventAgeSeconds = 7200
	require.NoError(t, cs.UpdateTrigger(ctx, gotOverride, store.TriggerFieldMask{MaxEventAgeSeconds: true}, 1, nil))
	updated, err := cs.GetTrigger(ctx, trOverride.ID)
	require.NoError(t, err)
	assert.Equal(t, 7200, updated.MaxEventAgeSeconds)
	assert.Equal(t, int64(2), updated.Revision)

	// 4. Resetting MaxEventAgeSeconds back to 0 bumps Revision again.
	updated.MaxEventAgeSeconds = 0
	require.NoError(t, cs.UpdateTrigger(ctx, updated, store.TriggerFieldMask{MaxEventAgeSeconds: true}, 2, nil))
	reset, err := cs.GetTrigger(ctx, trOverride.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, reset.MaxEventAgeSeconds)
	assert.Equal(t, int64(3), reset.Revision)
}
