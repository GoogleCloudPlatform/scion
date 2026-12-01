//go:build !no_sqlite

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureTestLoginEmail is the synthetic user the real-store tests sign in as.
const fixtureTestLoginEmail = "testlogin-fixture@example.com"

// newRealStoreTestLogin returns a test-login WebServer backed by a migrated,
// seeded store (hub-members group and hub-viewer role exist).
func newRealStoreTestLogin(t *testing.T) (*WebServer, *UserTokenService, store.Store) {
	t.Helper()
	_, s := testServer(t)
	ws := NewWebServer(WebServerConfig{EnableTestLogin: true})
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	ws.SetStore(s)
	return ws, tokenSvc, s
}

func decodeTestLoginResponse(t *testing.T, rec *httptest.ResponseRecorder) TestLoginResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp TestLoginResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func testLoginAudits(t *testing.T, s store.Store) []*store.MutationAuditRecord {
	t.Helper()
	recs, _, err := s.ListMutationAudits(context.Background(), store.MutationAuditFilter{MutationType: testLoginMutationType})
	require.NoError(t, err)
	return recs
}

func allMutationAudits(t *testing.T, s store.Store) []*store.MutationAuditRecord {
	t.Helper()
	recs, _, err := s.ListMutationAudits(context.Background(), store.MutationAuditFilter{})
	require.NoError(t, err)
	return recs
}

// writeTrackingStore wraps a store and records every call to a write method
// the test-login path could reach (user row, hub grants, audit, and the
// transaction that holds them).
type writeTrackingStore struct {
	store.Store
	mu     sync.Mutex
	writes []string
}

func (w *writeTrackingStore) record(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, name)
}

func (w *writeTrackingStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	w.record("WithTx")
	return w.Store.WithTx(ctx, fn)
}

func (w *writeTrackingStore) CreateUser(ctx context.Context, u *store.User) error {
	w.record("CreateUser")
	return w.Store.CreateUser(ctx, u)
}

func (w *writeTrackingStore) UpdateUser(ctx context.Context, u *store.User) error {
	w.record("UpdateUser")
	return w.Store.UpdateUser(ctx, u)
}

func (w *writeTrackingStore) CreateMutationAudit(ctx context.Context, r *store.MutationAuditRecord) error {
	w.record("CreateMutationAudit")
	return w.Store.CreateMutationAudit(ctx, r)
}

func (w *writeTrackingStore) AddGroupMember(ctx context.Context, m *store.GroupMember) error {
	w.record("AddGroupMember")
	return w.Store.AddGroupMember(ctx, m)
}

func (w *writeTrackingStore) RemoveGroupMember(ctx context.Context, groupID, memberType, memberID string) error {
	w.record("RemoveGroupMember")
	return w.Store.RemoveGroupMember(ctx, groupID, memberType, memberID)
}

func (w *writeTrackingStore) CreateRoleBinding(ctx context.Context, rb *store.RoleBinding) (*store.RoleBinding, error) {
	w.record("CreateRoleBinding")
	return w.Store.CreateRoleBinding(ctx, rb)
}

func (w *writeTrackingStore) DeleteRoleBinding(ctx context.Context, id string) error {
	w.record("DeleteRoleBinding")
	return w.Store.DeleteRoleBinding(ctx, id)
}

// testLoginUserSnapshot is everything a refused createOnly call must leave
// untouched: the user row, its hub grants, and the audit table.
type testLoginUserSnapshot struct {
	User     *store.User
	Grants   hubRoleGrantState
	Bindings []*store.RoleBinding
	Audits   []*store.MutationAuditRecord
}

func snapshotTestLoginUser(t *testing.T, s store.Store, email string) testLoginUserSnapshot {
	t.Helper()
	ctx := context.Background()
	u, err := s.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
	require.NoError(t, err)
	return testLoginUserSnapshot{
		User:     u,
		Grants:   observeHubRoleGrants(t, s, u.ID),
		Bindings: bindings,
		Audits:   allMutationAudits(t, s),
	}
}

