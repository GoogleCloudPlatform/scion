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
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestCreateExternalIdentity_DuplicateMapsTo409 verifies that a duplicate
// external-identity binding from the Ent-backed store wraps store.ErrAlreadyExists
// so hub error mapping answers 409 Conflict instead of 500 (ptone/scion#3037).
func TestCreateExternalIdentity_DuplicateMapsTo409(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	user1 := &store.User{
		ID:          uuid.NewString(),
		Email:       "dup-ext-1@example.com",
		DisplayName: "Dup Ext 1",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	user2 := &store.User{
		ID:          uuid.NewString(),
		Email:       "dup-ext-2@example.com",
		DisplayName: "Dup Ext 2",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, user1))
	require.NoError(t, s.CreateUser(ctx, user2))

	require.NoError(t, s.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:       uuid.NewString(),
		Provider: "google",
		Issuer:   "https://accounts.google.com",
		Subject:  "sub-dup-409",
		UserID:   user1.ID,
		Email:    user1.Email,
	}))

	err := s.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:       uuid.NewString(),
		Provider: "google",
		Issuer:   "https://accounts.google.com",
		Subject:  "sub-dup-409",
		UserID:   user2.ID,
		Email:    user2.Email,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, store.ErrAlreadyExists)

	rec := httptest.NewRecorder()
	writeErrorFromErr(rec, err, "")
	assert.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())

	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, ErrCodeConflict, body.Error.Code)
}
