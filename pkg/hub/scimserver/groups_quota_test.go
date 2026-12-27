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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type releasedSlot struct {
	groupID    string
	memberType string
	memberID   string
}

type quotaTestDeps struct {
	SCIMDeps
	st                store.Store
	limit             int
	existingReserved  map[string]bool
	reserved          []string
	released          []string
	releasedSlots     []releasedSlot
	failErr           error
	inTx              *atomic.Bool
	reservedInTx      bool
	transitiveUsers   []string
	lossEnqueued      []string
	pooledCacheAllCnt int
	conduitChangedCnt int
	auditEvents       []auditevent.SCIMEventInput
	closureHash       string
	recheckClosureErr error
}

func (d *quotaTestDeps) Store() store.Store                                          { return d.st }
func (d *quotaTestDeps) SCIMEnabled() bool                                           { return true }
func (d *quotaTestDeps) PublicURL() string                                           { return "https://hub.example.com" }
func (d *quotaTestDeps) Now() time.Time                                              { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
func (d *quotaTestDeps) ClientIP(*http.Request) string                               { return "198.51.100.1" }
func (d *quotaTestDeps) ApplyAuditActor(context.Context, *store.MutationAuditRecord) {}
func (d *quotaTestDeps) EmitSCIMAuditEvent(_ context.Context, ev auditevent.SCIMEventInput) {
	d.auditEvents = append(d.auditEvents, ev)
}
func (d *quotaTestDeps) GroupClosureAuthority(context.Context, store.Store, string) (string, error) {
	return d.closureHash, nil
}
func (d *quotaTestDeps) RecheckGroupClosureTx(context.Context, store.Store, string, string) error {
	return d.recheckClosureErr
}
func (d *quotaTestDeps) TransitiveGroupMemberUsersTx(context.Context, store.Store, string) ([]string, error) {
	return append([]string(nil), d.transitiveUsers...), nil
}
func (d *quotaTestDeps) RevokeDesktopGrantsOnGroupChangeTx(context.Context, store.Store, []string) ([]DesktopMemberLoss, error) {
	return nil, nil
}
func (d *quotaTestDeps) NotifyDesktopMemberLosses(context.Context, []DesktopMemberLoss) {}
func (d *quotaTestDeps) EnqueueGroupChangeLoss(_ context.Context, userIDs []string) {
	d.lossEnqueued = append(d.lossEnqueued, userIDs...)
}
func (d *quotaTestDeps) InvalidatePooledGroupCacheForUser(string)     {}
func (d *quotaTestDeps) InvalidatePooledGroupCacheAll()               { d.pooledCacheAllCnt++ }
func (d *quotaTestDeps) PublishConduitAuthzChanged(string)            { d.conduitChangedCnt++ }
func (d *quotaTestDeps) AfterUserDeactivated(context.Context, string) {}

func (d *quotaTestDeps) ReserveGroupMemberSlot(_ context.Context, _, _, memberID string) (bool, error) {
	if d.inTx != nil && d.inTx.Load() {
		d.reservedInTx = true
	}
	if d.existingReserved[memberID] {
		return false, nil
	}
	if d.limit > 0 && len(d.reserved) >= d.limit {
		return false, d.failErr
	}
	d.reserved = append(d.reserved, memberID)
	return true, nil
}

func (d *quotaTestDeps) ReleaseGroupMemberSlot(_ context.Context, groupID, memberType, memberID string) {
	d.released = append(d.released, memberID)
	d.releasedSlots = append(d.releasedSlots, releasedSlot{
		groupID:    groupID,
		memberType: memberType,
		memberID:   memberID,
	})
}

func TestHandleCreateGroup_QuotaExceededAndLockContentionRollback(t *testing.T) {
	u1 := &store.User{ID: "u-1", Email: "u1@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	u2 := &store.User{ID: "u-2", Email: "u2@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}

	st := &hubstorefakes.HookStore{
		OnGetUsersByIDs: func(_ context.Context, ids []string) (map[string]*store.User, error) {
			out := make(map[string]*store.User, len(ids))
			for _, id := range ids {
				switch id {
				case u1.ID:
					out[id] = u1
				case u2.ID:
					out[id] = u2
				}
			}
			return out, nil
		},
	}

	for _, tc := range []struct {
		name    string
		failErr error
	}{
		{name: "quota exceeded", failErr: ErrQuotaExceeded},
		{name: "quota lock contention", failErr: ErrQuotaLockContention},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := &quotaTestDeps{st: st, limit: 1, failErr: tc.failErr}
			h := NewSCIMHandlers(deps)

			body, err := json.Marshal(map[string]any{
				"schemas":     []string{scim.SchemaCoreGroup},
				"displayName": "Quota Group",
				"members": []map[string]any{
					{"value": u1.ID, "type": "User"},
					{"value": u2.ID, "type": "User"},
				},
			})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/scim/v2/Groups", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/scim+json")
			rec := httptest.NewRecorder()
			h.HandleCreateGroup(rec, req)

			assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
			assert.Equal(t, scim.ContentType, rec.Header().Get("Content-Type"))
			var errResp scim.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, "429", errResp.Status)
			assert.Equal(t, []string{u1.ID}, deps.reserved, "first member slot was reserved before limit hit")
			assert.Equal(t, []string{u1.ID}, deps.released, "already-reserved slot must be released on quota refusal")
		})
	}
}