// AC: createOnly with an existing email returns 409 before any store write;
// the row (role, display name), its hub grants and the audit table are
// unchanged.
func TestHandleTestLogin_CreateOnlyExisting_ConflictBeforeAnyWrite(t *testing.T) {
	ws, svc, s := newRealStoreTestLogin(t)

	// Existing member with hub-members membership and one audit row.
	decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"member","displayName":"Fixture User"}`, ""))
	before := snapshotTestLoginUser(t, s, fixtureTestLoginEmail)
	require.Equal(t, hubRoleGrantState{InHubMembers: true}, before.Grants)
	require.Len(t, testLoginAudits(t, s), 1)

	tracker := &writeTrackingStore{Store: s}
	ws.SetStore(tracker)

	// A different role and display name: any write would be visible.
	rec := doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"viewer","displayName":"Changed","createOnly":true}`, "")
	assertTestLoginJSONError(t, rec, http.StatusConflict, ErrCodeConflict, "user already exists")

	assert.Empty(t, tracker.writes, "a refused createOnly call must not reach any store write")
	assert.Empty(t, rec.Result().Cookies(), "a refused call must not set a session")

	after := snapshotTestLoginUser(t, s, fixtureTestLoginEmail)
	assert.Equal(t, before, after, "user row, hub grants and audits must be unchanged")
	assert.Equal(t, store.UserRoleMember, after.User.Role)
	assert.Equal(t, "Fixture User", after.User.DisplayName)
}

// createOnly on a fresh email creates the user as usual.
func TestHandleTestLogin_CreateOnlyFresh_Creates(t *testing.T) {
	ws, svc, s := newRealStoreTestLogin(t)

	resp := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"viewer","createOnly":true}`, ""))
	assert.True(t, resp.Created)
	assert.Equal(t, store.UserRoleViewer, resp.User.Role)

	u, err := s.GetUserByEmail(context.Background(), fixtureTestLoginEmail)
	require.NoError(t, err)
	assert.Equal(t, resp.User.ID, u.ID)
	assert.Equal(t, hubRoleGrantState{HubViewerBindings: 1}, observeHubRoleGrants(t, s, u.ID))
	assert.Len(t, testLoginAudits(t, s), 1)
}

// AC: created is true on a fresh email and false on an existing one.
func TestHandleTestLogin_CreatedField(t *testing.T) {
	ws, svc, _ := newRealStoreTestLogin(t)
	body := `{"email":"` + fixtureTestLoginEmail + `","role":"member"}`

	first := decodeTestLoginResponse(t, doTestLogin(t, ws, svc, body, ""))
	assert.True(t, first.Created, "fresh email")

	second := decodeTestLoginResponse(t, doTestLogin(t, ws, svc, body, ""))
	assert.False(t, second.Created, "existing email")
	assert.Equal(t, first.User.ID, second.User.ID)
}

// AC: exactly one mutation_audits row per successful call, type test_login,
// carrying the uid and the old and new role (no old role on create).
func TestHandleTestLogin_AuditRowPerSuccessfulCall(t *testing.T) {
	ws, svc, s := newRealStoreTestLogin(t)

	created := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"member","displayName":"Fixture User"}`, ""))
	uid := created.User.ID

	audits := testLoginAudits(t, s)
	require.Len(t, audits, 1, "one audit row after the first call")
	a := audits[0]
	assert.Equal(t, testLoginMutationType, a.MutationType)
	assert.Equal(t, "user", a.TargetType)
	assert.Equal(t, uid, a.TargetID)
	assert.Empty(t, a.BeforeSummary, "no old role on create")
	assert.Equal(t, "system", a.ActorPrincipalKind)
	assert.Equal(t, testLoginAuditActorID, a.ActorPrincipalID)
	assert.Equal(t, testLoginAuditCredentialType, a.ActorCredentialType)
	assert.Empty(t, a.ActorCredentialID, "the challenge credential is recorded by type only")
	var after map[string]any
	require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &after))
	assert.Equal(t, store.UserRoleMember, after["role"])
	assert.Equal(t, true, after["created"])
	assert.NotContains(t, a.AfterSummary, fixtureTestLoginEmail, "no personal data in the audit summary")
	assert.NotContains(t, a.AfterSummary, "Fixture User", "no personal data in the audit summary")
	assert.ElementsMatch(t, []string{"role", "created"}, testLoginSummaryKeys(after))

	// Re-signing in as an existing user with a different requested role keeps
	// the stored role and records the preserved role in the audit row.
	second := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"admin"}`, ""))
	assert.False(t, second.Created)
	assert.Equal(t, store.UserRoleMember, second.User.Role, "existing user role must not be overwritten")
	audits = testLoginAudits(t, s)
	require.Len(t, audits, 2, "one audit row per successful call")
	var update *store.MutationAuditRecord
	for _, r := range audits {
		if r.ID != a.ID {
			update = r
		}
	}
	require.NotNil(t, update)
	assert.Equal(t, testLoginMutationType, update.MutationType)
	assert.Equal(t, uid, update.TargetID)
	var beforeSum, afterSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(update.BeforeSummary), &beforeSum))
	require.NoError(t, json.Unmarshal([]byte(update.AfterSummary), &afterSum))
	assert.Equal(t, store.UserRoleMember, beforeSum["role"], "old role")
	assert.Equal(t, store.UserRoleMember, afterSum["role"], "preserved role")
	assert.Equal(t, false, afterSum["created"])

	// Refused and invalid calls add no audit rows.
	assertTestLoginJSONError(t, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","createOnly":true}`, ""), http.StatusConflict, ErrCodeConflict, "user already exists")
	require.Equal(t, http.StatusBadRequest, doTestLogin(t, ws, svc,
		`{"email":"`+fixtureTestLoginEmail+`","role":"owner"}`, "").Code)
	assert.Len(t, testLoginAudits(t, s), 2, "failed calls must not write audit rows")
	assert.Len(t, allMutationAudits(t, s), 2, "test-login writes no other audit types")
}

