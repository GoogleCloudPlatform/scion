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

package presence

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	trigpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/userpresence"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type publishedEvent struct {
	projectID string
	evt       PresenceEvent
}

type fakePresenceDeps struct {
	cs          *entadapter.CompositeStore
	allowRead   bool
	expEnabled  bool
	nowMu       sync.Mutex
	now         time.Time
	eventsMu    sync.Mutex
	events      []publishedEvent
	trigMu      sync.Mutex
	trigEvents  []trigpresence.BuiltEvent
	enqueueErr  error
	caller      principal.Identity
	writeUser   principal.UserIdentity
	readUser    principal.UserIdentity
	originCheck func(r *http.Request) (int, string, string)
}

func (d *fakePresenceDeps) Store() store.Store                 { return d.cs }
func (d *fakePresenceDeps) PresenceStore() store.PresenceStore { return d.cs.Presence() }
func (d *fakePresenceDeps) CheckProjectRead(_ context.Context, _ principal.Identity, _ *store.Project) bool {
	return d.allowRead
}
func (d *fakePresenceDeps) ExperimentEnabled(_ string) bool { return d.expEnabled }
func (d *fakePresenceDeps) CallerIdentity(_ context.Context) principal.Identity {
	return d.caller
}
func (d *fakePresenceDeps) RequireWriteSession(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if d.writeUser == nil {
		apierr.Forbidden(w)
		return nil, false
	}
	return d.writeUser, true
}
func (d *fakePresenceDeps) RequireHumanReadSession(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if d.readUser == nil {
		apierr.Forbidden(w)
		return nil, false
	}
	return d.readUser, true
}
func (d *fakePresenceDeps) ValidateWriteOriginAndContentType(r *http.Request) (int, string, string) {
	if d.originCheck != nil {
		return d.originCheck(r)
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return http.StatusForbidden, apierr.ErrCodeForbidden, "Cross-site requests are not permitted"
	}
	return 0, "", ""
}
func (d *fakePresenceDeps) PublishProjectPresence(projectID string, evt PresenceEvent) {
	d.eventsMu.Lock()
	defer d.eventsMu.Unlock()
	d.events = append(d.events, publishedEvent{projectID: projectID, evt: evt})
}
func (d *fakePresenceDeps) EnqueuePresenceTriggerEvent(_ context.Context, ev trigpresence.BuiltEvent) error {
	d.trigMu.Lock()
	defer d.trigMu.Unlock()
	if d.enqueueErr != nil {
		return d.enqueueErr
	}
	d.trigEvents = append(d.trigEvents, ev)
	return nil
}
func (d *fakePresenceDeps) takeTriggerEvents() []trigpresence.BuiltEvent {
	d.trigMu.Lock()
	defer d.trigMu.Unlock()
	out := append([]trigpresence.BuiltEvent(nil), d.trigEvents...)
	d.trigEvents = nil
	return out
}
func (d *fakePresenceDeps) Now() time.Time {
	d.nowMu.Lock()
	defer d.nowMu.Unlock()
	return d.now
}
func (d *fakePresenceDeps) setNow(t time.Time) {
	d.nowMu.Lock()
	defer d.nowMu.Unlock()
	d.now = t
}
func (d *fakePresenceDeps) takeEvents() []publishedEvent {
	d.eventsMu.Lock()
	defer d.eventsMu.Unlock()
	out := append([]publishedEvent(nil), d.events...)
	d.events = nil
	return out
}

func setupPresenceFixture(t *testing.T) (*fakePresenceDeps, *Service, *Handlers, string, string) {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "Presence Project",
		Slug: "presence-" + projID[:8],
	}))
	roleID := uuid.NewString()
	_, err := cs.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          roleID,
		Name:        store.ProjectRoleMember,
		ScopeType:   store.ScopeProject,
		Permissions: []string{"project.read"},
		System:      true,
	})
	require.NoError(t, err)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	_, err = cs.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: roleID,
		PrincipalType:    "user",
		PrincipalID:      userID,
		ScopeType:        store.ScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	uIdent := principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", store.UserRoleMember, "")
	deps := &fakePresenceDeps{
		cs:         cs,
		allowRead:  true,
		expEnabled: true,
		now:        time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		caller:     uIdent,
		writeUser:  uIdent,
		readUser:   uIdent,
	}
	svc := NewService(deps)
	handlers := NewHandlers(deps, svc)
	return deps, svc, handlers, projID, userID
}

