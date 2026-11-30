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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestAuthoringSupportedKindWithoutHooksFailsClosed verifies O2: a non-webhook
// source kind with AuthoringSupported=true but no registered authoring hooks
// fails closed (HTTP 500) rather than silently skipping source authorization.
func TestAuthoringSupportedKindWithoutHooksFailsClosed(t *testing.T) {
	const incompleteKind = "incomplete-authoring-kind"
	trigger.RegisterTestSourceKind(t, incompleteKind, trigger.SourceKindPolicy{
		AuthoringSupported: true,
		DisplayName:        "Incomplete",
	})
	// Intentionally register NO TriggerSourceHubRegistration hooks.

	srv, s := testServer(t)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "incomplete-hooks", Slug: "incomplete-hooks"}
	require.NoError(t, s.CreateProject(ctx, proj))

	reqBody := `{
		"name": "should-fail-closed",
		"source": {"kind": "` + incompleteKind + `"},
		"match": {"types": ["incomplete.event"]},
		"action": {"type": "message", "agentName": "a1", "message": "hi"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", bytes.NewBufferString(reqBody))
	req = req.WithContext(contextWithIdentity(req.Context(), NewDevUser(DevUserConfig{})))
	rec := httptest.NewRecorder()
	srv.createTrigger(rec, req, proj.ID)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "authoring-supported kind without AuthorizeCreate hook must fail closed")
}