// failingAuditStore fails CreateMutationAudit inside transactions, so the
// test can check that the user write rolls back with the audit.
type failingAuditStore struct {
	store.Store
}

func (f *failingAuditStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&failingAuditTx{Store: tx})
	})
}

type failingAuditTx struct {
	store.Store
}

func (f *failingAuditTx) CreateMutationAudit(context.Context, *store.MutationAuditRecord) error {
	return errors.New("injected audit failure")
}

// The audit is durable with the user write: if it cannot be written, the
// call fails and the user row is not created.
func TestHandleTestLogin_AuditFailureRollsBackUser(t *testing.T) {
	ws, svc, s := newRealStoreTestLogin(t)
	ws.SetStore(&failingAuditStore{Store: s})

	rec := doTestLogin(t, ws, svc, `{"email":"`+fixtureTestLoginEmail+`","role":"member"}`, "")
	assertTestLoginJSONError(t, rec, http.StatusInternalServerError, ErrCodeInternalError, "failed to create user")

	_, err := s.GetUserByEmail(context.Background(), fixtureTestLoginEmail)
	assert.ErrorIs(t, err, store.ErrNotFound, "user row must roll back with the failed audit")
	assert.Empty(t, testLoginAudits(t, s))
}

// tokenFragments returns the full token plus every 12-byte window of its
// payload and signature segments. The JWT header segment is skipped: it is
// the same for every token the service signs and carries no secret.
func tokenFragments(token string) []string {
	frags := []string{token}
	parts := strings.Split(token, ".")
	for i, p := range parts {
		if i == 0 && len(parts) == 3 {
			continue
		}
		const win = 12
		for j := 0; j+win <= len(p); j++ {
			frags = append(frags, p[j:j+win])
		}
	}
	return frags
}

func assertNoTokenFragment(t *testing.T, where, haystack string, tokens map[string]string) {
	t.Helper()
	for name, tok := range tokens {
		for _, frag := range tokenFragments(tok) {
			if strings.Contains(haystack, frag) {
				t.Errorf("%s contains a substring of the %s", where, name)
				break
			}
		}
	}
}