func TestPresenceService_DoesNotUpdateUsersLastSeen(t *testing.T) {
	deps, svc, _, _, userID := setupPresenceFixture(t)
	ctx := context.Background()

	before, err := deps.cs.GetUser(ctx, userID)
	require.NoError(t, err)
	assert.True(t, before.LastSeen.IsZero())

	res, err := svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Equal(t, "active", res.State)

	after, err := deps.cs.GetUser(ctx, userID)
	require.NoError(t, err)
	assert.True(t, after.LastSeen.IsZero(), "presence heartbeats must never update users.last_seen (SEC-2, POL-5)")
}

func TestPresenceService_TwoReplicaHAAndSweep(t *testing.T) {
	depsA, svcA, _, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()

	// Replica B shares the same DB store.
	depsB := &fakePresenceDeps{
		cs:         depsA.cs,
		allowRead:  true,
		expEnabled: true,
		now:        depsA.Now(),
	}
	svcB := NewService(depsB)

	// Heartbeat lands on Replica A.
	res, err := svcA.UpsertLease(ctx, userID, "laptop-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Equal(t, "active", res.State)

	evtsA := depsA.takeEvents()
	require.Len(t, evtsA, 1)
	assert.Equal(t, projID, evtsA[0].projectID)
	assert.Equal(t, PresenceEvent{UserID: userID, State: store.PresenceStateActive}, evtsA[0].evt)

	// Snapshot read on Replica B immediately observes active.
	statesB, err := svcB.GetProjectStates(ctx, projID, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]State{userID: store.PresenceStateActive}, statesB)

	// Advance clock past ActiveLeaseTTL (150s) and sweep on Replica B.
	depsB.setNow(depsB.Now().Add(ActiveLeaseTTL + 10*time.Second))
	require.NoError(t, svcB.SweepOnce(ctx))

	evtsB := depsB.takeEvents()
	require.Len(t, evtsB, 1)
	assert.Equal(t, projID, evtsB[0].projectID)
	assert.Equal(t, PresenceEvent{UserID: userID, State: store.PresenceStateOffline}, evtsB[0].evt)

	// Second sweep emits nothing.
	require.NoError(t, svcB.SweepOnce(ctx))
	assert.Empty(t, depsB.takeEvents())
}

func TestPresenceService_DisableUserAndNotifyMemberRemoved(t *testing.T) {
	deps, svc, _, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()

	_, err := svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	_ = deps.takeEvents()

	// NotifyMemberRemoved emits offline to that project while user is active.
	require.NoError(t, svc.NotifyMemberRemoved(ctx, projID, userID))
	evts := deps.takeEvents()
	require.Len(t, evts, 1)
	assert.Equal(t, PresenceEvent{UserID: userID, State: store.PresenceStateOffline}, evts[0].evt)

	// DisableUser clears leases and emits offline.
	require.NoError(t, svc.DisableUser(ctx, userID))
	evts = deps.takeEvents()
	require.Len(t, evts, 1)
	assert.Equal(t, PresenceEvent{UserID: userID, State: store.PresenceStateOffline}, evts[0].evt)

	st, err := svc.GetUserState(ctx, userID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, st)
}

