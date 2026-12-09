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

package hub

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestApplyLiveSignInPolicy_NilUser_FailsClosed is a direct regression on
// applyLiveSignInPolicy's own nil guard: every caller finds its user record
// through a different store call, so the guard lives once in the shared
// helper rather than being re-implemented per caller. A nil user record
// must be rejected with a clean error, not a nil-pointer fault.
func TestApplyLiveSignInPolicy_NilUser_FailsClosed(t *testing.T) {
	got, err := applyLiveSignInPolicy(context.Background(), signInPolicyDeps{}, nil, "", "", false, signInPolicyPersistOpts{})
	if err == nil {
		t.Fatalf("expected an error for a nil user record, got user=%+v", got)
	}
	if got != nil {
		t.Fatalf("expected a nil user on error, got %+v", got)
	}
}

func TestApplySignInUserPatch_ClearsExistingGraphAvatar(t *testing.T) {
	const graphURL = "https://graph.microsoft.com/v1.0/me/photo/$value"
	const validURL = "https://cdn.example.com/avatar.png"

	tests := []struct {
		name       string
		activating bool
		existing   string
		idpAvatar  string
		want       string
	}{
		{
			name:      "active user with graph avatar cleared when idp sends empty",
			existing:  graphURL,
			idpAvatar: "",
			want:      "",
		},
		{
			name:      "active user with graph avatar cleared when idp sends graph url",
			existing:  graphURL,
			idpAvatar: graphURL,
			want:      "",
		},
		{
			name:      "active user with graph avatar replaced by valid url",
			existing:  graphURL,
			idpAvatar: validURL,
			want:      validURL,
		},
		{
			name:      "active user with valid avatar kept when idp sends empty",
			existing:  validURL,
			idpAvatar: "",
			want:      validURL,
		},
		{
			name:       "invited user with graph avatar cleared on activation",
			activating: true,
			existing:   graphURL,
			idpAvatar:  graphURL,
			want:       "",
		},
		{
			name:       "invited user does not store graph avatar on activation",
			activating: true,
			existing:   "",
			idpAvatar:  graphURL,
			want:       "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fresh := &store.User{
				ID:        "u-1",
				Email:     "entra@example.com",
				Status:    store.UserStatusActive,
				Role:      store.UserRoleMember,
				AvatarURL: tc.existing,
			}
			applySignInUserPatch(fresh, signInUserPatch{
				activating:   tc.activating,
				status:       store.UserStatusActive,
				role:         store.UserRoleMember,
				idpAvatarURL: tc.idpAvatar,
			})
			if fresh.AvatarURL != tc.want {
				t.Errorf("fresh.AvatarURL = %q, want %q", fresh.AvatarURL, tc.want)
			}
		})
	}
}

func TestApplyLiveSignInPolicy_ClearsExistingGraphAvatar(t *testing.T) {
	const graphURL = "https://graph.microsoft.com/v1.0/me/photo/$value"

	var persisted *store.User
	user := &store.User{
		ID:          "u-entra",
		Email:       "entra@example.com",
		DisplayName: "Entra User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		AvatarURL:   graphURL,
	}

	deps := signInPolicyDeps{
		UpdateUser: func(_ context.Context, u *store.User) error {
			cp := *u
			persisted = &cp
			return nil
		},
	}

	got, err := applyLiveSignInPolicy(
		context.Background(),
		deps,
		user,
		"Entra User",
		graphURL,
		true,
		signInPolicyPersistOpts{AlwaysPersist: false},
	)
	if err != nil {
		t.Fatalf("applyLiveSignInPolicy() failed: %v", err)
	}
	if got.AvatarURL != "" {
		t.Errorf("returned user.AvatarURL = %q, want empty", got.AvatarURL)
	}
	if persisted == nil {
		t.Fatal("expected UpdateUser to be called to persist cleared graph avatar")
	}
	if persisted.AvatarURL != "" {
		t.Errorf("persisted user.AvatarURL = %q, want empty", persisted.AvatarURL)
	}
}
