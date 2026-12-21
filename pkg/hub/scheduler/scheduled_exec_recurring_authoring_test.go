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

func execRecurringCreateBody(name, agentID string, argv ...string) map[string]any {
	return map[string]any{
		"name":      name,
		"cronExpr":  "0 * * * *",
		"eventType": "exec",
		"agentId":   agentID,
		"command":   argv,
	}
}

func execRecurringStoredSchedules(t *testing.T, f *execAuthoringTestFixture) []store.Schedule {
	t.Helper()
	res, err := f.store.ListSchedules(context.Background(), store.ScheduleFilter{
		ProjectID: f.proj.ID,
		EventType: firepayload.ScheduledEventTypeExec,
	}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	return res.Items
}

// TestScheduledExecRecurringAuthoring_PayloadBoundsAndBodyLimit (AC13):
// enforces payload bounds, raw tombstone, field exclusivity, partial PATCH
// convenience merges, and the 64 KiB body limit on /schedules.
func TestScheduledExecRecurringAuthoring_PayloadBoundsAndBodyLimit(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	ownerIdent := userIdentityFor(f.owner)
	schedPath := "/api/v1/projects/" + f.proj.ID + "/schedules"

	many := make([]string, 65)
	for i := range many {
		many[i] = "a"
	}
	big := strings.Repeat("x", 4097)
	total := make([]string, 5)
	for i := range total {
		total[i] = strings.Repeat("y", 4000)
	}
	mk := func(mut func(m map[string]any)) map[string]any {
		m := execRecurringCreateBody("bound-"+uuid.NewString()[:8], f.sibling.ID, "true")
		mut(m)
		return m
	}

	badCreate := map[string]map[string]any{
		"65 args":            mk(func(m map[string]any) { m["command"] = many }),
		"NUL":                mk(func(m map[string]any) { m["command"] = []string{"a\x00b"} }),
		"element over 4096":  mk(func(m map[string]any) { m["command"] = []string{big} }),
		"total over 16384":   mk(func(m map[string]any) { m["command"] = total }),
		"timeout 3601":       mk(func(m map[string]any) { m["timeoutSeconds"] = 3601 }),
		"timeout -1":         mk(func(m map[string]any) { m["timeoutSeconds"] = -1 }),
		"empty command":      mk(func(m map[string]any) { m["command"] = []string{} }),
		"empty argv0":        mk(func(m map[string]any) { m["command"] = []string{""} }),
		"unknown field":      {"name": "u1", "cronExpr": "0 * * * *", "eventType": "exec", "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"],"cwd":"/"}`},
		"payload and fields": {"name": "pf", "cronExpr": "0 * * * *", "eventType": "exec", "agentId": f.sibling.ID, "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"]}`},
		"payload and wake":   {"name": "pw", "cronExpr": "0 * * * *", "eventType": "exec", "wake": true, "payload": `{"agentId":"` + f.sibling.ID + `","command":["true"]}`},
		"message field":      mk(func(m map[string]any) { m["message"] = "hi" }),
		"template field":     mk(func(m map[string]any) { m["template"] = "x" }),
		"no target":          {"name": "nt", "cronExpr": "0 * * * *", "eventType": "exec", "command": []string{"true"}},
		"exec on message":    {"name": "em", "cronExpr": "0 * * * *", "eventType": "message", "agentName": f.sibling.Slug, "message": "hi", "command": []string{"true"}},
		"agentId on message": {"name": "am", "cronExpr": "0 * * * *", "eventType": "message", "agentId": f.sibling.ID, "agentName": f.sibling.Slug, "message": "hi"},
	}
	for name, b := range badCreate {
		t.Run("create/"+name, func(t *testing.T) {
			rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, schedPath, b)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Empty(t, execRecurringStoredSchedules(t, f))
		})
	}

	// Raw tombstone -> 422 raw_input_removed on POST /schedules.
	rec := doSchedulerRequest(t, f.deps, f.svc, ownerIdent, http.MethodPost, schedPath, map[string]any{
		"name": "raw-tomb", "cronExpr": "0 * * * *", "eventType": "exec",
		"payload": `{"agentId":"` + f.sibling.ID + `","command":["true"],"raw":true}`,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// Raw payload create + partial convenience PATCH merges + PATCH bounds + 64 KiB body limit.
	fClean := setupExecAuthoringFixture(t)
	cleanOwner := userIdentityFor(fClean.owner)
	cleanPath := "/api/v1/projects/" + fClean.proj.ID + "/schedules"
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPost, cleanPath, map[string]any{
		"name":      "raw-ok",
		"cronExpr":  "0 * * * *",
		"eventType": "exec",
		"payload":   `{"agentId":"` + fClean.sibling.ID + `","command":["echo","v1"],"timeoutSeconds":300}`,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	scID, _ := created["id"].(string)
	require.NotEmpty(t, scID)

	// Partial PATCH: command only -> preserves timeoutSeconds=300 and agentId.
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"command": []string{"echo", "v2"}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sc, err := fClean.store.GetSchedule(context.Background(), scID)
	require.NoError(t, err)
	p, err := firepayload.DecodeScheduledExecPayload(sc.Payload)
	require.NoError(t, err)
	assert.Equal(t, []string{"echo", "v2"}, p.Command)
	assert.Equal(t, 300, p.TimeoutSeconds)

	// Partial PATCH: timeoutSeconds=0 resets timeout while preserving command.
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"timeoutSeconds": 0})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sc, err = fClean.store.GetSchedule(context.Background(), scID)
	require.NoError(t, err)
	p, err = firepayload.DecodeScheduledExecPayload(sc.Payload)
	require.NoError(t, err)
	assert.Equal(t, []string{"echo", "v2"}, p.Command)
	assert.Equal(t, 0, p.TimeoutSeconds)

	// Invalid PATCH bounds -> 400 and stored row unchanged.
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"timeoutSeconds": 3601})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"payload": `{"agentId":"` + fClean.sibling.ID + `","command":["true"]}`, "command": []string{"true"}})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Over 64 KiB body rejected on POST /schedules and PATCH /schedules/{id}.
	hugeCreate := execRecurringCreateBody("huge", fClean.sibling.ID, "true")
	hugeCreate["name"] = strings.Repeat("n", firepayload.ScheduleRequestBodyLimit+1)
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPost, cleanPath, hugeCreate)
	assert.GreaterOrEqual(t, rec.Code, 400)
	assert.Less(t, rec.Code, 500)

	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"name": strings.Repeat("n", firepayload.ScheduleRequestBodyLimit+1)})
	assert.GreaterOrEqual(t, rec.Code, 400)
	assert.Less(t, rec.Code, 500)

	// Partial PATCH: wake=true toggles wake while preserving command, and wake=false toggles it back.
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"wake": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sc, err = fClean.store.GetSchedule(context.Background(), scID)
	require.NoError(t, err)
	p, err = firepayload.DecodeScheduledExecPayload(sc.Payload)
	require.NoError(t, err)
	assert.True(t, p.Wake)
	assert.Equal(t, []string{"echo", "v2"}, p.Command)

	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+scID,
		map[string]any{"wake": false})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sc, err = fClean.store.GetSchedule(context.Background(), scID)
	require.NoError(t, err)
	p, err = firepayload.DecodeScheduledExecPayload(sc.Payload)
	require.NoError(t, err)
	assert.False(t, p.Wake)
	assert.Equal(t, []string{"echo", "v2"}, p.Command)

	// Create recurring exec with wake=true convenience field.
	wakeBody := execRecurringCreateBody("exec-wake-ok", fClean.sibling.ID, "true")
	wakeBody["wake"] = true
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPost, cleanPath, wakeBody)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var wakeCreated map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wakeCreated))
	wakeID, _ := wakeCreated["id"].(string)
	require.NotEmpty(t, wakeID)
	scWake, err := fClean.store.GetSchedule(context.Background(), wakeID)
	require.NoError(t, err)
	pWake, err := firepayload.DecodeScheduledExecPayload(scWake.Payload)
	require.NoError(t, err)
	assert.True(t, pWake.Wake)

	// PATCH wake on a non-exec (message) schedule is rejected with 400.
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPost, cleanPath, map[string]any{
		"name": "msg-sched", "cronExpr": "0 * * * *", "eventType": "message",
		"agentName": fClean.sibling.Slug, "message": "hello",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var msgCreated map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &msgCreated))
	msgID, _ := msgCreated["id"].(string)
	rec = doSchedulerRequest(t, fClean.deps, fClean.svc, cleanOwner, http.MethodPatch, cleanPath+"/"+msgID,
		map[string]any{"wake": true})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}