func TestPresenceHandlers_HardeningAndOptOut(t *testing.T) {
	deps, _, h, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()

	postJSON := func(path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		if strings.HasSuffix(path, "/offline") {
			h.HandleOffline(rec, req)
		} else {
			h.HandleUpsert(rec, req)
		}
		return rec
	}

	// 1. Experiment disabled -> 404.
	deps.expEnabled = false
	rec := postJSON("/api/v1/presence", `{"clientId":"c1","state":"active"}`, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	deps.expEnabled = true

	// 2. Non-JSON Content-Type -> 415.
	rec = postJSON("/api/v1/presence", `{"clientId":"c1","state":"active"}`, map[string]string{"Content-Type": "text/plain"})
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	// 3. Cross-site -> 403.
	rec = postJSON("/api/v1/presence", `{"clientId":"c1","state":"active"}`, map[string]string{"Sec-Fetch-Site": "cross-site"})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4. Unknown field rejected -> 400.
	rec = postJSON("/api/v1/presence", `{"clientId":"c1","state":"active","pageUrl":"/agents"}`, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. Body > 1024 bytes -> 413.
	oversized := `{"clientId":"c1","state":"` + strings.Repeat("a", 1200) + `"}`
	rec = postJSON("/api/v1/presence", oversized, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	// 6. Valid upsert -> 200 with Cache-Control: no-store, private.
	rec = postJSON("/api/v1/presence", `{"clientId":"c1","state":"active"}`, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store, private", rec.Header().Get("Cache-Control"))
	assert.JSONEq(t, `{"state":"active"}`, rec.Body.String())

	// 7. GET /api/v1/projects/{id}/presence returns Cache-Control: no-store, private.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projID+"/presence", nil)
	getRec := httptest.NewRecorder()
	h.HandleProjectPresence(getRec, getReq, projID)
	assert.Equal(t, http.StatusOK, getRec.Code)
	assert.Equal(t, "no-store, private", getRec.Header().Get("Cache-Control"))
	var snap struct {
		Presence map[string]string `json:"presence"`
	}
	require.NoError(t, json.NewDecoder(bytes.NewReader(getRec.Body.Bytes())).Decode(&snap))
	assert.Equal(t, map[string]string{userID: "active"}, snap.Presence)

	// 8. Opt-out user -> POST /api/v1/presence returns 200 {"state":"disabled"}.
	u, err := deps.cs.GetUser(ctx, userID)
	require.NoError(t, err)
	u.Preferences = &store.UserPreferences{
		Presence: &store.PresencePreference{Visibility: store.PresenceVisibilityHidden},
	}
	require.NoError(t, deps.cs.UpdateUser(ctx, u))
	rec = postJSON("/api/v1/presence", `{"clientId":"c2","state":"active"}`, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"state":"disabled"}`, rec.Body.String())

	// 9. Per-user rate limit throttles floods -> 429 with Retry-After.
	// Reset limiter and exhaust burst (10).
	h.limiter = NewUserRateLimiter(DefaultRateBurst, DefaultRateInterval)
	for i := 0; i < DefaultRateBurst; i++ {
		r := postJSON("/api/v1/presence", `{"clientId":"c2","state":"active"}`, nil)
		assert.Equal(t, http.StatusOK, r.Code)
	}
	throttled := postJSON("/api/v1/presence", `{"clientId":"c2","state":"active"}`, nil)
	assert.Equal(t, http.StatusTooManyRequests, throttled.Code)
	assert.NotEmpty(t, throttled.Header().Get("Retry-After"))
}

func TestPresenceService_SnapshotAndPublishOfflineToProjects(t *testing.T) {
	deps, svc, _, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()

	// Offline user -> empty snapshot.
	assert.Empty(t, svc.SnapshotActiveProjects(ctx, userID))

	// Active user -> returns active project IDs.
	_, err := svc.UpsertLease(ctx, userID, "tab-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	deps.takeEvents()

	projects := svc.SnapshotActiveProjects(ctx, userID)
	assert.Equal(t, []string{projID}, projects)

	// Publishing offline emits offline event on each snapshotted project.
	svc.PublishOfflineToProjects(userID, projects)
	evts := deps.takeEvents()
	require.Len(t, evts, 1)
	assert.Equal(t, projID, evts[0].projectID)
	assert.Equal(t, PresenceEvent{UserID: userID, State: store.PresenceStateOffline}, evts[0].evt)
}

func TestPresenceHandlers_HandleLegacyChatHardening(t *testing.T) {
	deps, _, h, _, _ := setupPresenceFixture(t)

	postLegacy := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/presence", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.HandleLegacyChat(rec, req)
		return rec
	}

	// Non-session caller -> 403.
	savedUser := deps.writeUser
	deps.writeUser = nil
	assert.Equal(t, http.StatusForbidden, postLegacy(nil).Code)
	deps.writeUser = savedUser

	// Non-JSON Content-Type -> 415.
	assert.Equal(t, http.StatusUnsupportedMediaType, postLegacy(map[string]string{"Content-Type": "text/plain"}).Code)

	// Cross-site -> 403.
	assert.Equal(t, http.StatusForbidden, postLegacy(map[string]string{"Sec-Fetch-Site": "cross-site"}).Code)

	// Valid session + JSON + same-origin -> 200 with Cache-Control: no-store, private.
	h.limiter = NewUserRateLimiter(DefaultRateBurst, DefaultRateInterval)
	okRec := postLegacy(nil)
	assert.Equal(t, http.StatusOK, okRec.Code)
	assert.Equal(t, "no-store, private", okRec.Header().Get("Cache-Control"))

	// Exhaust remaining burst (DefaultRateBurst - 1) then next request -> 429 with Retry-After.
	for i := 1; i < DefaultRateBurst; i++ {
		assert.Equal(t, http.StatusOK, postLegacy(nil).Code)
	}
	throttled := postLegacy(nil)
	assert.Equal(t, http.StatusTooManyRequests, throttled.Code)
	assert.NotEmpty(t, throttled.Header().Get("Retry-After"))
}

func TestPresenceService_TriggerHysteresis_OnlineAwayOfflineAndAntiFlap(t *testing.T) {
	deps, svc, _, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	deps.setNow(base)

	// 1. offline -> active emits user_presence.online (seq=1).
	_, err := svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	trigEvts := deps.takeTriggerEvents()
	require.Len(t, trigEvts, 1)
	assert.Equal(t, "user_presence.online", trigEvts[0].Type)
	assert.Equal(t, projID, trigEvts[0].ProjectID)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":1", trigEvts[0].DedupKey)
	assert.Equal(t, map[string]string{
		"user_id":        userID,
		"edge":           "online",
		"previous_state": "offline",
		"current_state":  "online",
	}, trigEvts[0].Attributes)

	// 2. Steady-state active heartbeat emits zero trigger events.
	deps.setNow(base.Add(60 * time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	// 3. active -> away schedules pending_offline_at = +10m; returning to active
	// before 10m cancels it with zero edges.
	deps.setNow(base.Add(90 * time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateAway, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	deps.setNow(base.Add(90*time.Second + 9*time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateAway, 1)
	require.NoError(t, err)
	require.NoError(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents(), "must not emit offline edge before 10m away hysteresis")

	deps.setNow(base.Add(90*time.Second + 9*time.Minute + 30*time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	deps.setNow(base.Add(90*time.Second + 11*time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	require.NoError(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents())

	// 4. Sustained away for 10m emits user_presence.offline (seq=2).
	tAway := base.Add(15 * time.Minute)
	deps.setNow(tAway)
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateAway, 1)
	require.NoError(t, err)
	for _, offset := range []time.Duration{4 * time.Minute, 8 * time.Minute} {
		deps.setNow(tAway.Add(offset))
		_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateAway, 1)
		require.NoError(t, err)
		require.NoError(t, svc.SweepOnce(ctx))
		assert.Empty(t, deps.takeTriggerEvents())
	}
	deps.setNow(tAway.Add(10 * time.Minute))
	require.NoError(t, svc.SweepOnce(ctx))
	trigEvts = deps.takeTriggerEvents()
	require.Len(t, trigEvts, 1)
	assert.Equal(t, "user_presence.offline", trigEvts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":2", trigEvts[0].DedupKey)

	// 5. Coming back active after offline edge fires user_presence.online (seq=3).
	tBack := tAway.Add(10*time.Minute + 10*time.Second)
	deps.setNow(tBack)
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	trigEvts = deps.takeTriggerEvents()
	require.Len(t, trigEvts, 1)
	assert.Equal(t, "user_presence.online", trigEvts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":3", trigEvts[0].DedupKey)

	// 6. active -> offline (ClearClient) uses 2m offline hysteresis.
	tOff := tBack.Add(30 * time.Second)
	deps.setNow(tOff)
	require.NoError(t, svc.ClearClient(ctx, userID, "browser-1"))
	deps.setNow(tOff.Add(119 * time.Second))
	require.NoError(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents(), "must not emit offline edge before 2m offline hysteresis")

	deps.setNow(tOff.Add(2 * time.Minute))
	require.NoError(t, svc.SweepOnce(ctx))
	trigEvts = deps.takeTriggerEvents()
	require.Len(t, trigEvts, 1)
	assert.Equal(t, "user_presence.offline", trigEvts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":4", trigEvts[0].DedupKey)

	// 7. 2m online cooldown after silent reset (opt-out/in flap).
	tFlap := tOff.Add(5 * time.Minute)
	deps.setNow(tFlap)
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	require.Len(t, deps.takeTriggerEvents(), 1) // seq=5 online

	deps.setNow(tFlap.Add(10 * time.Second))
	require.NoError(t, svc.ResetTriggerHysteresis(ctx, userID))
	assert.Empty(t, deps.takeTriggerEvents())

	deps.setNow(tFlap.Add(20 * time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents(), "online edge must be suppressed during 2m cooldown")

	deps.setNow(tFlap.Add(2 * time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	trigEvts = deps.takeTriggerEvents()
	require.Len(t, trigEvts, 1)
	assert.Equal(t, "user_presence.online", trigEvts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":6", trigEvts[0].DedupKey)
}

func TestPresenceService_TriggerSilenceForOptOutUsersOnlySuspendedAndFlagOff(t *testing.T) {
	deps, svc, _, _, userID := setupPresenceFixture(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	deps.setNow(base)

	// 1. Flag disabled (global Hub-admin disable switch) -> zero trigger events.
	deps.expEnabled = false
	_, err := svc.UpsertLease(ctx, userID, "c1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())
	deps.expEnabled = true

	// 2. users_only user -> active state visible to humans, zero trigger events.
	u, err := deps.cs.GetUser(ctx, userID)
	require.NoError(t, err)
	u.Preferences = &store.UserPreferences{
		Presence: &store.PresencePreference{Visibility: store.PresenceVisibilityUsersOnly},
	}
	require.NoError(t, deps.cs.UpdateUser(ctx, u))
	require.NoError(t, svc.ResetTriggerHysteresis(ctx, userID))

	deps.setNow(base.Add(3 * time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "c1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	// 3. Switch back to shared_projects -> online edge fires, then DisableUser
	// (opt-out/suspension) clears hysteresis silently with zero offline trigger.
	u.Preferences.Presence.Visibility = store.PresenceVisibilitySharedProjects
	require.NoError(t, deps.cs.UpdateUser(ctx, u))
	deps.setNow(base.Add(6 * time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "c1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	require.Len(t, deps.takeTriggerEvents(), 1)

	deps.setNow(base.Add(7 * time.Minute))
	require.NoError(t, svc.DisableUser(ctx, userID))
	assert.Empty(t, deps.takeTriggerEvents())

	deps.setNow(base.Add(20 * time.Minute))
	require.NoError(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents())

	// 4. SnapshotActiveProjects + PublishOfflineToProjects emits SSE only, zero trigger events.
	deps.setNow(base.Add(25 * time.Minute))
	_, err = svc.UpsertLease(ctx, userID, "c1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	_ = deps.takeTriggerEvents()
	_ = deps.takeEvents()

	projs := svc.SnapshotActiveProjects(ctx, userID)
	require.NotEmpty(t, projs)
	svc.PublishOfflineToProjects(userID, projs)
	assert.NotEmpty(t, deps.takeEvents())
	assert.Empty(t, deps.takeTriggerEvents())
}

func TestPresenceService_TriggerEnqueueFailureRetriesWithoutDroppingEdge(t *testing.T) {
	deps, svc, _, projID, userID := setupPresenceFixture(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	deps.setNow(base)

	// 1. Inject enqueue failure on online edge: UpsertLease must return the error
	// and leave debounced_online / edge_seq uncommitted so the next attempt delivers
	// the online edge with seq=1.
	deps.enqueueErr = assert.AnError
	_, err := svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.Error(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	// Clear fault and retry 10s later -> online edge delivered once with seq=1.
	deps.enqueueErr = nil
	deps.setNow(base.Add(10 * time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	evts := deps.takeTriggerEvents()
	require.Len(t, evts, 1)
	assert.Equal(t, "user_presence.online", evts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":1", evts[0].DedupKey)

	// Subsequent active heartbeat emits zero duplicates.
	deps.setNow(base.Add(30 * time.Second))
	_, err = svc.UpsertLease(ctx, userID, "browser-1", store.PresenceStateActive, 1)
	require.NoError(t, err)
	assert.Empty(t, deps.takeTriggerEvents())

	// 2. Go offline and advance past 2m offline hysteresis with enqueue fault:
	// SweepOnce must return the error and keep debounced_online=true / pending_offline_at
	// uncommitted so the next sweep delivers offline edge with seq=2.
	tOff := base.Add(1 * time.Minute)
	deps.setNow(tOff)
	require.NoError(t, svc.ClearClient(ctx, userID, "browser-1"))

	deps.enqueueErr = assert.AnError
	deps.setNow(tOff.Add(2 * time.Minute))
	require.Error(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents())

	// Clear fault and sweep again -> offline edge delivered once with seq=2.
	deps.enqueueErr = nil
	deps.setNow(tOff.Add(2*time.Minute + 30*time.Second))
	require.NoError(t, svc.SweepOnce(ctx))
	evts = deps.takeTriggerEvents()
	require.Len(t, evts, 1)
	assert.Equal(t, "user_presence.offline", evts[0].Type)
	assert.Equal(t, "user_presence:"+projID+":"+userID+":2", evts[0].DedupKey)

	// Subsequent sweep emits zero duplicates.
	deps.setNow(tOff.Add(3 * time.Minute))
	require.NoError(t, svc.SweepOnce(ctx))
	assert.Empty(t, deps.takeTriggerEvents())
}
