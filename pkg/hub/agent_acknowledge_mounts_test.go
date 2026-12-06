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

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyMountAckDispatcher struct {
	AgentDispatcher
	called   int
	gotActor string
	resp     *AcknowledgeMountsResponse
	err      error
}

func (d *spyMountAckDispatcher) DispatchAgentAcknowledgeMounts(_ context.Context, agent *store.Agent, actorID string) (*AcknowledgeMountsResponse, error) {
	d.called++
	d.gotActor = actorID
	if d.err != nil {
		return nil, d.err
	}
	if d.resp != nil {
		return d.resp, nil
	}
	return &AcknowledgeMountsResponse{
		Status:         "acknowledged",
		Agent:          agent.Slug,
		ContainerID:    "cid-1",
		MissingIndices: []int{0},
		BindsDigest:    "deadbeef",
		AcknowledgedBy: actorID,
		AcknowledgedAt: time.Now().UTC(),
	}, nil
}

func TestAgentAcknowledgeMounts(t *testing.T) {
	f := newMSFixture(t, "ackmounts")
	spy := &spyMountAckDispatcher{AgentDispatcher: f.srv.GetDispatcher()}
	f.srv.SetDispatcher(spy)

	path := "/api/v1/agents/" + f.agentA.ID + "/acknowledge-mounts"

	// 1. Agent token must be refused with 403 Forbidden (Hardening #5).
	agentTok := f.agentToken(f.agentA)
	rec := doRequestWithToken(t, f.srv, agentTok, http.MethodPost, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent token must be forbidden from acknowledging mounts")
	assert.Zero(t, spy.called)

	// 2. Non-admin member user must be refused with 403 Forbidden.
	member := &store.User{ID: f.userID, Email: f.userID + "@test.com", Role: "member", Status: store.UserStatusActive}
	rec = doRequestAsUser(t, f.srv, member, http.MethodPost, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "non-admin user must be forbidden from acknowledging mounts")
	assert.Zero(t, spy.called)

	// 3. Human Hub admin succeeds, dispatches to broker with admin actor ID, and writes audit record.
	admin := &store.User{ID: tid("ackmounts-admin"), Email: "ackmounts-admin@test.com", Role: store.UserRoleAdmin, Status: store.UserStatusActive}
	require.NoError(t, f.s.CreateUser(context.Background(), admin))
	rec = doRequestAsUser(t, f.srv, admin, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, spy.called)
	assert.Equal(t, admin.ID, spy.gotActor)

	var resp AcknowledgeMountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, f.agentA.ID, resp.AgentID)
	assert.Equal(t, "acknowledged", resp.Status)
	assert.Equal(t, []int{0}, resp.MissingIndices)
	assert.Equal(t, admin.ID, resp.AcknowledgedBy)
	assert.Equal(t, 1, countAudits(t, f.s, mutationTypeAgentMountsAcknowledged, f.agentA.ID))

	// 4. Broker 409 Conflict (e.g., control-path violation) propagates 409 cleanly.
	spy.err = &brokerStatusError{
		StatusCode: http.StatusConflict,
		Body:       `{"error":{"code":"control_path_mount","message":"Cannot acknowledge mounts: container mounts reach a Runtime Broker control path; container stopped"}}`,
	}
	rec = doRequestAsUser(t, f.srv, admin, http.MethodPost, path, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "control_path_mount")
}