// TestApplyGroupUpdate_ConcurrentMembershipChangeRetriesOutsideTx covers ADV-01
// and ADV-07: ReserveGroupMemberSlot must NEVER be called inside st.WithTx;
// when membership changes concurrently between pre-read and tx-read, the tx
// aborts, releases slots outside WithTx, and retries cleanly (locking the group
// row with LockGroupRow inside every tx attempt).
func TestApplyGroupUpdate_ConcurrentMembershipChangeRetriesOutsideTx(t *testing.T) {
	u1 := &store.User{ID: "u-1", Email: "u1@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	u2 := &store.User{ID: "u-2", Email: "u2@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	grp := &store.Group{ID: "g-1", Name: "Eng", Slug: "eng", GroupType: store.GroupTypeExplicit}

	t.Run("retries once outside WithTx and succeeds", func(t *testing.T) {
		var inTx atomic.Bool
		var txAttempts atomic.Int32
		var lockCalls atomic.Int32
		var added []string

		// Pre-read #1 sees u1 already in group so only u2 is pre-reserved.
		// Inside tx #1, u1 was concurrently removed -> tx sees empty group ->
		// needs slot for u1 (not in reservedSet) -> aborts & retries outside tx!
		// Attempt #2 pre-read sees empty group -> reserves u1 & u2 outside tx -> commits!
		var currentMembers []store.GroupMember
		currentMembers = []store.GroupMember{{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID, Role: store.GroupMemberRoleMember}}

		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				inTx.Store(true)
				defer inTx.Store(false)
				attempt := txAttempts.Add(1)
				if attempt == 1 {
					// Simulate concurrent removal of u1 right before tx reads members.
					currentMembers = nil
				}
				return fn(st)
			},
			OnLockGroupRow: func(_ context.Context, id string) error {
				assert.True(t, inTx.Load(), "LockGroupRow must run inside WithTx")
				assert.Equal(t, grp.ID, id)
				lockCalls.Add(1)
				return nil
			},
			OnGetGroup: func(_ context.Context, id string) (*store.Group, error) {
				if id == grp.ID {
					cp := *grp
					return &cp, nil
				}
				return nil, store.ErrNotFound
			},
			OnGetParentGroups: func(context.Context, string) ([]string, error) { return nil, nil },
			OnListRoleBindingsForPrincipals: func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
				return nil, nil
			},
			OnGetGroupMembers: func(_ context.Context, _ string) ([]store.GroupMember, error) {
				return append([]store.GroupMember(nil), currentMembers...), nil
			},
			OnGetUsersByIDs: func(_ context.Context, ids []string) (map[string]*store.User, error) {
				out := make(map[string]*store.User, len(ids))
				for _, id := range ids {
					switch id {
					case u1.ID:
						out[id] = u1
					case u2.ID:
						out[id] = u2
					}
				}
				return out, nil
			},
			OnUpdateGroup: func(_ context.Context, g *store.Group) error {
				*grp = *g
				return nil
			},
			OnAddGroupMember: func(_ context.Context, m *store.GroupMember) error {
				added = append(added, m.MemberID)
				currentMembers = append(currentMembers, *m)
				return nil
			},
			OnCreateMutationAudit: func(context.Context, *store.MutationAuditRecord) error { return nil },
		}

		deps := &quotaTestDeps{st: st, inTx: &inTx}
		h := NewSCIMHandlers(deps)

		body, err := json.Marshal(map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Eng",
			"members": []map[string]any{
				{"value": u1.ID, "type": "User"},
				{"value": u2.ID, "type": "User"},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPut, "/scim/v2/Groups/"+grp.ID, bytes.NewReader(body))
		req.SetPathValue("id", grp.ID)
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		h.HandleReplaceGroup(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, deps.reservedInTx, "ReserveGroupMemberSlot must NEVER be called inside WithTx")
		assert.Equal(t, int32(2), txAttempts.Load(), "should retry once after concurrent membership change")
		assert.Equal(t, int32(2), lockCalls.Load(), "LockGroupRow must be called on every tx attempt")
		assert.ElementsMatch(t, []string{u1.ID, u2.ID}, added)
		// Attempt 1 reserved u2 then released u2 before retrying; attempt 2 reserved u1 & u2.
		assert.Equal(t, []string{u2.ID}, deps.released, "aborted attempt 1 reservation must be released outside tx")
	})

	t.Run("persistent contention exhausts bounded retries and returns 409 mutability", func(t *testing.T) {
		var inTx atomic.Bool
		var txAttempts atomic.Int32
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				inTx.Store(true)
				defer inTx.Store(false)
				txAttempts.Add(1)
				return fn(st)
			},
			OnLockGroupRow: func(context.Context, string) error { return nil },
			OnGetGroup: func(_ context.Context, id string) (*store.Group, error) {
				cp := *grp
				return &cp, nil
			},
			OnGetParentGroups: func(context.Context, string) ([]string, error) { return nil, nil },
			OnListRoleBindingsForPrincipals: func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
				return nil, nil
			},
			OnGetGroupMembers: func(context.Context, string) ([]store.GroupMember, error) {
				if inTx.Load() {
					// Inside tx, always appear empty so u1 is missing from reservedSet!
					return nil, nil
				}
				// Outside tx, always appear to already contain u1 so preToAdd is empty!
				return []store.GroupMember{{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID, Role: store.GroupMemberRoleMember}}, nil
			},
			OnGetUsersByIDs: func(_ context.Context, ids []string) (map[string]*store.User, error) {
				return map[string]*store.User{u1.ID: u1}, nil
			},
			OnUpdateGroup: func(context.Context, *store.Group) error { return nil },
		}

		deps := &quotaTestDeps{st: st, inTx: &inTx}
		h := NewSCIMHandlers(deps)

		body, err := json.Marshal(map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Eng",
			"members":     []map[string]any{{"value": u1.ID, "type": "User"}},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPut, "/scim/v2/Groups/"+grp.ID, bytes.NewReader(body))
		req.SetPathValue("id", grp.ID)
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		h.HandleReplaceGroup(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var errResp scim.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, scim.ScimTypeMutability, errResp.ScimType)
		assert.Equal(t, int32(scimGroupUpdateMaxAttempts), txAttempts.Load())
		assert.False(t, deps.reservedInTx)
	})
}