// AC: no token or token substring in the audit row, the logs, or any
// response field other than accessToken/refreshToken.
func TestHandleTestLogin_NoTokenInAuditLogsOrResponse(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ws, svc, s := newRealStoreTestLogin(t)

	challenge := testLoginAuthHeader(t, svc)
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/test-login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", challenge)
		rec := httptest.NewRecorder()
		ws.handleTestLogin(rec, req)
		return rec
	}

	tokens := map[string]string{"challenge token": strings.TrimPrefix(challenge, "Bearer ")}
	var bodies []string
	for i, body := range []string{
		`{"email":"` + fixtureTestLoginEmail + `","role":"member"}`, // create
		`{"email":"` + fixtureTestLoginEmail + `","role":"admin"}`,  // update
	} {
		rec := call(body)
		resp := decodeTestLoginResponse(t, rec)
		require.NotEmpty(t, resp.AccessToken)
		require.NotEmpty(t, resp.RefreshToken)
		tokens[fmt.Sprintf("access token %d", i)] = resp.AccessToken
		tokens[fmt.Sprintf("refresh token %d", i)] = resp.RefreshToken

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		delete(raw, "accessToken")
		delete(raw, "refreshToken")
		rest, err := json.Marshal(raw)
		require.NoError(t, err)
		bodies = append(bodies, string(rest))
	}
	// A refused call too.
	require.Equal(t, http.StatusConflict, call(`{"email":"`+fixtureTestLoginEmail+`","createOnly":true}`).Code)

	audits := testLoginAudits(t, s)
	require.Len(t, audits, 2)
	for _, a := range audits {
		raw, err := json.Marshal(a)
		require.NoError(t, err)
		assertNoTokenFragment(t, "audit row", string(raw), tokens)
	}
	for _, b := range bodies {
		assertNoTokenFragment(t, "response (other fields)", b, tokens)
	}
	assertNoTokenFragment(t, "logs", logs.String(), tokens)
}

// racingCreateStore simulates a concurrent test-login that creates the same
// email between this call's lookup and its transaction: WithTx first
// inserts the competing user through the base store, so the in-transaction
// CreateUser hits the real unique constraint.
type racingCreateStore struct {
	store.Store
	competitor *store.User
	raced      bool
	raceErr    error // error inserting the competitor, if any
}

func (r *racingCreateStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	if !r.raced {
		r.raced = true
		if err := r.CreateUser(ctx, r.competitor); err != nil {
			r.raceErr = err
			return err
		}
	}
	return r.Store.WithTx(ctx, fn)
}

func TestHandleTestLogin_ConcurrentCreateRace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		createOnly bool
		status     int
		code       string
		message    string
	}{
		{"createOnly returns 409", true, http.StatusConflict, ErrCodeConflict, "user already exists"},
		{"without createOnly returns 500", false, http.StatusInternalServerError, ErrCodeInternalError, "failed to create user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, svc, s := newRealStoreTestLogin(t)
			competitor := &store.User{
				ID:          tid("competing-user"),
				Email:       fixtureTestLoginEmail,
				DisplayName: "Competitor",
				Role:        store.UserRoleViewer,
				Status:      store.UserStatusActive,
				Created:     time.Now().Add(-time.Minute).UTC().Truncate(time.Second),
			}
			racer := &racingCreateStore{Store: s, competitor: competitor}
			ws.SetStore(racer)

			rec := doTestLogin(t, ws, svc, fmt.Sprintf(
				`{"email":%q,"role":"admin","displayName":"Mine","createOnly":%t}`, fixtureTestLoginEmail, tc.createOnly), "")
			require.True(t, racer.raced, "the competing insert must have run")
			require.NoError(t, racer.raceErr, "the competing insert must succeed so the handler's insert is the one that conflicts")
			assertTestLoginJSONError(t, rec, tc.status, tc.code, tc.message)
			assert.Empty(t, rec.Result().Cookies(), "no session on a failed call")
			assert.Empty(t, testLoginAudits(t, s), "no test_login audit row on a failed call")

			got, err := s.GetUserByEmail(context.Background(), fixtureTestLoginEmail)
			require.NoError(t, err)
			assert.Equal(t, competitor.ID, got.ID, "competing row is the one stored")
			assert.Equal(t, store.UserRoleViewer, got.Role, "competing row role unchanged")
			assert.Equal(t, "Competitor", got.DisplayName, "competing row display name unchanged")
		})
	}
}

