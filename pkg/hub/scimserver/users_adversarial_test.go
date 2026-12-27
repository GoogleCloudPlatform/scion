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

package scimserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type userAdversarialDeps struct {
	SCIMDeps
	st              store.Store
	deleteMode      string
	holdsSysBindFn  func(ctx context.Context, st store.Store, u *store.User) (bool, error)
	deleteCascade   error
	lastSuperErr    error
	adminLockErr    error
	conduitUsers    []string
	deactivatedUIDs []string
}

func (d *userAdversarialDeps) Store() store.Store { return d.st }
func (d *userAdversarialDeps) SCIMEnabled() bool  { return true }
func (d *userAdversarialDeps) EffectiveSCIMConfig() opsettings.SCIMConfig {
	mode := d.deleteMode
	if mode == "" {
		mode = opsettings.SCIMDeleteModeSafeDelete
	}
	return opsettings.SCIMConfig{
		Enabled:    true,
		DeleteMode: mode,
	}
}
func (d *userAdversarialDeps) DefaultUserRole() string                                       { return store.UserRoleMember }
func (d *userAdversarialDeps) IsEmailDomainAuthorized(string) bool                           { return true }
func (d *userAdversarialDeps) PublicURL() string                                             { return "https://hub.example.com" }
func (d *userAdversarialDeps) Now() time.Time                                                { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
func (d *userAdversarialDeps) ClientIP(*http.Request) string                                 { return "198.51.100.2" }
func (d *userAdversarialDeps) IsAdminEmail(string) bool                                      { return false }
func (d *userAdversarialDeps) IsTransportIdentity(string) bool                               { return false }
func (d *userAdversarialDeps) ApplyAuditActor(context.Context, *store.MutationAuditRecord)   {}
func (d *userAdversarialDeps) EmitSCIMAuditEvent(context.Context, auditevent.SCIMEventInput) {}
func (d *userAdversarialDeps) UserHoldsSystemRoleBinding(ctx context.Context, st store.Store, u *store.User) (bool, error) {
	if d.holdsSysBindFn != nil {
		return d.holdsSysBindFn(ctx, st, u)
	}
	return false, nil
}
func (d *userAdversarialDeps) CheckLastSuperAdminTx(context.Context, store.Store, string) error {
	return d.lastSuperErr
}
func (d *userAdversarialDeps) CheckUserRemovalAdminLockoutTx(context.Context, store.Store, time.Time, string, bool) error {
	return d.adminLockErr
}
func (d *userAdversarialDeps) RevokeUserAccessTokensForUserTx(context.Context, store.Store, string) (int, error) {
	return 0, nil
}
func (d *userAdversarialDeps) DeleteUserRowCascadeTx(context.Context, store.Store, string, time.Time) ([]DesktopMemberLoss, error) {
	return nil, d.deleteCascade
}
func (d *userAdversarialDeps) RevokeDesktopGrantsForUserTx(context.Context, store.Store, string) ([]DesktopMemberLoss, error) {
	return nil, nil
}
func (d *userAdversarialDeps) NotifyDesktopMemberLosses(context.Context, []DesktopMemberLoss) {}
func (d *userAdversarialDeps) PublishConduitAuthzChanged(uid string) {
	d.conduitUsers = append(d.conduitUsers, uid)
}
func (d *userAdversarialDeps) AfterUserDeactivated(_ context.Context, uid string) {
	d.deactivatedUIDs = append(d.deactivatedUIDs, uid)
}
func (d *userAdversarialDeps) RevokeAgentDelegationGrantsForSuspendedUser(context.Context, string) {}
func (d *userAdversarialDeps) InvalidateProxyUserCache(...string)                                  {}

// TestHandleDeleteUserSafeDelete_FailSafeSuspendErrorsNeverClaimSuspended covers
// ADV-03: when DeleteUserRowCascadeTx is blocked and failSafeSuspendBlockedUser
// fails or refuses (transient DB error, concurrent privilege escalation,
// concurrent deletion in progress, or target vanished), the response must NEVER
// falsely claim "account has been suspended".
func TestHandleDeleteUserSafeDelete_FailSafeSuspendErrorsNeverClaimSuspended(t *testing.T) {
	baseUser := func() *store.User {
		return &store.User{
			ID:          "u-blocked",
			Email:       "blocked@example.com",
			DisplayName: "Blocked User",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Kind:        store.UserKindHuman,
		}
	}

	t.Run("transient DB error on fail-safe suspend returns 500 without claiming suspension", func(t *testing.T) {
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx:      func(_ context.Context, fn func(store.Store) error) error { return fn(st) },
			OnLockUserRow: func(context.Context, string, bool) error { return nil },
			OnGetUser:     func(context.Context, string) (*store.User, error) { return baseUser(), nil },
			OnUpdateUser:  func(context.Context, *store.User) error { return errors.New("transient db write error") },
		}
		h := NewSCIMHandlers(&userAdversarialDeps{
			st:            st,
			deleteCascade: ErrDeleteBlockedByAgents,
		})

		req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Users/u-blocked", nil)
		req.SetPathValue("id", "u-blocked")
		rec := httptest.NewRecorder()
		h.HandleDeleteUser(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "account has been suspended")
	})

	t.Run("concurrent privilege escalation during fail-safe suspend returns 403 without claiming suspension", func(t *testing.T) {
		var txCount atomic.Int32
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(_ context.Context, fn func(store.Store) error) error {
				txCount.Add(1)
				return fn(st)
			},
			OnLockUserRow: func(context.Context, string, bool) error { return nil },
			OnGetUser:     func(context.Context, string) (*store.User, error) { return baseUser(), nil },
		}
		h := NewSCIMHandlers(&userAdversarialDeps{
			st:            st,
			deleteCascade: ErrDeleteBlockedByProjectOwner,
			holdsSysBindFn: func(context.Context, store.Store, *store.User) (bool, error) {
				// Pre-check & tx #1 see non-privileged; tx #2 (fail-safe) sees escalated binding!
				return txCount.Load() >= 2, nil
			},
		})

		req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Users/u-blocked", nil)
		req.SetPathValue("id", "u-blocked")
		rec := httptest.NewRecorder()
		h.HandleDeleteUser(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "account has been suspended")
	})

	t.Run("concurrent deleting state during fail-safe suspend returns 409 deletion-in-progress without claiming suspension", func(t *testing.T) {
		var txCount atomic.Int32
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(_ context.Context, fn func(store.Store) error) error {
				txCount.Add(1)
				return fn(st)
			},
			OnLockUserRow: func(context.Context, string, bool) error { return nil },
			OnGetUser: func(context.Context, string) (*store.User, error) {
				u := baseUser()
				if txCount.Load() >= 2 {
					u.Status = store.UserStatusDeleting
				}
				return u, nil
			},
		}
		h := NewSCIMHandlers(&userAdversarialDeps{
			st:            st,
			deleteCascade: ErrDeleteBlockedByAgents,
		})

		req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Users/u-blocked", nil)
		req.SetPathValue("id", "u-blocked")
		rec := httptest.NewRecorder()
		h.HandleDeleteUser(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "deletion is already in progress")
		assert.NotContains(t, rec.Body.String(), "account has been suspended")
	})

	t.Run("target vanished before fail-safe suspend returns 404 without claiming suspension", func(t *testing.T) {
		var txCount atomic.Int32
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(_ context.Context, fn func(store.Store) error) error {
				txCount.Add(1)
				return fn(st)
			},
			OnLockUserRow: func(context.Context, string, bool) error {
				if txCount.Load() >= 2 {
					return store.ErrNotFound
				}
				return nil
			},
			OnGetUser: func(context.Context, string) (*store.User, error) { return baseUser(), nil },
		}
		h := NewSCIMHandlers(&userAdversarialDeps{
			st:            st,
			deleteCascade: ErrDeleteBlockedByAgents,
		})

		req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Users/u-blocked", nil)
		req.SetPathValue("id", "u-blocked")
		rec := httptest.NewRecorder()
		h.HandleDeleteUser(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "account has been suspended")
	})
}