// TestHandleDeleteGroup_TransitiveLossPooledCacheAndNonUserQuotaRelease covers
// ADV-05 and ADV-07: HandleDeleteGroup must acquire LockGroupRow inside WithTx,
// pass direct + transitive child-group user IDs to EnqueueGroupChangeLoss, call
// InvalidatePooledGroupCacheAll, and release quota slots for ALL deleted member
// types (user, agent, AND child group).
func TestHandleDeleteGroup_TransitiveLossPooledCacheAndNonUserQuotaRelease(t *testing.T) {
	parentGrp := &store.Group{ID: "g-parent", Name: "Parent", Slug: "parent", GroupType: store.GroupTypeExplicit}
	var inTx atomic.Bool
	var lockCalledInTx bool
	var transitiveCalledInTx bool

	var st *hubstorefakes.HookStore
	st = &hubstorefakes.HookStore{
		OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
			inTx.Store(true)
			defer inTx.Store(false)
			return fn(st)
		},
		OnLockGroupRow: func(_ context.Context, id string) error {
			if inTx.Load() && id == parentGrp.ID {
				lockCalledInTx = true
			}
			return nil
		},
		OnGetGroup: func(_ context.Context, id string) (*store.Group, error) {
			if id == parentGrp.ID {
				cp := *parentGrp
				return &cp, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetParentGroups: func(context.Context, string) ([]string, error) { return nil, nil },
		OnListRoleBindingsForPrincipals: func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
			return nil, nil
		},
		OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
			return nil, nil
		},
		OnGetGroupMembers: func(_ context.Context, id string) ([]store.GroupMember, error) {
			return []store.GroupMember{
				{GroupID: id, MemberType: store.GroupMemberTypeUser, MemberID: "u-direct", Role: store.GroupMemberRoleMember},
				{GroupID: id, MemberType: store.GroupMemberTypeAgent, MemberID: "agent-1", Role: store.GroupMemberRoleMember},
				{GroupID: id, MemberType: store.GroupMemberTypeGroup, MemberID: "g-child", Role: store.GroupMemberRoleMember},
			}, nil
		},
		OnDeleteGroup:         func(context.Context, string) error { return nil },
		OnCreateMutationAudit: func(context.Context, *store.MutationAuditRecord) error { return nil },
	}

	deps := &quotaTestDeps{
		st:              st,
		inTx:            &inTx,
		transitiveUsers: []string{"u-direct", "u-child-transitive"},
	}
	// Wrap TransitiveGroupMemberUsersTx check via a tiny wrapper verifying it runs inside tx.
	wrapped := &txCheckingDeleteDeps{quotaTestDeps: deps, onTransitive: func() {
		if inTx.Load() {
			transitiveCalledInTx = true
		}
	}}
	h := NewSCIMHandlers(wrapped)

	req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Groups/"+parentGrp.ID, nil)
	req.SetPathValue("id", parentGrp.ID)
	rec := httptest.NewRecorder()
	h.HandleDeleteGroup(rec, req)

	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.True(t, lockCalledInTx, "HandleDeleteGroup must call LockGroupRow inside WithTx")
	assert.True(t, transitiveCalledInTx, "HandleDeleteGroup must resolve transitive member users inside WithTx before delete")
	assert.ElementsMatch(t, []string{"u-direct", "u-child-transitive"}, deps.lossEnqueued)
	assert.Equal(t, 1, deps.pooledCacheAllCnt, "HandleDeleteGroup must call InvalidatePooledGroupCacheAll")
	assert.Equal(t, 1, deps.conduitChangedCnt)
	assert.ElementsMatch(t, []releasedSlot{
		{groupID: parentGrp.ID, memberType: store.GroupMemberTypeUser, memberID: "u-direct"},
		{groupID: parentGrp.ID, memberType: store.GroupMemberTypeAgent, memberID: "agent-1"},
		{groupID: parentGrp.ID, memberType: store.GroupMemberTypeGroup, memberID: "g-child"},
	}, deps.releasedSlots, "HandleDeleteGroup must release quota slots for user, agent, and child group members")
}

