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

package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func execCreateBody(agentID string, argv ...string) map[string]any {
	return map[string]any{"eventType": "exec", "agentId": agentID, "command": argv, "fireIn": "1h"}
}

func storedExecEvents(t *testing.T, f *execAuthoringTestFixture) []store.ScheduledEvent {
	t.Helper()
	res, err := f.store.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{
		ProjectID: f.proj.ID, EventType: firepayload.ScheduledEventTypeExec,
	}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	return res.Items
}

func TestScheduledExecAuthoring_OwnerAllowedAndResolved(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	ownerIdent := userIdentityFor(f.owner)
	eventsPath := "/api/v1/projects/" + f.proj.ID + "/scheduled-events"

	sentinel := "EXECARGV-" + uuid.NewString()
	rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath,
		map[string]any{"eventType": "exec", "agentName": f.sibling.Slug, "command": []string{"sh", "-c", sentinel}, "timeoutSeconds": 30, "fireIn": "1h"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	assert.Contains(t, resp["payload"], sentinel, "the owner holds attach: argv revealed")

	evts := storedExecEvents(t, f)
	require.Len(t, evts, 1)
	p, err := firepayload.DecodeScheduledExecPayload(evts[0].Payload)
	require.NoError(t, err)
	assert.Equal(t, f.sibling.ID, p.AgentID, "agentId resolved at authoring")
	assert.Equal(t, f.sibling.Slug, p.AgentName)
	assert.Equal(t, 30, p.TimeoutSeconds)
	assert.Equal(t, store.ScheduledEventPending, evts[0].Status)
	assert.Equal(t, store.DelegationPrincipalUser, evts[0].InitiatorPrincipalKind)
	assert.Equal(t, f.owner.ID, evts[0].InitiatorPrincipalID)
}

// TestScheduledExecAuthoring_PayloadBounds (AC13): every bound is enforced
// at authoring and nothing is stored.
func TestScheduledExecAuthoring_PayloadBounds(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	ownerIdent := userIdentityFor(f.owner)
	eventsPath := "/api/v1/projects/" + f.proj.ID + "/scheduled-events"

	many := make([]string, 65)
	for i := range many {
		many[i] = "a"
	}
	big := strings.Repeat("x", 4097)
	total := make([]string, 5)
	for i := range total {
		total[i] = strings.Repeat("y", 4000)
	}
	body := func(mut func(m map[string]any)) map[string]any {
		m := execCreateBody(f.sibling.ID, "true")
		mut(m)
		return m
	}
	cases := map[string]map[string]any{
		"65 args":            body(func(m map[string]any) { m["command"] = many }),
		"NUL":                body(func(m map[string]any) { m["command"] = []string{"a\x00b"} }),
		"element over 4096":  body(func(m map[string]any) { m["command"] = []string{big} }),
		"total over 16384":   body(func(m map[string]any) { m["command"] = total }),
		"timeout 3601":       body(func(m map[string]any) { m["timeoutSeconds"] = 3601 }),
		"timeout -1":         body(func(m map[string]any) { m["timeoutSeconds"] = -1 }),
		"empty command":      body(func(m map[string]any) { m["command"] = []string{} }),
		"empty argv0":        body(func(m map[string]any) { m["command"] = []string{""} }),
		"unknown field":      {"eventType": "exec", "fireIn": "1h", "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"],"cwd":"/"}`},
		"trailing data":      {"eventType": "exec", "fireIn": "1h", "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"]} {}`},
		"payload and fields": {"eventType": "exec", "fireIn": "1h", "agentId": f.sibling.ID, "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"]}`},
		"payload and wake":   {"eventType": "exec", "fireIn": "1h", "wake": true, "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"]}`},
		"message field":      body(func(m map[string]any) { m["message"] = "hi" }),
		"template field":     body(func(m map[string]any) { m["template"] = "x" }),
		"no target":          {"eventType": "exec", "fireIn": "1h", "command": []string{"true"}},
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath, b)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Empty(t, storedExecEvents(t, f))
		})
	}

	t.Run("raw payload accepted", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath,
			map[string]any{"eventType": "exec", "fireIn": "1h", "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"],"timeoutSeconds":3600}`})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	t.Run("wake convenience field and raw payload accepted", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath,
			body(func(m map[string]any) { m["wake"] = true }))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var evt store.ScheduledEvent
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &evt))
		p, err := firepayload.DecodeScheduledExecPayload(evt.Payload)
		require.NoError(t, err)
		assert.True(t, p.Wake)

		rec2 := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath,
			map[string]any{"eventType": "exec", "fireIn": "1h", "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"],"wake":true}`})
		require.Equal(t, http.StatusCreated, rec2.Code, rec2.Body.String())
		var evt2 store.ScheduledEvent
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &evt2))
		p2, err := firepayload.DecodeScheduledExecPayload(evt2.Payload)
		require.NoError(t, err)
		assert.True(t, p2.Wake)
	})

	t.Run("exec fields on a message event", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath,
			map[string]any{"eventType": "message", "agentId": f.sibling.ID, "message": "hi", "command": []string{"true"}, "fireIn": "1h"})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})
}

// TestScheduledExecAuthoring_BodyLimit: create bodies over 64 KiB are
// refused for every event type.
func TestScheduledExecAuthoring_BodyLimit(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	ownerIdent := userIdentityFor(f.owner)
	eventsPath := "/api/v1/projects/" + f.proj.ID + "/scheduled-events"

	b := execCreateBody(f.sibling.ID, "true")
	b["padding"] = strings.Repeat("p", firepayload.ScheduleRequestBodyLimit+1)
	rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath, b)
	assert.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	assert.Less(t, rec.Code, 500, rec.Body.String())
	assert.Empty(t, storedExecEvents(t, f))

	m := map[string]any{"eventType": "message", "agentId": f.sibling.ID, "message": strings.Repeat("m", firepayload.ScheduleRequestBodyLimit+1), "fireIn": "1h"}
	rec = doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, eventsPath, m)
	assert.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	assert.Less(t, rec.Code, 500, rec.Body.String())
}