// TestHandleListUsers_DeduplicatesAcrossPagesAndBatchesGetGroupsByIDs covers
// ADV-13: HandleListUsers deduplicates user IDs across pages and batches group
// resolution via GetGroupsByIDs (zero per-group GetGroup calls).
func TestHandleListUsers_DeduplicatesAcrossPagesAndBatchesGetGroupsByIDs(t *testing.T) {
	u1 := store.User{ID: "u-1", Email: "u1@example.com", DisplayName: "U1", Kind: store.UserKindHuman, Status: store.UserStatusActive, Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	u2 := store.User{ID: "u-2", Email: "u2@example.com", DisplayName: "U2", Kind: store.UserKindHuman, Status: store.UserStatusActive, Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	g1 := store.Group{ID: "g-1", Name: "Team One", Slug: "team-one", GroupType: store.GroupTypeExplicit}
	g2 := store.Group{ID: "g-2", Name: "Team Two", Slug: "team-two", GroupType: store.GroupTypeExplicit}

	var getGroupCalls atomic.Int32
	var getGroupsByIDsCalls atomic.Int32

	st := &hubstorefakes.HookStore{
		OnListUsers: func(_ context.Context, _ store.UserFilter, opts store.ListOptions) (*store.ListResult[store.User], error) {
			assert.True(t, opts.SkipTotalCount, "SCIM scan should set SkipTotalCount=true")
			if opts.Cursor == "" {
				return &store.ListResult[store.User]{Items: []store.User{u1}, NextCursor: "1"}, nil
			}
			// Simulate page drift returning u1 again alongside u2.
			return &store.ListResult[store.User]{Items: []store.User{u1, u2}}, nil
		},
		OnGetUserGroups: func(_ context.Context, userID string) ([]store.GroupMember, error) {
			if userID == u1.ID {
				return []store.GroupMember{
					{GroupID: g1.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID},
					{GroupID: g2.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID},
				}, nil
			}
			return []store.GroupMember{
				{GroupID: g2.ID, MemberType: store.GroupMemberTypeUser, MemberID: u2.ID},
			}, nil
		},
		OnGetGroup: func(_ context.Context, _ string) (*store.Group, error) {
			getGroupCalls.Add(1)
			return nil, errors.New("unexpected per-group GetGroup call; expected batched GetGroupsByIDs")
		},
		OnGetGroupsByIDs: func(_ context.Context, ids []string) ([]store.Group, error) {
			getGroupsByIDsCalls.Add(1)
			assert.ElementsMatch(t, []string{g1.ID, g2.ID}, ids)
			return []store.Group{g1, g2}, nil
		},
	}

	h := NewSCIMHandlers(&userAdversarialDeps{st: st})
	req := httptest.NewRequest(http.MethodGet, "/scim/v2/Users?count=50", nil)
	rec := httptest.NewRecorder()
	h.HandleListUsers(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp scim.ListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 2, resp.TotalResults, "duplicate user across pages must be deduplicated")
	assert.Len(t, resp.Resources, 2)
	assert.Equal(t, int32(0), getGroupCalls.Load(), "must not invoke N+1 GetGroup")
	assert.Equal(t, int32(1), getGroupsByIDsCalls.Load(), "must batch group lookup via single GetGroupsByIDs call")
}

type scimPatchHookStore struct {
	*hubstorefakes.HookStore
}

func (s *scimPatchHookStore) IncrementSessionGeneration(context.Context, string) error { return nil }
func (s *scimPatchHookStore) RevokeMCPOAuthForUser(context.Context, string, time.Time) (int, error) {
	return 0, nil
}
func (s *scimPatchHookStore) PurgeDelegateRepliesByOwner(context.Context, string) (int, error) {
	return 0, nil
}

// TestSCIMUserUpdate_DeactivateOnlyInvokesAfterUserDeactivated verifies that
// non-deactivating email sync calls PublishConduitAuthzChanged without
// invoking AfterUserDeactivated, while deactivation invokes AfterUserDeactivated.
func TestSCIMUserUpdate_DeactivateOnlyInvokesAfterUserDeactivated(t *testing.T) {
	stored := &store.User{
		ID:          "u-scim-sync",
		Email:       "old@example.com",
		DisplayName: "Sync User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
		SCIMManaged: true,
	}

	txStore := &scimPatchHookStore{
		HookStore: &hubstorefakes.HookStore{
			OnLockUserRow: func(context.Context, string, bool) error { return nil },
			OnGetUser: func(_ context.Context, id string) (*store.User, error) {
				if id != stored.ID {
					return nil, store.ErrNotFound
				}
				cp := *stored
				return &cp, nil
			},
			OnGetUserByEmail: func(_ context.Context, email string) (*store.User, error) {
				if email == stored.Email {
					cp := *stored
					return &cp, nil
				}
				return nil, store.ErrNotFound
			},
			OnUpdateUser: func(_ context.Context, u *store.User) error {
				cp := *u
				stored = &cp
				return nil
			},
			OnCreateMutationAudit: func(_ context.Context, _ *store.MutationAuditRecord) error { return nil },
		},
	}

	st := &scimPatchHookStore{
		HookStore: &hubstorefakes.HookStore{
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				return fn(txStore)
			},
			OnGetUser: func(_ context.Context, id string) (*store.User, error) {
				cp := *stored
				return &cp, nil
			},
			OnGetUserGroups: func(_ context.Context, _ string) ([]store.GroupMember, error) { return nil, nil },
		},
	}

	deps := &userAdversarialDeps{st: st}
	h := NewSCIMHandlers(deps)

	// (a) Non-deactivating email sync: PublishConduitAuthzChanged fires, AfterUserDeactivated does NOT.
	emailPatch := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"userName","value":"new@example.com"}]}`
	req := httptest.NewRequest(http.MethodPatch, "/scim/v2/Users/"+stored.ID, strings.NewReader(emailPatch))
	req.SetPathValue("id", stored.ID)
	req.Header.Set("Content-Type", "application/scim+json")
	rec := httptest.NewRecorder()
	h.HandlePatchUser(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{stored.ID}, deps.conduitUsers)
	assert.Empty(t, deps.deactivatedUIDs, "non-deactivating email sync must not trigger AfterUserDeactivated")

	// (b) Deactivation: AfterUserDeactivated fires.
	deps.conduitUsers = nil
	deactPatch := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":false}]}`
	req = httptest.NewRequest(http.MethodPatch, "/scim/v2/Users/"+stored.ID, strings.NewReader(deactPatch))
	req.SetPathValue("id", stored.ID)
	req.Header.Set("Content-Type", "application/scim+json")
	rec = httptest.NewRecorder()
	h.HandlePatchUser(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{stored.ID}, deps.deactivatedUIDs, "SCIM deactivation must trigger AfterUserDeactivated")
}
