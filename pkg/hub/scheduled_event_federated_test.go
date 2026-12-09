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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// doScheduledEventUserRequest makes a request with the given user identity
// and calls handleScheduledEvents directly (bypasses router auth middleware).
func doScheduledEventUserRequest(t *testing.T, srv *Server, identity Identity, method, projectID, eventPath string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}
	urlPath := "/api/v1/projects/" + projectID + "/scheduled-events"
	if eventPath != "" {
		urlPath += "/" + eventPath
	}
	req := httptest.NewRequest(method, urlPath, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if identity != nil {
		req = req.WithContext(contextWithIdentity(req.Context(), identity))
	}

	rec := httptest.NewRecorder()
	srv.handleScheduledEvents(rec, req, projectID, eventPath)
	return rec
}

func TestScheduledEvent_FederatedUserAllowed(t *testing.T) {
	srv, s, projectID := setupScheduledEventTest(t)
	ctx := context.Background()

	// Create a test identity that returns type "federated_user" and
	// implements UserIdentity with a UUID ID. This verifies that the
	// "federated_user" case in authorizeScheduledEventAccess reaches the
	// CheckAccess path instead of falling to the default deny.
	//
	// We use a UUID-based ID because the store requires UUIDs for user
	// records. A real FederatedUserIdentity uses "issuer:subject" as ID,
	// but the authorization code path under test only checks identity.Type()
	// and the UserIdentity type assertion — both of which this test identity
	// exercises faithfully.
	fedUserID := tid("sched-evt-fed-user")
	fedUser := &federatedTestIdentity{
		id:          fedUserID,
		email:       "fedsched@example.com",
		displayName: "Fed User",
		role:        "member",
	}

	// Register a store user so authz group/membership lookups succeed.
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          fedUserID,
		Email:       fedUser.Email(),
		DisplayName: fedUser.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))

	// Set up project membership infrastructure and owner role binding.
	project, err := s.GetProject(ctx, projectID)
	require.NoError(t, err)
	srv.seedProjectCreatorMembership(ctx, project)
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, fedUserID))

	t.Run("list allowed", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, srv, fedUser, http.MethodGet, projectID, "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	// The create passes the access check and reaches the revision ceiling,
	// which a federated credential cannot supply: the write is refused by
	// the delegation ceiling, not by the access check, and nothing is stored.
	t.Run("create reaches the revision ceiling", func(t *testing.T) {
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "30m",
			AgentName: "test-agent",
			Message:   "Hello from federated user",
		}
		rec := doScheduledEventUserRequest(t, srv, fedUser, http.MethodPost, projectID, "", req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), string(DeniedByDelegationCeiling))
		res, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, res.Items)
	})
}
