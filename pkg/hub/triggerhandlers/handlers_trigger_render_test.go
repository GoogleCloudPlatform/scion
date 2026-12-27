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
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerRender_GetProjectErrors(t *testing.T) {
	var (
		mu        sync.Mutex
		injectErr error
	)
	setErr := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		injectErr = err
	}

	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnGetProject = func(ctx context.Context, id string) (*store.Project, error) {
			mu.Lock()
			err := injectErr
			mu.Unlock()
			if err != nil {
				return nil, err
			}
			return h.Store.GetProject(ctx, id)
		}
	}))
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "proj-err-hook")

	trPayload, err := json.Marshal(firepayload.DispatchAgentEventPayload{
		Template: "default",
		Task:     "Task for ${project.name}",
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Name:          "proj-err-trigger",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep.ID,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: string(trPayload),
		SubjectMode:   store.TriggerSubjectModeNew,
		Status:        store.TriggerStatusActive,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	now := time.Now().UTC().Truncate(time.Second)
	ev := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     ep.ID,
		Type:         "webhook.received",
		Subject:      "s1",
		DedupKey:     "proj-err-dedup",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": ep.Name},
		Payload:      `{}`,
		PayloadBytes: 2,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))

	renderSubPath := tr.ID + "/render?eventId=" + url.QueryEscape(ev.ID)

	t.Run("GetProject ErrNotFound returns 404", func(t *testing.T) {
		setErr(store.ErrNotFound)
		t.Cleanup(func() { setErr(nil) })

		rec := f.doTrigger(t, f.memberAuth, renderSubPath, http.MethodPost, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("GetProject unexpected store error returns 500", func(t *testing.T) {
		setErr(errors.New("db unavailable"))
		t.Cleanup(func() { setErr(nil) })

		rec := f.doTrigger(t, f.memberAuth, renderSubPath, http.MethodPost, nil)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	})
}

func TestTriggerRender_HiddenStoredEventReturns404(t *testing.T) {
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindUserPresence, trigger.SourceKindPolicy{
		AuthoringSupported: true,
		HideStoredEvents:   true,
	})
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	trPayload, err := json.Marshal(firepayload.MessageEventPayload{
		AgentID: api.NewUUID(),
		Message: "User ${event.attributes.user_id} is ${event.attributes.edge}",
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Name:          "presence-render-trigger",
		SourceKind:    store.TriggerSourceKindUserPresence,
		SourceID:      f.projectID,
		MatchTypes:    []string{"user_presence.online"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: string(trPayload),
		SubjectMode:   store.TriggerSubjectModeNew,
		Status:        store.TriggerStatusActive,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	now := time.Now().UTC().Truncate(time.Second)
	ev := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindUserPresence,
		SourceID:   f.projectID,
		Type:       "user_presence.online",
		Subject:    "user:" + f.owner.ID,
		DedupKey:   "user_presence:" + f.projectID + ":" + f.owner.ID + ":1",
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{
			"user_id":        f.owner.ID,
			"edge":           "online",
			"previous_state": "offline",
			"current_state":  "online",
		},
		Status:    store.TriggerEventStatusProcessed,
		CreatedAt: now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))

	renderSubPath := tr.ID + "/render?eventId=" + url.QueryEscape(ev.ID)
	rec := f.doTrigger(t, f.memberAuth, renderSubPath, http.MethodPost, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}