type txCheckingDeleteDeps struct {
	*quotaTestDeps
	onTransitive func()
}

func (d *txCheckingDeleteDeps) TransitiveGroupMemberUsersTx(ctx context.Context, tx store.Store, groupID string) ([]string, error) {
	if d.onTransitive != nil {
		d.onTransitive()
	}
	return d.quotaTestDeps.TransitiveGroupMemberUsersTx(ctx, tx, groupID)
}

// TestApplyGroupUpdate_ExistingReservationNotReleasedOnRetryOrConcurrentCommit
// covers ADV-R2-01: when QuotaService.Reserve returns (created=false, nil) for
// a slot already reserved by a concurrent request, neither happy-path skip nor
// retry/error rollback may release that caller's live reservation, while slots
// created by this request (created=true) are still released on rollback/skip.
func TestApplyGroupUpdate_ExistingReservationNotReleasedOnRetryOrConcurrentCommit(t *testing.T) {
	u1 := &store.User{ID: "u-1", Email: "u1@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	u2 := &store.User{ID: "u-2", Email: "u2@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	u3 := &store.User{ID: "u-3", Email: "u3@example.com", Kind: store.UserKindHuman, Status: store.UserStatusActive}
	grp := &store.Group{ID: "g-r2", Name: "Concurrent", Slug: "concurrent", GroupType: store.GroupTypeExplicit}

	usersByID := func(_ context.Context, ids []string) (map[string]*store.User, error) {
		out := make(map[string]*store.User, len(ids))
		for _, id := range ids {
			switch id {
			case u1.ID:
				out[id] = u1
			case u2.ID:
				out[id] = u2
			case u3.ID:
				out[id] = u3
			}
		}
		return out, nil
	}

	t.Run("concurrent commit skips already-added user without releasing existing reservation", func(t *testing.T) {
		var inTx atomic.Bool
		var currentMembers []store.GroupMember
		var added []string

		// Pre-read sees empty group, so Request B tries to reserve u1, u2, u3.
		// u1 is already reserved by concurrent Request A (created=false).
		// u2 and u3 get fresh reservations (created=true).
		// Before Request B enters WithTx, Request A commits BOTH u1 and u2, so
		// Request B only actually adds u3 in WithTx.
		// Post-commit cleanup must release u2 (created=true, not added) and must
		// NOT release u1 (created=false) or u3 (created=true, actually added).
		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				inTx.Store(true)
				defer inTx.Store(false)
				currentMembers = []store.GroupMember{
					{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID, Role: store.GroupMemberRoleMember},
					{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u2.ID, Role: store.GroupMemberRoleMember},
				}
				return fn(st)
			},
			OnLockGroupRow: func(context.Context, string) error { return nil },
			OnGetGroup: func(_ context.Context, id string) (*store.Group, error) {
				if id == grp.ID {
					cp := *grp
					return &cp, nil
				}
				return nil, store.ErrNotFound
			},
			OnGetParentGroups: func(context.Context, string) ([]string, error) { return nil, nil },
			OnListRoleBindingsForPrincipals: func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
				return nil, nil
			},
			OnGetGroupMembers: func(context.Context, string) ([]store.GroupMember, error) {
				return append([]store.GroupMember(nil), currentMembers...), nil
			},
			OnGetUsersByIDs: usersByID,
			OnUpdateGroup: func(_ context.Context, g *store.Group) error {
				*grp = *g
				return nil
			},
			OnAddGroupMember: func(_ context.Context, m *store.GroupMember) error {
				added = append(added, m.MemberID)
				currentMembers = append(currentMembers, *m)
				return nil
			},
			OnCreateMutationAudit: func(context.Context, *store.MutationAuditRecord) error { return nil },
		}

		deps := &quotaTestDeps{
			st:               st,
			inTx:             &inTx,
			existingReserved: map[string]bool{u1.ID: true},
		}
		h := NewSCIMHandlers(deps)

		body, err := json.Marshal(map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Concurrent",
			"members": []map[string]any{
				{"value": u1.ID, "type": "User"},
				{"value": u2.ID, "type": "User"},
				{"value": u3.ID, "type": "User"},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPut, "/scim/v2/Groups/"+grp.ID, bytes.NewReader(body))
		req.SetPathValue("id", grp.ID)
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		h.HandleReplaceGroup(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{u3.ID}, added)
		assert.Equal(t, []string{u2.ID}, deps.released, "only unused created=true slot (u2) may be released; existing reservation (u1) must remain intact")
		assert.NotContains(t, deps.released, u1.ID)
		assert.NotContains(t, deps.released, u3.ID)
	})

	t.Run("retry and hard error rollback only release newly created reservations", func(t *testing.T) {
		var inTx atomic.Bool
		var txAttempts atomic.Int32
		// Attempt 1 pre-read sees u3 already present so pre-reserves u1 (created=false)
		// and u2 (created=true). Inside tx #1, u3 was concurrently removed -> triggers
		// errRetryGroupMemberReservation -> rollback releases ONLY u2 (never u1).
		// Attempt 2 pre-read sees empty group -> reserves u1 (created=false),
		// u2 (created=true), u3 (created=true). Inside tx #2, RecheckGroupClosureTx
		// fails with ErrGroupClosureChanged -> rollback releases u2 and u3 (never u1).
		currentMembers := []store.GroupMember{
			{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u3.ID, Role: store.GroupMemberRoleMember},
		}

		var st *hubstorefakes.HookStore
		st = &hubstorefakes.HookStore{
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				inTx.Store(true)
				defer inTx.Store(false)
				if txAttempts.Add(1) == 1 {
					currentMembers = nil
				}
				return fn(st)
			},
			OnLockGroupRow: func(context.Context, string) error { return nil },
			OnGetGroup: func(_ context.Context, id string) (*store.Group, error) {
				if id == grp.ID {
					cp := *grp
					return &cp, nil
				}
				return nil, store.ErrNotFound
			},
			OnGetParentGroups: func(context.Context, string) ([]string, error) { return nil, nil },
			OnListRoleBindingsForPrincipals: func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
				return nil, nil
			},
			OnGetGroupMembers: func(context.Context, string) ([]store.GroupMember, error) {
				return append([]store.GroupMember(nil), currentMembers...), nil
			},
			OnGetUsersByIDs:       usersByID,
			OnUpdateGroup:         func(context.Context, *store.Group) error { return nil },
			OnAddGroupMember:      func(context.Context, *store.GroupMember) error { return nil },
			OnCreateMutationAudit: func(context.Context, *store.MutationAuditRecord) error { return nil },
		}

		deps := &quotaTestDeps{
			st:                st,
			inTx:              &inTx,
			existingReserved:  map[string]bool{u1.ID: true},
			recheckClosureErr: ErrGroupClosureChanged,
		}
		h := NewSCIMHandlers(deps)

		body, err := json.Marshal(map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Concurrent",
			"members": []map[string]any{
				{"value": u1.ID, "type": "User"},
				{"value": u2.ID, "type": "User"},
				{"value": u3.ID, "type": "User"},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPut, "/scim/v2/Groups/"+grp.ID, bytes.NewReader(body))
		req.SetPathValue("id", grp.ID)
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		h.HandleReplaceGroup(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Equal(t, int32(2), txAttempts.Load(), "attempt 1 retries outside tx; attempt 2 fails on closure recheck")
		assert.False(t, deps.reservedInTx)
		// Attempt 1 released u2; attempt 2 released u2 and u3; u1 was NEVER released.
		assert.Equal(t, []string{u2.ID, u2.ID, u3.ID}, deps.released)
		assert.NotContains(t, deps.released, u1.ID)
	})

	t.Run("create group rollback only releases newly created reservations", func(t *testing.T) {
		st := &hubstorefakes.HookStore{OnGetUsersByIDs: usersByID}
		deps := &quotaTestDeps{
			st:               st,
			limit:            1,
			failErr:          ErrQuotaExceeded,
			existingReserved: map[string]bool{u1.ID: true},
		}
		h := NewSCIMHandlers(deps)

		body, err := json.Marshal(map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Create Rollback",
			"members": []map[string]any{
				{"value": u1.ID, "type": "User"},
				{"value": u2.ID, "type": "User"},
				{"value": u3.ID, "type": "User"},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/scim/v2/Groups", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		h.HandleCreateGroup(rec, req)

		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Equal(t, []string{u2.ID}, deps.reserved, "only u2 consumed a fresh slot before u3 hit limit")
		assert.Equal(t, []string{u2.ID}, deps.released, "only created=true slot (u2) may be released; existing reservation (u1) must remain intact")
		assert.NotContains(t, deps.released, u1.ID)
	})
}