// AC (e), completed by Phase 2a (ptone/scion#4240): the hook refuses a
// test-fixture row before any write and refuses nothing else, so signing in
// as an existing ordinary user of any role still works.
func TestHandleTestLogin_FixtureRefusal(t *testing.T) {
	for _, u := range []*store.User{
		{},
		{ID: "u1", Email: "a@example.com", Role: store.UserRoleAdmin, Status: store.UserStatusActive},
		{ID: "u2", Email: "b@example.com", Role: store.UserRoleViewer, Status: "suspended"},
		{ID: "u3", Email: "c@example.com", Role: store.UserRoleMember, Kind: store.UserKindHuman},
	} {
		assert.False(t, testLoginRefusesUser(u), "an ordinary user is not refused")
	}
	assert.True(t, testLoginRefusesUser(&store.User{Kind: store.UserKindTestFixture}))

	ws, svc, s := newRealStoreTestLogin(t)
	for _, role := range []string{store.UserRoleViewer, store.UserRoleMember, store.UserRoleAdmin} {
		email := role + "-" + fixtureTestLoginEmail
		resp := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
			`{"email":"`+email+`","role":"`+role+`"}`, ""))
		assert.True(t, resp.Created)
		assert.Equal(t, role, resp.User.Role)

		again := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
			`{"email":"`+email+`","role":"member"}`, ""))
		assert.False(t, again.Created)
		assert.Equal(t, role, again.User.Role, "existing ordinary user keeps stored role")
	}

	// A real test-fixture row: refused before any write, with no audit row.
	fixture := tiStoreFixture(t, s, generateID(), time.Now().Add(time.Hour))
	auditsBefore := len(testLoginAudits(t, s))
	rec := doTestLogin(t, ws, svc, `{"email":"`+fixture.Email+`","role":"admin"}`, "")
	assertTestLoginJSONError(t, rec, http.StatusForbidden, ErrCodeForbidden, "test-login cannot sign in as this user")
	assert.Empty(t, rec.Result().Cookies())
	assert.Len(t, testLoginAudits(t, s), auditsBefore, "no test_login audit row for a refused call")
	got, err := s.GetUser(context.Background(), fixture.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, got.Role, "the fixture's role is unchanged")
}

func testLoginSummaryKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// Existing users keep their stored role, super-admin binding, and hub grants
// across both downgrade (including omitted role defaulting to member) and
// escalation attempts; newly created users still receive the requested role.
func TestHandleTestLogin_ExistingUserPreservesRoleAndGrants(t *testing.T) {
	ws, svc, s := newRealStoreTestLogin(t)
	ctx := context.Background()

	// Create an admin user.
	const adminEmail = "existing-admin@example.com"
	createdAdmin := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+adminEmail+`","role":"admin","displayName":"Existing Admin"}`, ""))
	require.True(t, createdAdmin.Created)
	require.Equal(t, store.UserRoleAdmin, createdAdmin.User.Role)
	assertAdminGrants(t, s, adminEmail)

	// Downgrade attempts (explicit member and omitted role defaulting to member)
	// must keep the stored admin role and super-admin binding intact.
	for _, body := range []string{
		`{"email":"` + adminEmail + `","role":"member"}`,
		`{"email":"` + adminEmail + `"}`,
		`{"email":"` + adminEmail + `","role":"viewer"}`,
	} {
		resp := decodeTestLoginResponse(t, doTestLogin(t, ws, svc, body, ""))
		assert.False(t, resp.Created)
		assert.Equal(t, store.UserRoleAdmin, resp.User.Role)

		u, err := s.GetUserByEmail(ctx, adminEmail)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleAdmin, u.Role)
		assertAdminGrants(t, s, adminEmail)
	}

	// Create a member user and attempt escalation to admin.
	const memberEmail = "existing-member@example.com"
	createdMember := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+memberEmail+`","role":"member","displayName":"Existing Member"}`, ""))
	require.True(t, createdMember.Created)
	require.Equal(t, store.UserRoleMember, createdMember.User.Role)
	require.Equal(t, hubRoleGrantState{InHubMembers: true}, observeHubRoleGrants(t, s, createdMember.User.ID))

	escalate := decodeTestLoginResponse(t, doTestLogin(t, ws, svc,
		`{"email":"`+memberEmail+`","role":"admin"}`, ""))
	assert.False(t, escalate.Created)
	assert.Equal(t, store.UserRoleMember, escalate.User.Role)

	u, err := s.GetUserByEmail(ctx, memberEmail)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, u.Role)
	assert.Equal(t, hubRoleGrantState{InHubMembers: true}, observeHubRoleGrants(t, s, u.ID))

	// Member must not have gained a super-admin role binding.
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings, "member escalation attempt must not create role bindings")
}
