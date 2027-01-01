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

package desktops

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type callerCtxKey struct{}

type testDeps struct {
	mu                  sync.RWMutex
	st                  store.Store
	globalEnabled       bool
	budgetEnabled       bool
	ledger              *brokerbudget.Ledger
	adapter             BrokerAdapter
	authzProjectAccess  func(w http.ResponseWriter, r *http.Request, project *store.Project, mutate bool) bool
	isEffectiveMember   func(ctx context.Context, userID, projectID string) (bool, error)
	hasContinuousMember func(ctx context.Context, userID, projectID string, since time.Time) (bool, error)
	deniedPrincipals    sync.Map // principal id -> struct{}: simulated project access loss
}

func (d *testDeps) denyProjectAccess(principalID string) {
	d.deniedPrincipals.Store(principalID, struct{}{})
}

func (d *testDeps) allowProjectAccess(principalID string) {
	d.deniedPrincipals.Delete(principalID)
}

func (d *testDeps) ProjectAccessAllowed(ctx context.Context, project *store.Project) bool {
	c, ok := ctx.Value(callerCtxKey{}).(Caller)
	if !ok {
		return false
	}
	_, denied := d.deniedPrincipals.Load(c.PrincipalID)
	return !denied
}

func (d *testDeps) IsEffectiveProjectMember(ctx context.Context, userID, projectID string) (bool, error) {
	return d.IsEffectiveProjectMemberInStore(ctx, d.Store(), userID, projectID)
}

func (d *testDeps) IsEffectiveProjectMemberInStore(ctx context.Context, _ store.Store, userID, projectID string) (bool, error) {
	if d.isEffectiveMember != nil {
		return d.isEffectiveMember(ctx, userID, projectID)
	}
	_, denied := d.deniedPrincipals.Load(userID)
	return !denied, nil
}

func (d *testDeps) HasContinuousProjectMembership(ctx context.Context, userID, projectID string, since time.Time) (bool, error) {
	return d.HasContinuousProjectMembershipInStore(ctx, d.Store(), userID, projectID, since)
}

func (d *testDeps) HasContinuousProjectMembershipInStore(ctx context.Context, st store.Store, userID, projectID string, since time.Time) (bool, error) {
	if d.hasContinuousMember != nil {
		return d.hasContinuousMember(ctx, userID, projectID, since)
	}
	return d.IsEffectiveProjectMemberInStore(ctx, st, userID, projectID)
}

func (d *testDeps) IsDevUser(string) bool { return false }

func (d *testDeps) Store() store.Store {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.st
}
func (d *testDeps) setStore(st store.Store) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.st = st
}
func (d *testDeps) Now() time.Time { return time.Now().UTC() }
func (d *testDeps) GlobalDesktopsExperimentEnabled() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.globalEnabled
}
func (d *testDeps) setGlobalEnabled(v bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.globalEnabled = v
}
func (d *testDeps) BudgetLedger() *brokerbudget.Ledger {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.ledger
}
func (d *testDeps) DesktopBudgetAdmissionEnabled() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.budgetEnabled
}
func (d *testDeps) setBudget(ledger *brokerbudget.Ledger, enabled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ledger, d.budgetEnabled = ledger, enabled
}
func (d *testDeps) CallerIdentity(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerCtxKey{}).(Caller)
	return c, ok
}
func (d *testDeps) AuthorizeProjectAccess(w http.ResponseWriter, r *http.Request, project *store.Project, mutate bool) bool {
	if d.authzProjectAccess != nil {
		return d.authzProjectAccess(w, r, project, mutate)
	}
	if !d.ProjectAccessAllowed(r.Context(), project) {
		writeErr(w, http.StatusForbidden, "forbidden", "project access denied")
		return false
	}
	return true
}
func (d *testDeps) CheckOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return strings.Contains(origin, r.Host)
}
func (d *testDeps) BrokerAdapter() BrokerAdapter {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.adapter
}
func (d *testDeps) setAdapter(a BrokerAdapter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.adapter = a
}

// testPrincipalStore wraps store.Store so legacy component tests that use
// short non-UUID principal IDs ("o1", "op-1", "agent-qa") can still exercise
// verifyParticipantEligible while valid UUIDs pass straight through to SQLite.
type testPrincipalStore struct {
	store.Store
	mu     sync.RWMutex
	users  map[string]*store.User
	agents map[string]*store.Agent
}

func (s *testPrincipalStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	s.mu.RLock()
	u, ok := s.users[id]
	s.mu.RUnlock()
	if ok {
		cp := *u
		return &cp, nil
	}
	return s.Store.GetUser(ctx, id)
}

func (s *testPrincipalStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	s.mu.RLock()
	a, ok := s.agents[id]
	s.mu.RUnlock()
	if ok {
		cp := *a
		return &cp, nil
	}
	return s.Store.GetAgent(ctx, id)
}

type txPrincipalStore struct {
	store.Store
	parent *testPrincipalStore
}

func (s *txPrincipalStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	s.parent.mu.RLock()
	u, ok := s.parent.users[id]
	s.parent.mu.RUnlock()
	if ok {
		cp := *u
		return &cp, nil
	}
	return s.Store.GetUser(ctx, id)
}

func (s *txPrincipalStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	s.parent.mu.RLock()
	a, ok := s.parent.agents[id]
	s.parent.mu.RUnlock()
	if ok {
		cp := *a
		return &cp, nil
	}
	return s.Store.GetAgent(ctx, id)
}

func (s *testPrincipalStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return s.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&txPrincipalStore{Store: tx, parent: s})
	})
}

type testEnv struct {
	client  *ent.Client
	st      store.Store
	pstore  *testPrincipalStore
	deps    *testDeps
	handler *Handlers
	adapter *LocalBrokerAdapter
	srv     *httptest.Server
}

func newComponentEnv(t *testing.T, globalEnabled bool) *testEnv {
	t.Helper()
	client := enttest.NewClient(t)
	rawSt := entadapter.NewCompositeStore(client)
	pstore := &testPrincipalStore{
		Store:  rawSt,
		users:  map[string]*store.User{},
		agents: map[string]*store.Agent{},
	}
	adapter := NewLocalBrokerAdapter()
	deps := &testDeps{
		st:            pstore,
		globalEnabled: globalEnabled,
		adapter:       adapter,
	}
	h := NewHandlers(deps)

	mux := http.NewServeMux()
	withHeaderCaller := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			pid := r.Header.Get("X-Test-Principal-ID")
			pkind := r.Header.Get("X-Test-Principal-Kind")
			if pid != "" {
				if pkind == "" {
					pkind = store.DesktopPrincipalHuman
				}
				ctx := context.WithValue(r.Context(), callerCtxKey{}, Caller{
					PrincipalID:   pid,
					PrincipalKind: pkind,
					IsAdmin:       r.Header.Get("X-Test-Is-Admin") == "true",
				})
				r = r.WithContext(ctx)
			}
			next(w, r)
		}
	}
	mux.HandleFunc("/api/v1/projects/", withHeaderCaller(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) == 2 && parts[1] == "desktops" {
			h.HandleProjectDesktops(w, r, parts[0])
			return
		}
		http.NotFound(w, r)
	}))
	mux.HandleFunc("/api/v1/desktops/", withHeaderCaller(h.HandleDesktopByID))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &testEnv{
		client:  client,
		st:      pstore,
		pstore:  pstore,
		deps:    deps,
		handler: h,
		adapter: adapter,
		srv:     srv,
	}
}

func (e *testEnv) seedProject(t *testing.T, slug string, labels map[string]string) *store.Project {
	t.Helper()
	p := &store.Project{
		ID:     uuid.NewString(),
		Name:   slug,
		Slug:   slug,
		Labels: labels,
	}
	require.NoError(t, e.st.CreateProject(context.Background(), p))
	return p
}

func (e *testEnv) seedUser(t *testing.T, id string) *store.User {
	t.Helper()
	if existing, err := e.st.GetUser(context.Background(), id); err == nil {
		return existing
	}
	u := &store.User{
		ID:          id,
		Email:       id + "-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: id,
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	if _, err := uuid.Parse(id); err == nil {
		require.NoError(t, e.st.CreateUser(context.Background(), u))
		return u
	}
	e.pstore.mu.Lock()
	e.pstore.users[id] = u
	e.pstore.mu.Unlock()
	return u
}

func (e *testEnv) seedAgent(t *testing.T, projectID, id string) *store.Agent {
	t.Helper()
	if existing, err := e.st.GetAgent(context.Background(), id); err == nil {
		return existing
	}
	ag := &store.Agent{
		ID:        id,
		Slug:      id + "-" + uuid.NewString()[:8],
		Name:      id,
		ProjectID: projectID,
		Phase:     "running",
	}
	if _, err := uuid.Parse(id); err == nil {
		require.NoError(t, e.st.CreateAgent(context.Background(), ag))
		return ag
	}
	e.pstore.mu.Lock()
	e.pstore.agents[id] = ag
	e.pstore.mu.Unlock()
	return ag
}

func (e *testEnv) seedBroker(t *testing.T, projectID, name string, supported, enabled []string, maxDesktops int) (*store.RuntimeBroker, *desktop.BrokerDesktopManager) {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   name,
		Slug:   name + "-" + uuid.NewString()[:8],
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: supported,
			EnabledWorkloads:   enabled,
		},
	}
	require.NoError(t, e.st.CreateRuntimeBroker(context.Background(), b))
	require.NoError(t, e.st.AddProjectProvider(context.Background(), &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   b.ID,
		BrokerName: b.Name,
		Status:     store.BrokerStatusOnline,
	}))
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           b.ID,
		TargetID:           "linux:" + b.ID,
		SupportedWorkloads: supported,
		EnabledWorkloads:   enabled,
		MaxDesktops:        maxDesktops,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	e.adapter.RegisterBroker(b.ID, mgr)
	return b, mgr
}

func (e *testEnv) doJSON(t *testing.T, method, path, principalID, principalKind string, body any) *http.Response {
	t.Helper()
	if method == http.MethodPost && strings.HasPrefix(path, "/api/v1/projects/") && strings.HasSuffix(path, "/desktops") && principalID != "" && (principalKind == "" || principalKind == store.DesktopPrincipalHuman) {
		e.seedUser(t, principalID)
	}
	// A deliberate managed create always carries a fresh client request ID;
	// tests exercising a missing, reused or changed ID send it explicitly.
	if cr, ok := body.(CreateDesktopRequest); ok && cr.RequestID == "" {
		cr.RequestID = uuid.NewString()
		body = cr
	}
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, e.srv.URL+path, &buf)
	require.NoError(t, err)
	if principalID != "" {
		req.Header.Set("X-Test-Principal-ID", principalID)
	}
	if principalKind != "" {
		req.Header.Set("X-Test-Principal-Kind", principalKind)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func dialAuthenticatedStream(t *testing.T, srvURL, desktopID, principalID, principalKind string) (*websocket.Conn, []byte) {
	t.Helper()
	ws, frame, _ := dialCorrelatedStream(t, srvURL, desktopID, principalID, principalKind)
	return ws, frame
}

func dialCorrelatedStream(t *testing.T, srvURL, desktopID, principalID, principalKind string) (*websocket.Conn, []byte, desktop.ObservationMarker) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	hdr := http.Header{}
	hdr.Set("X-Test-Principal-ID", principalID)
	hdr.Set("X-Test-Principal-Kind", principalKind)
	hdr.Set(desktop.ObservationMarkerHeader, "1")
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.NoError(t, err, "ws dial failed (resp=%v)", resp)
	t.Cleanup(func() { _ = ws.Close() })

	// Complete RFB 3.8 handshake.
	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage() // security types
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(t, err)

	frame, marker := readStreamFrameAndMarker(t, ws)
	return ws, frame, marker
}

func readStreamFrameAndMarker(t *testing.T, ws *websocket.Conn) ([]byte, desktop.ObservationMarker) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	var frame []byte
	var sawBinary bool
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt == websocket.BinaryMessage {
			frame = data
			sawBinary = true
			continue
		}
		require.Equal(t, websocket.TextMessage, mt)
		require.True(t, sawBinary, "expected at least one binary frame before observation marker")
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m))
		require.Equal(t, desktop.ObservationMarkerMessageType, m.Type)
		return frame, m
	}
}

func ackStreamMarker(t *testing.T, env *testEnv, desktopID, principalID, principalKind string, m desktop.ObservationMarker) *http.Response {
	t.Helper()
	return env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+desktopID+"/control/ack-observation", principalID, principalKind, AckObservationRequest{
		ConnectionID:      m.ConnectionID,
		CorrelationToken:  m.CorrelationToken,
		ObservationSeq:    m.ObservationSeq,
		SessionGeneration: m.SessionGeneration,
		ControlGeneration: m.ControlGeneration,
		Width:             m.Width,
		Height:            m.Height,
	})
}

func TestComponent_ExperimentGating_AndSeparateProjectEligibility(t *testing.T) {
	// 1. Hub-wide hub.desktops OFF: even an opted-in project fails closed (404).
	envOff := newComponentEnv(t, false)
	optedInOff := envOff.seedProject(t, "opted-in-while-hub-off", map[string]string{ProjectExperimentOptInLabel: "true"})
	envOff.seedBroker(t, optedInOff.ID, "desktop-broker-off", []string{"desktops"}, []string{"desktops"}, 2)

	resp := envOff.doJSON(t, http.MethodPost, "/api/v1/projects/"+optedInOff.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Blocked"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "hub.desktops off must fail closed even on eligible project")
	_ = resp.Body.Close()

	// 2. Hub-wide hub.desktops ON: enforce project eligibility SEPARATELY (D1).
	envOn := newComponentEnv(t, true)
	nonEligibleProj := envOn.seedProject(t, "non-eligible-proj", nil)
	envOn.seedBroker(t, nonEligibleProj.ID, "desktop-broker-non-elig", []string{"desktops"}, []string{"desktops"}, 2)

	eligibleProj := envOn.seedProject(t, "eligible-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	envOn.seedBroker(t, eligibleProj.ID, "desktop-broker-elig", []string{"desktops"}, []string{"desktops"}, 2)

	// Explicit negative project test: Hub-wide hub.desktops is ON, yet a
	// non-eligible project is STILL rejected with 403!
	resp = envOn.doJSON(t, http.MethodGet, "/api/v1/projects/"+nonEligibleProj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "non-eligible project must be rejected even when hub.desktops is on Hub-wide")
	_ = resp.Body.Close()

	resp = envOn.doJSON(t, http.MethodPost, "/api/v1/projects/"+nonEligibleProj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Blocked Non-Eligible"})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	// Eligible project succeeds when Hub-wide hub.desktops is ON.
	resp = envOn.doJSON(t, http.MethodPost, "/api/v1/projects/"+eligibleProj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Linux Desk"})
	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
}

func TestComponent_BrokerEligibility_AgentOnlyRejected_DesktopOnlyZeroAgentsAdmitted(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "zero-agent-proj", map[string]string{ProjectExperimentOptInLabel: "true"})

	agentOnly, _ := env.seedBroker(t, proj.ID, "agent-only", nil, nil, 2)
	disabled, _ := env.seedBroker(t, proj.ID, "desktops-disabled", []string{"agents", "desktops"}, []string{"agents"}, 2)
	desktopOnly, _ := env.seedBroker(t, proj.ID, "desktop-only", []string{"desktops"}, []string{"desktops"}, 2)

	// 1. Agent-only broker MUST reject desktop placement with structured error.
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{
		Name: "Should Fail", BrokerID: agentOnly.ID,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	_ = resp.Body.Close()

	// 2. Supported-but-not-enabled broker MUST reject.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{
		Name: "Should Fail Disabled", BrokerID: disabled.ID,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	_ = resp.Body.Close()

	// 3. Desktop-only broker admits desktop in a project with ZERO agents.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "user-1", store.DesktopPrincipalHuman, CreateDesktopRequest{
		Name: "Checkout", BrokerID: desktopOnly.ID,
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	_ = resp.Body.Close()

	assert.Equal(t, desktopOnly.ID, created.BrokerID)
	assert.Equal(t, "/api/v1/desktops/"+created.ID+"/stream", created.StreamPath)
	assert.True(t, created.ControlPaused)
	require.Len(t, created.Participants, 1)
	assert.Equal(t, "user-1", created.Participants[0].PrincipalID)
	assert.Equal(t, store.DesktopRoleOwner, created.Participants[0].Role)
}

func TestComponent_ParticipantsControlHandoff_AndIdempotentDelete(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "handoff-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	// Create desktop as human owner "owner-1".
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Editor"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Add agent Operator and human Viewer.
	env.seedAgent(t, proj.ID, "agent-qa")
	env.seedUser(t, "viewer-1")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "agent-qa", PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "viewer-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// Viewer CANNOT take control or receive passed control.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "viewer-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "viewer-1"})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	// Missing connection_id on take MUST fail closed with 400 Bad Request.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "take without connection_id must fail with 400")
	_ = resp.Body.Close()

	// Inactive owner CANNOT pass control (403 not_authorized_to_pass).
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "agent-qa"})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "inactive owner cannot pass control")
	_ = resp.Body.Close()

	// Connect real correlated WS viewers for owner-1 and agent-qa so live-viewer
	// activation checks succeed with realistic connection IDs.
	ownerStreamWS, _, ownerInitMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
	defer func() { _ = ownerStreamWS.Close() }()
	agentStreamWS, _, agentInitMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "agent-qa", store.DesktopPrincipalAgent)
	defer func() { _ = agentStreamWS.Close() }()

	// Competing concurrent take requests against gen=1: strictly ONE wins!
	gen1 := int64(1)
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, p := range []struct{ id, kind, conn string }{
		{"owner-1", store.DesktopPrincipalHuman, ownerInitMarker.ConnectionID},
		{"agent-qa", store.DesktopPrincipalAgent, agentInitMarker.ConnectionID},
	} {
		wg.Add(1)
		go func(pid, pkind, cid string) {
			defer wg.Done()
			r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", pid, pkind, ControlRequest{ExpectedGeneration: &gen1, ConnectionID: cid})
			results <- r.StatusCode
			_ = r.Body.Close()
		}(p.id, p.kind, p.conn)
	}
	wg.Wait()
	close(results)
	var okCount, conflictCount int
	for code := range results {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		}
	}
	assert.Equal(t, 1, okCount, "exactly one competing take must win")
	assert.Equal(t, 1, conflictCount, "competing take loser must receive 409 Conflict")

	// Ensure owner-1 is the active driver before testing pass validation & host unreachable.
	curState, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	if curState.ActiveOperatorID != "owner-1" {
		pResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, pResp.StatusCode)
		_ = pResp.Body.Close()
		tResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerInitMarker.ConnectionID})
		require.Equal(t, http.StatusOK, tResp.StatusCode)
		_ = tResp.Body.Close()
	}

	env.seedUser(t, "op-human")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "op-human", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	opHumanWS, _, opHumanInitMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "op-human", store.DesktopPrincipalHuman)
	defer func() { _ = opHumanWS.Close() }()

	// Passing control to an agent target MUST be rejected fail-closed (403 agent_pass_unsupported).
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "agent-qa", ConnectionID: agentInitMarker.ConnectionID})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "pass to agent must fail with 403")
	_ = resp.Body.Close()

	// Missing connection_id on pass from active driver MUST fail closed with 400 Bad Request.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "op-human"})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "pass without connection_id must fail with 400")
	_ = resp.Body.Close()

	// Simulate host unreachable during pass: state MUST remain control_paused=true with zero active operator.
	env.adapter.SetBrokerUnreachable(broker.ID, true)
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "op-human", ConnectionID: opHumanInitMarker.ConnectionID})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()

	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)

	// Restore host -> owner-1 resumes control and passes to op-human with host acknowledgment.
	env.adapter.SetBrokerUnreachable(broker.ID, false)
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerInitMarker.ConnectionID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: "op-human", ConnectionID: opHumanInitMarker.ConnectionID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var passed DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&passed))
	_ = resp.Body.Close()
	assert.Equal(t, "op-human", passed.ActiveOperatorID)
	assert.False(t, passed.ControlPaused)
	require.NotNil(t, passed.ControlAck)

	// Connect viewer & operator streams; revoking viewer immediately closes viewer's socket.
	viewerWS, _ := dialAuthenticatedStream(t, env.srv.URL, d.ID, "viewer-1", store.DesktopPrincipalHuman)
	ownerWS, _ := dialAuthenticatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)

	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID+"/participants/viewer-1", "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	_ = viewerWS.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, wsErr := viewerWS.ReadMessage()
	assert.Error(t, wsErr, "revoked participant stream must be closed immediately")

	// Concurrent + repeated DELETE calls MUST release capacity strictly ONCE and close remaining streams.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
			assert.Equal(t, http.StatusOK, r.StatusCode)
			_ = r.Body.Close()
		}()
	}
	wg.Wait()

	// Repeat delete after completion is still idempotent.
	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	_ = ownerWS.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, ownerErr := ownerWS.ReadMessage()
	assert.Error(t, ownerErr, "deleted desktop must close all remaining live streams")

	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases, "broker desktop capacity must be released strictly once")

	// Stale stream reconnect after delete returns 410 Gone.
	staleResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/stream", "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusGone, staleResp.StatusCode)
	_ = staleResp.Body.Close()
}

func TestComponent_ConditionalControlCommit_RaceWithPauseAndDelete(t *testing.T) {
	t.Run("take-raced-with-pause-does-not-clobber-pause", func(t *testing.T) {
		env := newComponentEnv(t, true)
		proj := env.seedProject(t, "race-pause-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

		resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "RacePause"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var d DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		_ = resp.Body.Close()

		ownerWS, _, ownerMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
		defer func() { _ = ownerWS.Close() }()

		// Inject a concurrent pause right between CAS/host-activate and DB commit.
		var once sync.Once
		env.handler.SetBeforeControlCommitHook(func() {
			once.Do(func() {
				r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "owner-1", store.DesktopPrincipalHuman, nil)
				assert.Equal(t, http.StatusOK, r.StatusCode)
				_ = r.Body.Close()
			})
		})

		takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerMarker.ConnectionID})
		assert.Equal(t, http.StatusConflict, takeResp.StatusCode, "superseded take must fail with 409")
		_ = takeResp.Body.Close()

		// DB and host gate must both agree: control is paused with zero active operator.
		stored, err := env.st.GetDesktop(context.Background(), d.ID)
		require.NoError(t, err)
		assert.True(t, stored.ControlPaused)
		assert.Empty(t, stored.ActiveOperatorID)
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		require.True(t, ok)
		assert.True(t, st.ControlPaused)
	})

	t.Run("take-raced-with-delete-keeps-desktop-deleted", func(t *testing.T) {
		env := newComponentEnv(t, true)
		proj := env.seedProject(t, "race-delete-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

		resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "RaceDel"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var d DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		_ = resp.Body.Close()

		ownerWS, _, ownerMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
		defer func() { _ = ownerWS.Close() }()

		var once sync.Once
		env.handler.SetBeforeControlCommitHook(func() {
			once.Do(func() {
				r := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
				assert.Equal(t, http.StatusOK, r.StatusCode)
				_ = r.Body.Close()
			})
		})

		takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerMarker.ConnectionID})
		assert.Equal(t, http.StatusGone, takeResp.StatusCode)
		_ = takeResp.Body.Close()

		stored, err := env.st.GetDesktop(context.Background(), d.ID)
		require.NoError(t, err)
		assert.NotNil(t, stored.DeletedAt, "deleted desktop must remain deleted")
		assert.Equal(t, store.DesktopStatusDeleted, stored.Status)
	})
}

// requireStreamTerminates drains any frames queued before the close and fails
// unless the stream ends with a non-timeout closure before the deadline.
func requireStreamTerminates(t *testing.T, ws *websocket.Conn, within time.Duration, msg string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(within))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			var ne interface{ Timeout() bool }
			require.False(t, errors.As(err, &ne) && ne.Timeout(), "%s: read timed out instead of closing: %v", msg, err)
			return
		}
	}
}

func TestComponent_RecoverableDelete_BrokerUnreachableThenRecovered(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "recover-del-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 1)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "RecoverDel"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	ws, _ := dialAuthenticatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)

	// Broker unreachable on first DELETE: returns 503, does NOT mark capacity_released=true.
	env.adapter.SetBrokerUnreachable(broker.ID, true)
	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()

	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleting, stored.Status)
	assert.False(t, stored.CapacityReleased)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Equal(t, 0, releases)

	// Even if hub.desktops is turned off before retry, Owner DELETE still succeeds!
	env.deps.globalEnabled = false
	env.adapter.SetBrokerUnreachable(broker.ID, false)

	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// Frames queued before the close may still be readable; the stream must
	// then terminate with a real closure (not a read timeout) within 2s.
	requireStreamTerminates(t, ws, 2*time.Second, "retry delete must close live viewer streams")

	stored, err = env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.True(t, stored.CapacityReleased)
	assert.Equal(t, store.DesktopStatusDeleted, stored.Status)
	used, _, releases = mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases)
}

func TestComponent_RoleDowngradeAndHostPauseSyncAndTargetConfirm(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "downgrade-sync-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SyncDesk"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Add agent operator.
	env.seedAgent(t, proj.ID, "agent-1")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "agent-1", PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// Agent opens stream, takes control with explicit connection_id, observes renewed frame, confirms target via Hub route!
	agentWS, _, agentInitMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "agent-1", store.DesktopPrincipalAgent)
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "agent-1", store.DesktopPrincipalAgent, ControlRequest{
		ConnectionID: agentInitMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	_, agentMarker := readStreamFrameAndMarker(t, agentWS)
	// Confirm target BEFORE observation ack -> 409 Conflict.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/confirm-target", "agent-1", store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-orchid"})
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	_ = resp.Body.Close()

	// Send correlated ack-observation using the marker read directly off the WS stream, then confirm target -> 200 OK.
	ackR := ackStreamMarker(t, env, d.ID, "agent-1", store.DesktopPrincipalAgent, agentMarker)
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	confirmResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/confirm-target", "agent-1", store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-orchid"})
	assert.Equal(t, http.StatusOK, confirmResp.StatusCode)
	_ = confirmResp.Body.Close()
	_ = agentWS

	// 1. Role downgrade of active operator to viewer immediately pauses control.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "agent-1", PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleViewer,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)

	// Verify host gate rejects agent-1's subsequent keystroke.
	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	assert.True(t, alloc.Mux.Status().ControlPaused)

	// 2. Host-initiated pause sync on disconnect: owner connects, takes control
	// with explicit connection_id, disconnects twice, and GET + subsequent take
	// both succeed on the first try!
	for attempt := 0; attempt < 2; attempt++ {
		ownerWS, _, ownerMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
		takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: ownerMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode, "take attempt %d must succeed on first try", attempt)
		_ = takeResp.Body.Close()

		require.NoError(t, ownerWS.Close())

		// Wait for the host-initiated pause to sync back to the Hub row that
		// Take authorizes against. The GET response is derived from host state
		// and reports "paused" before this sync lands, so it is not a
		// substitute for the stored row.
		require.Eventually(t, func() bool {
			row, err := env.st.GetDesktop(context.Background(), d.ID)
			if err != nil {
				return false
			}
			a, ok := mgr.GetByDesktopID(d.ID)
			if !ok {
				return false
			}
			host := a.Mux.Status()
			return row.ControlPaused && row.ActiveOperatorID == "" && row.PendingOperatorID == "" &&
				host.ControlPaused && row.ControlGeneration == host.ControlGeneration
		}, 2*time.Second, 5*time.Millisecond, "host pause must be synced to the Hub row")
	}

	// Final take after two disconnects succeeds on first try and broker matches DB.
	ownerFinalWS, _, ownerFinalMarker := dialCorrelatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
	defer func() { _ = ownerFinalWS.Close() }()
	takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: ownerFinalMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	_ = takeResp.Body.Close()
	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.False(t, st.ControlPaused)
}

func TestComponent_SyncHostPause_StaleIgnoredAndHostAheadConverges(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "sync-host-pause-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SyncGen"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Add second operator o2.
	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	wsO1, _, _ := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	wsO2, _, mO2Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)

	// o2 takes control at gen N=2 with explicit connection_id.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mO2Init.ConnectionID,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var taken DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&taken))
	_ = resp.Body.Close()
	genN := taken.ControlGeneration
	require.Equal(t, "o2", taken.ActiveOperatorID)
	require.False(t, taken.ControlPaused)

	// (a) Stale host-pause acks at gen <= N MUST be ignored: DB stays active=o2, paused=false, gen=N.
	env.handler.syncHostPause(d.ID, desktop.ControlAck{ControlGeneration: genN - 1, Paused: true})
	env.handler.syncHostPause(d.ID, desktop.ControlAck{ControlGeneration: genN, Paused: true})

	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, genN, stored.ControlGeneration)
	assert.Equal(t, "o2", stored.ActiveOperatorID)
	assert.False(t, stored.ControlPaused)
	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, stored.ControlGeneration, st.ControlGeneration)
	assert.Equal(t, stored.ActiveOperatorID, st.ActiveOperatorID)
	assert.Equal(t, stored.ControlPaused, st.ControlPaused)

	// Verify actual input behavior after stale acks using real WS streams: o2 accepted, o1 rejected.
	_, mO1 := readStreamFrameAndMarker(t, wsO1)
	_, mO2 := readStreamFrameAndMarker(t, wsO2)
	ack1 := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mO1)
	require.Equal(t, http.StatusOK, ack1.StatusCode)
	_ = ack1.Body.Close()
	ack2 := ackStreamMarker(t, env, d.ID, "o2", store.DesktopPrincipalHuman, mO2)
	require.Equal(t, http.StatusOK, ack2.StatusCode)
	_ = ack2.Body.Close()

	alloc, found := mgr.GetByDesktopID(d.ID)
	require.True(t, found)
	gate := alloc.Mux.Gate()
	require.NoError(t, wsO2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'a')))
	require.NoError(t, wsO1.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'b')))
	require.Eventually(t, func() bool {
		m := gate.MetricsSnapshot()[genN]
		return m.Accepted == 1 && m.RejectedByReason[desktop.RejectNotActiveOperator] >= 1
	}, 2*time.Second, 15*time.Millisecond)

	// (b) Host-ahead case: host pauses 2 generations ahead (gen N+2) -> DB
	// converges directly to N+2, paused=true, active="", matching host StreamStatus.
	ackAhead, err := gate.PauseAndAcknowledge(d.AllocationID, genN+2)
	require.NoError(t, err)
	env.handler.syncHostPause(d.ID, ackAhead)

	stored, err = env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, genN+2, stored.ControlGeneration)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)
	st, ok = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, stored.ControlGeneration, st.ControlGeneration)
	assert.Equal(t, stored.ControlPaused, st.ControlPaused)
	assert.Equal(t, stored.ActiveOperatorID, st.ActiveOperatorID)

	// After host-ahead pause, BOTH participants' inputs over real WS are rejected.
	require.NoError(t, wsO1.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'x')))
	require.NoError(t, wsO2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'y')))
	require.Eventually(t, func() bool {
		m := gate.MetricsSnapshot()[genN+2]
		return m.Accepted == 0 && m.RejectedByReason[desktop.RejectControlPaused] >= 2
	}, 2*time.Second, 15*time.Millisecond)
}

func TestComponent_ConditionalControlCommit_TakeRacedWithTakePreservesWinner(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "race-take-take-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "RaceTakeTake"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	wsO1, _, mO1Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	wsO2, _, mO2Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)

	// Park T1 (o1 take) in beforeCommitHook (PendingOperatorID="o1"), then
	// attempt T2 (o2 take) while T1 is pending: T2 MUST be rejected with
	// 409 control_occupied and T1 MUST commit and remain the sole active driver!
	var once sync.Once
	env.handler.SetBeforeControlCommitHook(func() {
		once.Do(func() {
			env.handler.SetBeforeControlCommitHook(nil)
			r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{
				ConnectionID: mO2Init.ConnectionID,
			})
			assert.Equal(t, http.StatusConflict, r.StatusCode)
			var errBody struct {
				Error apiError `json:"error"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&errBody))
			assert.Equal(t, "control_occupied", errBody.Error.Code)
			_ = r.Body.Close()
		})
	})

	t1Resp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mO1Init.ConnectionID,
	})
	assert.Equal(t, http.StatusOK, t1Resp.StatusCode)
	_ = t1Resp.Body.Close()

	// Both DB and host StreamStatus MUST agree: active="o1", paused=false, same generation.
	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, "o1", stored.ActiveOperatorID)
	assert.False(t, stored.ControlPaused)

	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, stored.ControlGeneration, st.ControlGeneration)
	assert.Equal(t, "o1", st.ActiveOperatorID)
	assert.False(t, st.ControlPaused)

	// Confirm actual input behavior for BOTH participants over real WS streams:
	// winning operator o1 is accepted while losing participant o2 is rejected.
	_, mO1 := readStreamFrameAndMarker(t, wsO1)
	_, mO2 := readStreamFrameAndMarker(t, wsO2)
	ack1 := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mO1)
	require.Equal(t, http.StatusOK, ack1.StatusCode)
	_ = ack1.Body.Close()
	ack2 := ackStreamMarker(t, env, d.ID, "o2", store.DesktopPrincipalHuman, mO2)
	require.Equal(t, http.StatusOK, ack2.StatusCode)
	_ = ack2.Body.Close()

	alloc, found := mgr.GetByDesktopID(d.ID)
	require.True(t, found)
	gate := alloc.Mux.Gate()
	require.NoError(t, wsO1.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'w')))
	require.NoError(t, wsO2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'l')))
	require.Eventually(t, func() bool {
		m := gate.MetricsSnapshot()[stored.ControlGeneration]
		return m.Accepted == 1 && m.RejectedByReason[desktop.RejectNotActiveOperator] >= 1
	}, 2*time.Second, 15*time.Millisecond)
}

type failBeginCreateStore struct {
	store.Store
}

func (f *failBeginCreateStore) BeginDesktopCreate(ctx context.Context, in *store.DesktopCreateIntent, d *store.Desktop, owner *store.DesktopParticipant) (*store.DesktopCreateIntent, bool, error) {
	return nil, false, store.ErrInvalidInput
}

// The intent, provisioning row and Owner participant are one transaction, so a
// failure leaves no ownerless desktop and, because nothing was recorded, no
// capacity charge or broker dispatch.
func TestComponent_CreateDesktop_AtomicIntentFailureLeavesNoSideEffects(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "orphan-comp-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 1)

	origStore := env.deps.Store()
	env.deps.setStore(&failBeginCreateStore{Store: origStore})
	defer func() { env.deps.setStore(origStore) }()

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "OrphanTest"})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	_ = resp.Body.Close()

	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 0, used, "no broker slot may be reserved without a recorded intent")
	assert.Equal(t, 0, releases)

	items, err := origStore.ListDesktopsByProject(context.Background(), proj.ID)
	require.NoError(t, err)
	assert.Empty(t, items, "failed create must leave zero desktops")
}

func TestComponent_ControlPrecedence_PendingWinnerResumedStaleLoser_AndDelayedHelper(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "precedence-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Precedence"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// Connect real WS viewers for both o1 and o2 (no direct RecordFrameDeliveredToViewer).
	wsO1, _, mO1Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	wsO2, _, mO2Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)

	// Synchronize:
	//  1. T1 (o1 take) reserves gen 2 and parks before CommitDesktopControl.
	//  2. Owner o1 pauses (gen 3, clearing pending) so o2 can legitimately reserve
	//     gen 4 and park before CommitDesktopControl.
	//  3. While T2 is pending (PendingOperatorID="o2", ControlPaused=true),
	//     verify ZERO input is admitted, then resume stale loser T1.
	//     T1 MUST fail with 409 and perform ZERO host mutation!
	//  4. Resume winner T2 to commit gen 4 and activate on host.
	t1Parked := make(chan struct{})
	t1Resume := make(chan struct{})
	t2Parked := make(chan struct{})
	t2Resume := make(chan struct{})

	var hookCalls int
	var hookMu sync.Mutex
	env.handler.SetBeforeControlCommitHook(func() {
		hookMu.Lock()
		hookCalls++
		call := hookCalls
		hookMu.Unlock()
		switch call {
		case 1:
			close(t1Parked)
			<-t1Resume
		case 2:
			close(t2Parked)
			<-t2Resume
		}
	})

	t1Code := make(chan int, 1)
	go func() {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: mO1Init.ConnectionID,
		})
		t1Code <- r.StatusCode
		_ = r.Body.Close()
	}()
	<-t1Parked

	// Owner pauses (advances gen 2 -> gen 3 paused) so desktop is settled & unoccupied for T2.
	pauseR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "o1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, pauseR.StatusCode)
	_ = pauseR.Body.Close()

	t2Code := make(chan int, 1)
	go func() {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: mO2Init.ConnectionID,
		})
		t2Code <- r.StatusCode
		_ = r.Body.Close()
	}()
	<-t2Parked

	// Zero input admitted during pending!
	stPending, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.True(t, stPending.ControlPaused)
	assert.Empty(t, stPending.ActiveOperatorID)

	// Resume stale loser T1 while winner T2 is STILL pending in flight.
	close(t1Resume)
	assert.Equal(t, http.StatusConflict, <-t1Code)

	// Host and DB must still be undisturbed at T2's pending generation 4.
	curPending, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), curPending.ControlGeneration)
	assert.Equal(t, "o2", curPending.PendingOperatorID)
	assert.True(t, curPending.ControlPaused)

	// Now resume winner T2 to commit gen 4 and activate on host.
	close(t2Resume)
	assert.Equal(t, http.StatusOK, <-t2Code)

	// Assert Hub DB == host StreamStatus: gen=4, active=o2, paused=false.
	curWon, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), curWon.ControlGeneration)
	assert.Equal(t, "o2", curWon.ActiveOperatorID)
	assert.False(t, curWon.ControlPaused)

	stWon, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(4), stWon.ControlGeneration)
	assert.Equal(t, "o2", stWon.ActiveOperatorID)
	assert.False(t, stWon.ControlPaused)

	// Delayed helper repeating pause at gen 2 or duplicate pause at activated
	// gen 4 MUST be harmless (never undo winner o2).
	ackDelayed2, err := env.adapter.PauseAndAckControl(context.Background(), broker.ID, d.ID, d.AllocationID, 2)
	require.NoError(t, err)
	assert.False(t, ackDelayed2.Applied)
	ackDelayed4, err := env.adapter.PauseAndAckControl(context.Background(), broker.ID, d.ID, d.AllocationID, 4)
	require.NoError(t, err)
	assert.False(t, ackDelayed4.Applied)

	// Read renewed full frame + correlation marker directly from o2's real WS
	// stream (zero GET polling, zero gate introspection) and ack it.
	_, mO2Won := readStreamFrameAndMarker(t, wsO2)
	require.Equal(t, int64(4), mO2Won.ControlGeneration)
	ackR := ackStreamMarker(t, env, d.ID, "o2", store.DesktopPrincipalHuman, mO2Won)
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	// Send real RFB KeyEvents over both WebSockets: only winner o2's key reaches upstream!
	alloc, found := mgr.GetByDesktopID(d.ID)
	require.True(t, found)
	require.NoError(t, wsO1.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'L')))
	require.NoError(t, wsO2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'W')))

	require.Eventually(t, func() bool {
		m := alloc.Mux.Gate().MetricsSnapshot()[4]
		return m.Accepted == 1 && m.Rejected >= 1
	}, 2*time.Second, 15*time.Millisecond)
	m4 := alloc.Mux.Gate().MetricsSnapshot()[4]
	assert.Equal(t, int64(1), m4.Accepted, "winning operator o2 input must be accepted")
	assert.GreaterOrEqual(t, m4.RejectedByReason[desktop.RejectNotActiveOperator], int64(1), "losing participant o1 input must be rejected")
}

type faultBrokerAdapter struct {
	BrokerAdapter
	failActivate    atomic.Bool
	failPauseOnce   atomic.Bool
	onActivateEnter func()
	pauseCalls      atomic.Int64
}

func (f *faultBrokerAdapter) ActivateControl(ctx context.Context, brokerID, desktopID, allocationID string, controlGen int64, principalID, principalKind, drivingConnID string) error {
	if f.onActivateEnter != nil {
		f.onActivateEnter()
	}
	if f.failActivate.Load() {
		return errors.New("injected host activate failure")
	}
	return f.BrokerAdapter.ActivateControl(ctx, brokerID, desktopID, allocationID, controlGen, principalID, principalKind, drivingConnID)
}

func (f *faultBrokerAdapter) PauseAndAckControl(ctx context.Context, brokerID, desktopID, allocationID string, newControlGen int64) (desktop.ControlAck, error) {
	f.pauseCalls.Add(1)
	if f.failPauseOnce.CompareAndSwap(true, false) {
		return desktop.ControlAck{}, errors.New("injected host pause failure")
	}
	return f.BrokerAdapter.PauseAndAckControl(ctx, brokerID, desktopID, allocationID, newControlGen)
}

func TestComponent_PostCommitActivationFailure_NoOptimisticActiveBadgeAndCleanConvergence(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "activate-fail-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	fault := &faultBrokerAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(fault)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "ActFail"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	wsO1, _, mO1 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	defer func() { _ = wsO1.Close() }()

	// Inject ActivateControl failure right after CommitDesktopControl succeeds.
	// While DB is committed active at G=2 and host is STILL paused at G=2,
	// GET /api/v1/desktops/{id} MUST NOT show an optimistic active badge!
	fault.failActivate.Store(true)
	var checkedMidFailure atomic.Bool
	fault.onActivateEnter = func() {
		if checkedMidFailure.CompareAndSwap(false, true) {
			getR := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
			defer func() { _ = getR.Body.Close() }()
			require.Equal(t, http.StatusOK, getR.StatusCode)
			var mid DesktopResponse
			require.NoError(t, json.NewDecoder(getR.Body).Decode(&mid))
			assert.Equal(t, ControlStateTransferring, mid.ControlState, "unconfirmed commit must report transferring, never active")
			assert.Empty(t, mid.ActiveOperatorID, "must not show optimistic active operator before host confirmation")
			assert.True(t, mid.ControlPaused)
		}
	}

	takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
	assert.Equal(t, http.StatusServiceUnavailable, takeResp.StatusCode)
	_ = takeResp.Body.Close()
	assert.True(t, checkedMidFailure.Load())

	// After failed activation repair: DB and host MUST converge cleanly to
	// paused at G+1 (gen=3), never stuck durable-active while host is paused!
	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), stored.ControlGeneration)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)

	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(3), st.ControlGeneration)
	assert.True(t, st.ControlPaused)
	assert.Empty(t, st.ActiveOperatorID)

	getAfter := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, getAfter.StatusCode)
	var afterResp DesktopResponse
	require.NoError(t, json.NewDecoder(getAfter.Body).Decode(&afterResp))
	_ = getAfter.Body.Close()
	assert.Equal(t, ControlStatePaused, afterResp.ControlState)
	assert.Empty(t, afterResp.ActiveOperatorID)
	assert.True(t, afterResp.ControlPaused)

	// Host unreachable -> GET reports unavailable (never optimistic active).
	env.adapter.SetBrokerUnreachable(broker.ID, true)
	getUnreach := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, getUnreach.StatusCode)
	var unreachResp DesktopResponse
	require.NoError(t, json.NewDecoder(getUnreach.Body).Decode(&unreachResp))
	_ = getUnreach.Body.Close()
	assert.Equal(t, ControlStateUnavailable, unreachResp.ControlState)
	assert.Empty(t, unreachResp.ActiveOperatorID)
	assert.True(t, unreachResp.ControlPaused)

	// Restore host & activation -> subsequent take succeeds cleanly and reports confirmed active!
	env.adapter.SetBrokerUnreachable(broker.ID, false)
	fault.failActivate.Store(false)
	fault.onActivateEnter = nil
	takeOK := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
	require.Equal(t, http.StatusOK, takeOK.StatusCode)
	var okResp DesktopResponse
	require.NoError(t, json.NewDecoder(takeOK.Body).Decode(&okResp))
	_ = takeOK.Body.Close()
	assert.Equal(t, ControlStateActive, okResp.ControlState)
	assert.Equal(t, "o1", okResp.ActiveOperatorID)
	assert.False(t, okResp.ControlPaused)
}

type ambiguousCommitStore struct {
	store.Store
	injectOnce atomic.Bool
}

func (a *ambiguousCommitStore) CommitDesktopControl(ctx context.Context, desktopID string, expectedControlGen int64, expectedPendingOperatorID string, update store.DesktopControlUpdate) (*store.Desktop, error) {
	res, err := a.Store.CommitDesktopControl(ctx, desktopID, expectedControlGen, expectedPendingOperatorID, update)
	if err != nil {
		return nil, err
	}
	if a.injectOnce.CompareAndSwap(true, false) {
		return nil, errors.New("ambiguous commit network error after durable apply")
	}
	return res, nil
}

func TestComponent_AmbiguousCommit_IdempotentOutcomeAndDifferentWinnerConflict(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "ambiguous-commit-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Ambiguous"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	wsO1, _, mO1 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	defer func() { _ = wsO1.Close() }()

	// 1. Ambiguous commit where this exact reservation (o1 at G=2) actually
	// committed in DB before returning an error -> caller receives 200 and host
	// ends activated at G=2 with o1!
	origStore := env.deps.Store()
	ambStore := &ambiguousCommitStore{Store: origStore}
	ambStore.injectOnce.Store(true)
	env.deps.setStore(ambStore)
	defer func() { env.deps.setStore(origStore) }()

	takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode, "ambiguous commit that actually committed for caller must return 200")
	var won DesktopResponse
	require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&won))
	_ = takeResp.Body.Close()
	assert.Equal(t, int64(2), won.ControlGeneration)
	assert.Equal(t, "o1", won.ActiveOperatorID)
	assert.Equal(t, ControlStateActive, won.ControlState)

	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(2), st.ControlGeneration)
	assert.Equal(t, "o1", st.ActiveOperatorID)
	assert.False(t, st.ControlPaused)

	// 2. Different winner at G=2 (caller o2 tries to handle a failed commit
	// where o1 is active at G=2): MUST receive 409 with ZERO host mutation!
	fault := &faultBrokerAdapter{BrokerAdapter: env.adapter}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", nil)
	origRow := &store.Desktop{ID: d.ID, AllocationID: d.AllocationID, BrokerID: broker.ID}
	reservedRow := &store.Desktop{ID: d.ID, AllocationID: d.AllocationID, BrokerID: broker.ID, ControlGeneration: 2}
	env.handler.handleFailedControlCommit(rec, req, origRow, reservedRow, fault, Caller{PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman}, "o2", store.DesktopPrincipalHuman, "", nil, store.ErrVersionConflict)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, int64(0), fault.pauseCalls.Load(), "different winner must not trigger host pause")

	stAfter, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(2), stAfter.ControlGeneration)
	assert.Equal(t, "o1", stAfter.ActiveOperatorID)
	assert.False(t, stAfter.ControlPaused)
}

func TestComponent_SettledPauseHelper_HostBehindPausedAndHostAtGNoOp(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "settled-pause-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SettledPause"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Advance DB to paused at G=3 while leaving host behind at G=1.
	_, err := env.st.AdvanceDesktopControl(context.Background(), d.ID, 1, store.DesktopControlUpdate{
		ControlPaused: true, Status: store.DesktopStatusPaused,
	})
	require.NoError(t, err)
	_, err = env.st.AdvanceDesktopControl(context.Background(), d.ID, 2, store.DesktopControlUpdate{
		ControlPaused: true, Status: store.DesktopStatusPaused,
	})
	require.NoError(t, err)

	stBefore, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	require.Equal(t, int64(1), stBefore.ControlGeneration)

	fault := &faultBrokerAdapter{BrokerAdapter: env.adapter}
	origRow := &store.Desktop{ID: d.ID, AllocationID: d.AllocationID, BrokerID: broker.ID}
	reservedRow := &store.Desktop{ID: d.ID, AllocationID: d.AllocationID, BrokerID: broker.ID, ControlGeneration: 2}

	// Case A: host behind at G=1 while DB is settled-paused at G=3 -> row 4
	// assists by repeating pause at G=3, host converges to paused at G=3.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", nil)
	env.handler.handleFailedControlCommit(rec1, req1, origRow, reservedRow, fault, Caller{PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman}, "o1", store.DesktopPrincipalHuman, "", nil, store.ErrVersionConflict)
	assert.Equal(t, http.StatusConflict, rec1.Code)
	assert.Equal(t, int64(1), fault.pauseCalls.Load(), "host behind settled pause must be assisted once at G=3")

	stMid, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(3), stMid.ControlGeneration)
	assert.True(t, stMid.ControlPaused)

	// Case B: host already at G=3 -> row 4 is a strict no-op (zero extra pause calls).
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", nil)
	env.handler.handleFailedControlCommit(rec2, req2, origRow, reservedRow, fault, Caller{PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman}, "o1", store.DesktopPrincipalHuman, "", nil, store.ErrVersionConflict)
	assert.Equal(t, http.StatusConflict, rec2.Code)
	assert.Equal(t, int64(1), fault.pauseCalls.Load(), "host already at G=3 must be a no-op")
}

func TestComponent_AbandonedPendingGrant_SupersededCleanlyAndNewerWinnerUntouched(t *testing.T) {
	t.Run("target-demoted-between-reservation-and-commit-supersedes-pending", func(t *testing.T) {
		env := newComponentEnv(t, true)
		proj := env.seedProject(t, "abandon-demote-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

		resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AbandonDemote"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var d DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		_ = resp.Body.Close()

		env.seedUser(t, "o2")
		resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
			PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()

		wsO2, _, mO2 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)
		defer func() { _ = wsO2.Close() }()

		// Demote o2 to viewer directly in store while o2's pending grant at G=2 is in flight.
		var once sync.Once
		env.handler.SetBeforeControlCommitHook(func() {
			once.Do(func() {
				env.handler.SetBeforeControlCommitHook(nil)
				require.NoError(t, env.st.UpsertDesktopParticipant(context.Background(), &store.DesktopParticipant{
					DesktopID: d.ID, PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
				}))
			})
		})

		takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO2.ConnectionID})
		assert.Equal(t, http.StatusForbidden, takeResp.StatusCode)
		_ = takeResp.Body.Close()

		// DB MUST have PendingOperatorID cleared, generation advanced once (2 -> 3),
		// paused, and host paused at 3 (never activated, never stuck transferring).
		stored, err := env.st.GetDesktop(context.Background(), d.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.PendingOperatorID)
		assert.Empty(t, stored.ActiveOperatorID)
		assert.True(t, stored.ControlPaused)
		assert.Equal(t, int64(3), stored.ControlGeneration)

		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		require.True(t, ok)
		assert.Equal(t, int64(3), st.ControlGeneration)
		assert.True(t, st.ControlPaused)
		assert.Empty(t, st.ActiveOperatorID)

		getR := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, getR.StatusCode)
		var got DesktopResponse
		require.NoError(t, json.NewDecoder(getR.Body).Decode(&got))
		_ = getR.Body.Close()
		assert.Equal(t, ControlStatePaused, got.ControlState)
	})

	t.Run("pause-and-ack-failure-supersedes-pending-grant", func(t *testing.T) {
		env := newComponentEnv(t, true)
		proj := env.seedProject(t, "abandon-pausefail-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

		fault := &faultBrokerAdapter{BrokerAdapter: env.adapter}
		env.deps.adapter = fault

		resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AbandonPauseFail"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var d DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		_ = resp.Body.Close()

		wsO1, _, mO1 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
		defer func() { _ = wsO1.Close() }()

		// Inject failure on the first PauseAndAckControl; supersedeAbandonedPending
		// then advances G=2 -> G=3 paused and acknowledges pause at G=3.
		fault.failPauseOnce.Store(true)
		takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
		assert.Equal(t, http.StatusServiceUnavailable, takeResp.StatusCode)
		_ = takeResp.Body.Close()

		stored, err := env.st.GetDesktop(context.Background(), d.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.PendingOperatorID, "abandoned pending grant must not remain stuck")
		assert.Empty(t, stored.ActiveOperatorID)
		assert.True(t, stored.ControlPaused)
		assert.Equal(t, int64(3), stored.ControlGeneration)

		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		require.True(t, ok)
		assert.Equal(t, int64(3), st.ControlGeneration)
		assert.True(t, st.ControlPaused)

		getR := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, getR.StatusCode)
		var got DesktopResponse
		require.NoError(t, json.NewDecoder(getR.Body).Decode(&got))
		_ = getR.Body.Close()
		assert.Equal(t, ControlStatePaused, got.ControlState)
	})

	t.Run("newer-winner-supersedes-pending-before-abandoned-cleanup-cas", func(t *testing.T) {
		env := newComponentEnv(t, true)
		proj := env.seedProject(t, "abandon-winner-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

		resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AbandonWinner"})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var d DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		_ = resp.Body.Close()

		env.seedUser(t, "o2")
		resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
			PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()

		wsO1, _, mO1 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
		defer func() { _ = wsO1.Close() }()
		wsO2, _, mO2 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)
		defer func() { _ = wsO2.Close() }()

		// Inside o2's beforeCommitHook (o2 reserved G=2):
		//  1. Demote o2 in store so o2 will execute supersedeAbandonedPending(G=2).
		//  2. Have owner o1 pause (G=3, clearing pending) and then take control
		//     to commit G=4 active on both DB and host!
		// When o2 resumes, its cleanup CAS at G=2 MUST be a no-op and leave winner o1 untouched!
		var once sync.Once
		env.handler.SetBeforeControlCommitHook(func() {
			once.Do(func() {
				env.handler.SetBeforeControlCommitHook(nil)
				require.NoError(t, env.st.UpsertDesktopParticipant(context.Background(), &store.DesktopParticipant{
					DesktopID: d.ID, PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
				}))
				pauseR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "o1", store.DesktopPrincipalHuman, nil)
				assert.Equal(t, http.StatusOK, pauseR.StatusCode)
				_ = pauseR.Body.Close()
				winR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
				assert.Equal(t, http.StatusOK, winR.StatusCode)
				_ = winR.Body.Close()
			})
		})

		o2Resp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO2.ConnectionID})
		assert.Equal(t, http.StatusForbidden, o2Resp.StatusCode)
		_ = o2Resp.Body.Close()

		// Newer winner o1 MUST remain active at G=4 on BOTH DB and host!
		stored, err := env.st.GetDesktop(context.Background(), d.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(4), stored.ControlGeneration)
		assert.Equal(t, "o1", stored.ActiveOperatorID)
		assert.Empty(t, stored.PendingOperatorID)
		assert.False(t, stored.ControlPaused)

		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		require.True(t, ok)
		assert.Equal(t, int64(4), st.ControlGeneration)
		assert.Equal(t, "o1", st.ActiveOperatorID)
		assert.False(t, st.ControlPaused)
	})
}

func TestComponent_HTTPAckObservation_StaleAndWrongConnectionRejected(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "http-ack-neg-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AckNeg"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	wsO1, _, mO1Init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	wsO2, _, _ := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)

	// Take control as o1 explicitly designating wsO1's connection_id.
	takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mO1Init.ConnectionID,
	})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()

	_, mO1New := readStreamFrameAndMarker(t, wsO1)
	_, mO2New := readStreamFrameAndMarker(t, wsO2)

	// 1. Stale ack (pre-activation marker) through HTTP route -> 409 Conflict.
	staleR := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mO1Init)
	assert.Equal(t, http.StatusConflict, staleR.StatusCode)
	_ = staleR.Body.Close()

	// 2. Wrong-connection ack (o1 submits o2's connection_id & token) -> 409 Conflict.
	wrongConnR := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mO2New)
	assert.Equal(t, http.StatusConflict, wrongConnR.StatusCode)
	_ = wrongConnR.Body.Close()

	// 3. Mismatched token (o1 submits own connection_id with o2's token) -> 409 Conflict.
	mismatchMarker := mO1New
	mismatchMarker.CorrelationToken = mO2New.CorrelationToken
	mismatchR := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mismatchMarker)
	assert.Equal(t, http.StatusConflict, mismatchR.StatusCode)
	_ = mismatchR.Body.Close()

	// 4. Valid current marker for o1 succeeds -> 200 OK and unlocks input!
	okR := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, mO1New)
	require.Equal(t, http.StatusOK, okR.StatusCode)
	_ = okR.Body.Close()

	alloc, found := mgr.GetByDesktopID(d.ID)
	require.True(t, found)
	require.NoError(t, wsO1.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'K')))
	require.Eventually(t, func() bool {
		return alloc.Mux.Gate().MetricsSnapshot()[mO1New.ControlGeneration].Accepted == 1
	}, 2*time.Second, 15*time.Millisecond)
}

func TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "proj-authz-enforcement", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AuthzDesk"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Record mutate flag passed to AuthorizeProjectAccess and deny when configured.
	var lastMutate bool
	var authzCalls int
	denyAll := false
	env.deps.authzProjectAccess = func(w http.ResponseWriter, r *http.Request, project *store.Project, mutate bool) bool {
		authzCalls++
		lastMutate = mutate
		if denyAll {
			writeErr(w, http.StatusForbidden, "forbidden", "project access denied")
			return false
		}
		return true
	}

	// Owner spoofing grant_source:"creator" gets server-derived "owner_grant".
	env.seedUser(t, "op-1")
	env.seedUser(t, "viewer-1")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, map[string]any{
		"principal_id":   "op-1",
		"principal_kind": store.DesktopPrincipalHuman,
		"role":           store.DesktopRoleOperator,
		"grant_source":   "creator",
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, lastMutate, "POST /participants must require mutate=true")
	var pOwner store.DesktopParticipant
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pOwner))
	_ = resp.Body.Close()
	assert.Equal(t, "owner_grant", pOwner.GrantSource)

	// Non-participant admin self-enrollment is rejected with 403 admin_self_enroll_forbidden.
	req, err := http.NewRequest(http.MethodPost, env.srv.URL+"/api/v1/desktops/"+d.ID+"/participants", strings.NewReader(`{"principal_id":"admin-1","principal_kind":"human","role":"owner","grant_source":"creator"}`))
	require.NoError(t, err)
	req.Header.Set("X-Test-Principal-ID", "admin-1")
	req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
	req.Header.Set("X-Test-Is-Admin", "true")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	var errResp struct {
		Error apiError `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&errResp))
	_ = resp.Body.Close()
	assert.Equal(t, "admin_self_enroll_forbidden", errResp.Error.Code)

	// Non-participant admin granting another principal gets server-derived "admin_grant".
	req, err = http.NewRequest(http.MethodPost, env.srv.URL+"/api/v1/desktops/"+d.ID+"/participants", strings.NewReader(`{"principal_id":"viewer-1","principal_kind":"human","role":"viewer","grant_source":"creator"}`))
	require.NoError(t, err)
	req.Header.Set("X-Test-Principal-ID", "admin-1")
	req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
	req.Header.Set("X-Test-Is-Admin", "true")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var pAdmin store.DesktopParticipant
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pAdmin))
	_ = resp.Body.Close()
	assert.Equal(t, "admin_grant", pAdmin.GrantSource)

	// When project access is denied, even enrolled owner-1 is denied on every route,
	// with mutate=false for read/stream/control actions and mutate=true for
	// desktop deletion and participant management.
	denyAll = true
	cases := []struct {
		method     string
		path       string
		body       any
		wantMutate bool
	}{
		{http.MethodGet, "/api/v1/desktops/" + d.ID, nil, false},
		{http.MethodGet, "/api/v1/desktops/" + d.ID + "/stream", nil, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/control/ack-observation", AckObservationRequest{ConnectionID: "c1", CorrelationToken: "t1"}, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/control/take", ControlRequest{ConnectionID: "c1"}, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/control/pass", ControlRequest{TargetPrincipalID: "op-1", ConnectionID: "c1"}, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/control/pause", nil, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/control/confirm-target", ConfirmTargetRequest{TargetID: "t1"}, false},
		{http.MethodPost, "/api/v1/desktops/" + d.ID + "/participants", AddParticipantRequest{PrincipalID: "x", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}, true},
		{http.MethodDelete, "/api/v1/desktops/" + d.ID + "/participants/op-1", nil, true},
		{http.MethodDelete, "/api/v1/desktops/" + d.ID, nil, true},
	}
	for _, tc := range cases {
		authzCalls = 0
		r := env.doJSON(t, tc.method, tc.path, "owner-1", store.DesktopPrincipalHuman, tc.body)
		assert.Equal(t, http.StatusForbidden, r.StatusCode, "%s %s must return 403 when project access denied", tc.method, tc.path)
		assert.Equal(t, 1, authzCalls, "%s %s must call AuthorizeProjectAccess", tc.method, tc.path)
		assert.Equal(t, tc.wantMutate, lastMutate, "%s %s mutate flag mismatch", tc.method, tc.path)
		_ = r.Body.Close()
	}
}

func TestComponent_ControlAuthorization_ActionMatrixAndConcurrentTakeWithoutExpectedGen(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "ctrl-auth-matrix-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "AuthMatrix"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Enroll human operator op-1, agent operator agent-1, and viewer viewer-1.
	env.seedUser(t, "op-1")
	env.seedAgent(t, proj.ID, "agent-1")
	env.seedUser(t, "viewer-1")
	for _, p := range []AddParticipantRequest{
		{PrincipalID: "op-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: "agent-1", PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
		{PrincipalID: "viewer-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, p)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	wsOp1A, _, mOp1A := dialCorrelatedStream(t, env.srv.URL, d.ID, "op-1", store.DesktopPrincipalHuman)
	defer func() { _ = wsOp1A.Close() }()
	wsOp1B, _, mOp1B := dialCorrelatedStream(t, env.srv.URL, d.ID, "op-1", store.DesktopPrincipalHuman)
	defer func() { _ = wsOp1B.Close() }()
	wsAgent, _, mAgent := dialCorrelatedStream(t, env.srv.URL, d.ID, "agent-1", store.DesktopPrincipalAgent)
	defer func() { _ = wsAgent.Close() }()
	wsViewer, _, mViewer := dialCorrelatedStream(t, env.srv.URL, d.ID, "viewer-1", store.DesktopPrincipalHuman)
	defer func() { _ = wsViewer.Close() }()

	// 1. Viewer ack-observation succeeds without granting control.
	ackV := ackStreamMarker(t, env, d.ID, "viewer-1", store.DesktopPrincipalHuman, mViewer)
	require.Equal(t, http.StatusOK, ackV.StatusCode)
	var ackVBody map[string]any
	require.NoError(t, json.NewDecoder(ackV.Body).Decode(&ackVBody))
	_ = ackV.Body.Close()
	assert.Equal(t, true, ackVBody["acknowledged"])
	assert.Equal(t, false, ackVBody["is_driving_connection"])

	// 2. Two concurrent Take requests WITHOUT expected_generation yield strictly
	// one 200 winner and one 409 control_occupied loser.
	var wg sync.WaitGroup
	type takeRes struct {
		status int
		code   string
	}
	resCh := make(chan takeRes, 2)
	for _, c := range []struct{ pid, kind, cid string }{
		{"op-1", store.DesktopPrincipalHuman, mOp1A.ConnectionID},
		{"agent-1", store.DesktopPrincipalAgent, mAgent.ConnectionID},
	} {
		wg.Add(1)
		go func(pid, kind, cid string) {
			defer wg.Done()
			r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", pid, kind, ControlRequest{ConnectionID: cid})
			defer func() { _ = r.Body.Close() }()
			tr := takeRes{status: r.StatusCode}
			if r.StatusCode != http.StatusOK {
				var eb struct {
					Error apiError `json:"error"`
				}
				_ = json.NewDecoder(r.Body).Decode(&eb)
				tr.code = eb.Error.Code
			}
			resCh <- tr
		}(c.pid, c.kind, c.cid)
	}
	wg.Wait()
	close(resCh)
	wins, conflicts := 0, 0
	for tr := range resCh {
		switch tr.status {
		case http.StatusOK:
			wins++
		case http.StatusConflict:
			conflicts++
			assert.Equal(t, "control_occupied", tr.code)
		}
	}
	assert.Equal(t, 1, wins, "strictly one concurrent Take without expected_generation must win")
	assert.Equal(t, 1, conflicts, "losing concurrent Take without expected_generation must return 409 control_occupied")

	// Owner pauses so we can deterministically put op-1 in the driver seat.
	r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mOp1A.ConnectionID})
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	// 3. Competing Take while active — from another operator AND from a sibling
	// tab of the same account — MUST return 409 control_occupied.
	for _, c := range []struct{ label, pid, kind, cid string }{
		{"other-operator", "agent-1", store.DesktopPrincipalAgent, mAgent.ConnectionID},
		{"sibling-tab-same-account", "op-1", store.DesktopPrincipalHuman, mOp1B.ConnectionID},
	} {
		cr := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", c.pid, c.kind, ControlRequest{ConnectionID: c.cid})
		assert.Equal(t, http.StatusConflict, cr.StatusCode, c.label)
		var eb struct {
			Error apiError `json:"error"`
		}
		require.NoError(t, json.NewDecoder(cr.Body).Decode(&eb))
		_ = cr.Body.Close()
		assert.Equal(t, "control_occupied", eb.Error.Code, c.label)
	}

	// 4. Non-driver pass (including non-active owner and non-active operator) -> 403.
	for _, c := range []struct{ pid, kind string }{
		{"owner-1", store.DesktopPrincipalHuman},
		{"agent-1", store.DesktopPrincipalAgent},
	} {
		pr := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", c.pid, c.kind, ControlRequest{
			TargetPrincipalID: "agent-1", ConnectionID: mAgent.ConnectionID,
		})
		assert.Equal(t, http.StatusForbidden, pr.StatusCode, "non-driver %s cannot pass", c.pid)
		_ = pr.Body.Close()
	}

	// 5. Non-driver operator pause -> 403; human driver confirm-target -> 403;
	// viewer confirm-target -> 403; non-active agent confirm-target -> 403.
	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "agent-1", store.DesktopPrincipalAgent, nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	for _, c := range []struct{ pid, kind string }{
		{"op-1", store.DesktopPrincipalHuman},
		{"viewer-1", store.DesktopPrincipalHuman},
		{"agent-1", store.DesktopPrincipalAgent},
	} {
		cr := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/confirm-target", c.pid, c.kind, ConfirmTargetRequest{TargetID: "win-1"})
		assert.Equal(t, http.StatusForbidden, cr.StatusCode, "%s (%s) must not confirm-target while op-1 drives", c.pid, c.kind)
		_ = cr.Body.Close()
	}

	// 6. Owner pause succeeds (200).
	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()
}

func TestComponent_TargetConnectionUnavailable_TakePassAndMidHandoffDisconnect(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "unavail-conn-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "UnavailConn"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "o2")
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "o1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	assertUnavailable := func(r *http.Response, label string) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, r.StatusCode, label)
		var eb struct {
			Error apiError `json:"error"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&eb))
		_ = r.Body.Close()
		assert.Equal(t, "target_connection_unavailable", eb.Error.Code, label)
	}

	// 1. Take with nonexistent connection_id -> 409 target_connection_unavailable, desktop stays paused.
	r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: "nonexistent-conn"})
	assertUnavailable(r, "take nonexistent")

	getR := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	var got DesktopResponse
	require.NoError(t, json.NewDecoder(getR.Body).Decode(&got))
	_ = getR.Body.Close()
	assert.Equal(t, ControlStatePaused, got.ControlState)
	assert.Empty(t, got.ActiveOperatorID)
	assert.Equal(t, 0, got.ViewerCount)

	// 2. Connect o2, attempt Take as o1 using o2's connection_id (wrong principal) -> 409.
	wsO2, _, mO2 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)
	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO2.ConnectionID})
	assertUnavailable(r, "take wrong principal")

	// 3. Connect o1 and Take -> succeeds; Pass to o2 with nonexistent, wrong-principal,
	//    and disconnected connection_id -> all 409 and preserve o1 as active driver!
	wsO1, _, mO1 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	defer func() { _ = wsO1.Close() }()
	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mO1.ConnectionID})
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "o1", store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: "o2", ConnectionID: "ghost-conn",
	})
	assertUnavailable(r, "pass nonexistent")

	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "o1", store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: "o2", ConnectionID: mO1.ConnectionID,
	})
	assertUnavailable(r, "pass wrong principal")

	require.NoError(t, wsO2.Close())
	require.Eventually(t, func() bool {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		return ok && st.ViewerCount == 1
	}, 2*time.Second, 15*time.Millisecond)

	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "o1", store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: "o2", ConnectionID: mO2.ConnectionID,
	})
	assertUnavailable(r, "pass disconnected")

	// Existing active driver o1 MUST still be preserved because pre-check failed before reservation.
	getR = env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	require.NoError(t, json.NewDecoder(getR.Body).Decode(&got))
	_ = getR.Body.Close()
	assert.Equal(t, ControlStateActive, got.ControlState)
	assert.Equal(t, "o1", got.ActiveOperatorID)

	// 4. Mid-handoff disconnect (o2 disconnects inside beforeCommitHook after reservation):
	//    MUST return 409 target_connection_unavailable and cleanly supersede DB & host to paused!
	wsO2b, _, mO2b := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)
	var discOnce sync.Once
	env.handler.SetBeforeControlCommitHook(func() {
		discOnce.Do(func() {
			env.handler.SetBeforeControlCommitHook(nil)
			_ = wsO2b.Close()
			require.Eventually(t, func() bool {
				return errors.Is(env.adapter.CheckLiveViewer(context.Background(), broker.ID, d.ID, d.AllocationID, mO2b.ConnectionID, "o2"), desktop.ErrTargetConnectionUnavailable)
			}, 2*time.Second, 10*time.Millisecond)
		})
	})

	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", "o1", store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: "o2", ConnectionID: mO2b.ConnectionID,
	})
	assertUnavailable(r, "pass mid-handoff disconnect")

	getR = env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	var afterMid DesktopResponse
	require.NoError(t, json.NewDecoder(getR.Body).Decode(&afterMid))
	_ = getR.Body.Close()
	assert.Equal(t, ControlStatePaused, afterMid.ControlState)
	assert.Empty(t, afterMid.ActiveOperatorID)
	assert.Empty(t, afterMid.PendingOperatorID)
	assert.True(t, afterMid.ControlPaused)

	// 5. Post-commit disconnect right before ActivateControl: DB was already
	//    committed active, ActivateControl returns ErrTargetConnectionUnavailable,
	//    and activateCommittedControl MUST supersede DB & host to paused G+1
	//    and return 409 target_connection_unavailable (never active with viewer_count=0)!
	fault := &faultBrokerAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(fault)
	wsO2c, _, mO2c := dialCorrelatedStream(t, env.srv.URL, d.ID, "o2", store.DesktopPrincipalHuman)
	var postCommitOnce sync.Once
	fault.onActivateEnter = func() {
		postCommitOnce.Do(func() {
			_ = wsO2c.Close()
			require.Eventually(t, func() bool {
				return errors.Is(env.adapter.CheckLiveViewer(context.Background(), broker.ID, d.ID, d.AllocationID, mO2c.ConnectionID, "o2"), desktop.ErrTargetConnectionUnavailable)
			}, 2*time.Second, 10*time.Millisecond)
		})
	}
	r = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o2", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mO2c.ConnectionID,
	})
	assertUnavailable(r, "take post-commit disconnect before ActivateControl")

	getR = env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, "o1", store.DesktopPrincipalHuman, nil)
	var afterPostCommit DesktopResponse
	require.NoError(t, json.NewDecoder(getR.Body).Decode(&afterPostCommit))
	_ = getR.Body.Close()
	assert.Equal(t, ControlStatePaused, afterPostCommit.ControlState)
	assert.Empty(t, afterPostCommit.ActiveOperatorID)
	assert.Empty(t, afterPostCommit.PendingOperatorID)
	assert.True(t, afterPostCommit.ControlPaused)
}

type slowCloseCaptureSource struct {
	*desktop.SyntheticCaptureSource
	closeDelay time.Duration
}

func (s *slowCloseCaptureSource) Close() error {
	time.Sleep(s.closeDelay)
	return s.SyntheticCaptureSource.Close()
}

func TestComponent_ConcurrentDelete_SlowMuxClose_ExactlyOneCapacityRelease(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "conc-del-slow-proj", map[string]string{ProjectExperimentOptInLabel: "true"})

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "slow-close-broker",
		Slug:   "slow-close-broker",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{"agents", "desktops"},
			EnabledWorkloads:   []string{"agents", "desktops"},
		},
	}
	require.NoError(t, env.st.CreateRuntimeBroker(context.Background(), broker))
	require.NoError(t, env.st.AddProjectProvider(context.Background(), &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents", "desktops"},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return &slowCloseCaptureSource{
				SyntheticCaptureSource: desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x33)),
				closeDelay:             60 * time.Millisecond,
			}, nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })
	env.adapter.RegisterBroker(broker.ID, mgr)

	createR := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SlowCloseDel"})
	require.Equal(t, http.StatusCreated, createR.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(createR.Body).Decode(&d))
	_ = createR.Body.Close()

	assert.Equal(t, 0, mgr.AllocationReleaseCount(d.AllocationID))

	type delResult struct {
		CapacityReleased bool `json:"capacity_released"`
		AlreadyDeleted   bool `json:"already_deleted"`
	}
	const parallelCalls = 5
	startCh := make(chan struct{})
	results := make(chan delResult, parallelCalls)
	var wg sync.WaitGroup
	for i := 0; i < parallelCalls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			r := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
			require.Equal(t, http.StatusOK, r.StatusCode)
			var res delResult
			require.NoError(t, json.NewDecoder(r.Body).Decode(&res))
			_ = r.Body.Close()
			results <- res
		}()
	}
	close(startCh)
	wg.Wait()
	close(results)

	capReleasedCount := 0
	notAlreadyDeletedCount := 0
	for res := range results {
		if res.CapacityReleased {
			capReleasedCount++
		}
		if !res.AlreadyDeleted {
			notAlreadyDeletedCount++
		}
	}
	assert.Equal(t, 1, capReleasedCount, "strictly one concurrent DELETE must report capacity_released=true")
	assert.Equal(t, 1, notAlreadyDeletedCount, "strictly one concurrent DELETE must report already_deleted=false")

	// Sequential repeat MUST report capacity_released=false && already_deleted=true.
	repR := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, repR.StatusCode)
	var repRes delResult
	require.NoError(t, json.NewDecoder(repR.Body).Decode(&repRes))
	_ = repR.Body.Close()
	assert.False(t, repRes.CapacityReleased)
	assert.True(t, repRes.AlreadyDeleted)

	assert.Equal(t, 1, mgr.AllocationReleaseCount(d.AllocationID), "allocation release count must transition 0 -> 1 strictly once")
	used, _, totalReleases := mgr.CapacitySnapshot()
	assert.Equal(t, 0, used, "usedSlots must return to baseline 0")
	assert.Equal(t, 1, totalReleases)
}

// trackedCaptureSource wraps *desktop.SyntheticCaptureSource via embedding
// (preserving all input-sink capabilities such as InjectInput) so
// seedCapturingBroker's t.Cleanup can wait boundedly for every started capture
// loop goroutine to exit after mgr.Close().
type trackedCaptureSource struct {
	*desktop.SyntheticCaptureSource
	mu    sync.Mutex
	dones []chan struct{}
}

func (s *trackedCaptureSource) Start(ctx context.Context, onFrame func(*desktop.Framebuffer)) error {
	done := make(chan struct{})
	s.mu.Lock()
	s.dones = append(s.dones, done)
	s.mu.Unlock()
	defer close(done)
	return s.SyntheticCaptureSource.Start(ctx, onFrame)
}

func (s *trackedCaptureSource) startedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dones)
}

func (s *trackedCaptureSource) waitAllStopped(timeout time.Duration) error {
	s.mu.Lock()
	dones := append([]chan struct{}(nil), s.dones...)
	s.mu.Unlock()
	if len(dones) == 0 {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, ch := range dones {
		select {
		case <-ch:
		case <-timer.C:
			return fmt.Errorf("capture source Start goroutine did not exit within %v", timeout)
		}
	}
	return nil
}

// seedCapturingBroker registers a desktop broker whose capture sources are
// retained so a test can drive capture recovery (a session generation bump)
// through the real source -> gate -> multiplexer path, and registers LIFO
// cleanup on the exact BrokerDesktopManager to tear down allocations and wait
// boundedly for started capture loops to exit.
func (e *testEnv) seedCapturingBroker(t *testing.T, projectID string) (*store.RuntimeBroker, *desktop.SyntheticCaptureSource, *desktop.BrokerDesktopManager) {
	t.Helper()
	b, src, mgr, _ := e.seedCapturingBrokerTracked(t, projectID)
	return b, src, mgr
}

func (e *testEnv) seedCapturingBrokerTracked(t *testing.T, projectID string) (*store.RuntimeBroker, *desktop.SyntheticCaptureSource, *desktop.BrokerDesktopManager, *trackedCaptureSource) {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "capturing",
		Slug:   "capturing-" + uuid.NewString()[:8],
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{"desktops"},
			EnabledWorkloads:   []string{"desktops"},
		},
	}
	require.NoError(t, e.st.CreateRuntimeBroker(context.Background(), b))
	require.NoError(t, e.st.AddProjectProvider(context.Background(), &store.ProjectProvider{
		ProjectID: projectID, BrokerID: b.ID, BrokerName: b.Name, Status: store.BrokerStatusOnline,
	}))
	src := desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42))
	tracked := &trackedCaptureSource{SyntheticCaptureSource: src}
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           b.ID,
		TargetID:           "linux:" + b.ID,
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return tracked, nil
		},
	})
	e.adapter.RegisterBroker(b.ID, mgr)
	t.Cleanup(func() {
		require.NoError(t, mgr.Close())
		require.NoError(t, tracked.waitAllStopped(3*time.Second))
	})
	return b, src, mgr, tracked
}

// readMarkerAtSessionGen reads stream messages until a marker carrying the
// wanted session generation arrives.
func readMarkerAtSessionGen(t *testing.T, ws *websocket.Conn, want int64) desktop.ObservationMarker {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, data, err := ws.ReadMessage()
		_ = ws.SetReadDeadline(time.Time{})
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		if json.Unmarshal(data, &m) == nil && m.Type == desktop.ObservationMarkerMessageType && m.SessionGeneration == want {
			return m
		}
	}
	t.Fatalf("no marker at session generation %d", want)
	return desktop.ObservationMarker{}
}

func (e *testEnv) getDesktop(t *testing.T, id, principal string) DesktopResponse {
	t.Helper()
	resp := e.doJSON(t, http.MethodGet, "/api/v1/desktops/"+id, principal, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer func() { _ = resp.Body.Close() }()
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	return d
}

func TestComponent_SessionGenerationConvergence_DriverAndRejoinedDriver(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "sessgen-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, src, mgr := env.seedCapturingBroker(t, proj.ID)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SessGen"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	require.EqualValues(t, 1, d.SessionGeneration)

	ws, _, init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()
	_, gen1Marker := readStreamFrameAndMarker(t, ws)
	require.EqualValues(t, 1, gen1Marker.SessionGeneration)

	// Capture recovery bumps the generation: the Hub row converges before any
	// viewer can observe the new generation.
	src.PushFrame(desktop.MakeLiveTestFrame(32, 24, 2, 0x43))
	got := env.getDesktop(t, d.ID, "o1")
	assert.EqualValues(t, 2, got.SessionGeneration)
	gen2Marker := readMarkerAtSessionGen(t, ws, 2)

	// Old-generation acknowledgment fails closed and never drives.
	oldAck := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, gen1Marker)
	assert.Equal(t, http.StatusConflict, oldAck.StatusCode)
	_ = oldAck.Body.Close()

	// Stale and cross-allocation reports never move the generation.
	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	env.handler.syncSessionGeneration(d.ID, stored.AllocationID, 1)
	env.handler.syncSessionGeneration(d.ID, stored.AllocationID, 2)
	env.handler.syncSessionGeneration(d.ID, "other-allocation", 9)
	assert.EqualValues(t, 2, env.getDesktop(t, d.ID, "o1").SessionGeneration)

	// Original driver: matching generation-2 acknowledgment drives and one
	// fresh edit is accepted.
	okAck := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, gen2Marker)
	require.Equal(t, http.StatusOK, okAck.StatusCode)
	var ackBody struct {
		IsDriving bool  `json:"is_driving_connection"`
		SessGen   int64 `json:"session_generation"`
	}
	require.NoError(t, json.NewDecoder(okAck.Body).Decode(&ackBody))
	_ = okAck.Body.Close()
	assert.True(t, ackBody.IsDriving)
	assert.EqualValues(t, 2, ackBody.SessGen)
	alloc, found := mgr.GetByDesktopID(d.ID)
	require.True(t, found)
	assertAcceptedEdit(t, alloc.Mux.Gate(), ws, gen2Marker.ControlGeneration, 'a')

	// Rejoined driver: reconnect after recovery.
	_ = ws.Close()
	require.Eventually(t, func() bool {
		return env.getDesktop(t, d.ID, "o1").ControlPaused
	}, 3*time.Second, 20*time.Millisecond)
	ws2, _, init2 := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	assert.EqualValues(t, 2, init2.SessionGeneration)
	assert.EqualValues(t, 2, env.getDesktop(t, d.ID, "o1").SessionGeneration)
	takeR = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init2.ConnectionID})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()
	_, m2 := readStreamFrameAndMarker(t, ws2)
	require.EqualValues(t, 2, m2.SessionGeneration)
	ack2 := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, m2)
	require.Equal(t, http.StatusOK, ack2.StatusCode)
	require.NoError(t, json.NewDecoder(ack2.Body).Decode(&ackBody))
	_ = ack2.Body.Close()
	assert.True(t, ackBody.IsDriving)
	assertAcceptedEdit(t, alloc.Mux.Gate(), ws2, m2.ControlGeneration, 'b')
}

func assertAcceptedEdit(t *testing.T, gate *desktop.InputGate, ws *websocket.Conn, controlGen int64, key uint32) {
	t.Helper()
	before := gate.MetricsSnapshot()[controlGen].Accepted
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, key)))
	require.Eventually(t, func() bool {
		return gate.MetricsSnapshot()[controlGen].Accepted == before+1
	}, 2*time.Second, 15*time.Millisecond)
}

func TestComponent_SessionGenerationDisagreementKeepsAckBlocked(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "sessgen-disagree", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, _, _ = env.seedCapturingBroker(t, proj.ID)
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Disagree"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	ws, _, init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()
	_, m := readStreamFrameAndMarker(t, ws)

	// Hub ahead of the broker for the allocation: the viewer's marker (1)
	// disagrees with Hub state (3); acknowledgment is refused and the Hub
	// response keeps the value the viewer's fail-closed check compares.
	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	_, advanced, err := env.st.AdvanceDesktopSessionGenerationGuarded(context.Background(), d.ID, *stored.GuardFor(liveDesktopStatuses...), 3)
	require.NoError(t, err)
	require.True(t, advanced)
	ack := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, m)
	assert.Equal(t, http.StatusConflict, ack.StatusCode)
	_ = ack.Body.Close()
	assert.EqualValues(t, 3, env.getDesktop(t, d.ID, "o1").SessionGeneration)
}

// statusOverrideAdapter wraps a BrokerAdapter so a test can present a host gate
// status that differs from the live gate.
type statusOverrideAdapter struct {
	BrokerAdapter
	mu       sync.Mutex
	override func(desktop.GateStatus) desktop.GateStatus
}

func (a *statusOverrideAdapter) setOverride(fn func(desktop.GateStatus) desktop.GateStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.override = fn
}

func (a *statusOverrideAdapter) StreamStatus(ctx context.Context, brokerID, desktopID string) (desktop.GateStatus, bool) {
	st, ok := a.BrokerAdapter.StreamStatus(ctx, brokerID, desktopID)
	a.mu.Lock()
	fn := a.override
	a.mu.Unlock()
	if ok && fn != nil {
		st = fn(st)
	}
	return st, ok
}

func TestComponent_ReconcileSessionGeneration_IgnoresMismatchedAllocation(t *testing.T) {
	env := newComponentEnv(t, true)
	wrap := &statusOverrideAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(wrap)
	proj := env.seedProject(t, "sessgen-reconcile", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, _, _ = env.seedCapturingBroker(t, proj.ID)
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Reconcile"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Host reports a higher generation for a different allocation instance.
	wrap.setOverride(func(st desktop.GateStatus) desktop.GateStatus {
		st.InstanceID = "retired-allocation"
		st.SessionGeneration = 9
		return st
	})
	got := env.getDesktop(t, d.ID, "o1")
	assert.EqualValues(t, 1, got.SessionGeneration)
	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, stored.SessionGeneration)
	same := env.handler.reconcileSessionGeneration(context.Background(), stored, desktop.GateStatus{InstanceID: "retired-allocation", SessionGeneration: 9})
	assert.EqualValues(t, 1, same.SessionGeneration)
	stored, err = env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, stored.SessionGeneration)

	// The same higher report for the matching allocation does converge.
	wrap.setOverride(func(st desktop.GateStatus) desktop.GateStatus {
		st.SessionGeneration = 9
		return st
	})
	assert.EqualValues(t, 9, env.getDesktop(t, d.ID, "o1").SessionGeneration)
}

func TestComponent_AckIsDrivingRequiresMatchingSessionAndControlGeneration(t *testing.T) {
	env := newComponentEnv(t, true)
	wrap := &statusOverrideAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(wrap)
	proj := env.seedProject(t, "sessgen-driving", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, _, _ = env.seedCapturingBroker(t, proj.ID)
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Driving"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	ws, _, init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
	takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()
	_, m := readStreamFrameAndMarker(t, ws)

	ackDriving := func() bool {
		t.Helper()
		r := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, m)
		defer func() { _ = r.Body.Close() }()
		require.Equal(t, http.StatusOK, r.StatusCode)
		var body struct {
			IsDriving bool `json:"is_driving_connection"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		return body.IsDriving
	}

	wrap.setOverride(func(st desktop.GateStatus) desktop.GateStatus {
		st.SessionGeneration = m.SessionGeneration - 1
		return st
	})
	assert.False(t, ackDriving(), "session generation disagreement must not drive")

	wrap.setOverride(func(st desktop.GateStatus) desktop.GateStatus {
		st.ControlGeneration = m.ControlGeneration + 1
		return st
	})
	assert.False(t, ackDriving(), "control generation disagreement must not drive")

	wrap.setOverride(nil)
	assert.True(t, ackDriving())
}

func TestComponent_EnrolledViewerAndOperatorCannotDeleteDesktop(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "viewer-delete-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	_, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Keep"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedUser(t, "viewer-1")
	env.seedUser(t, "op-1")
	for _, p := range []AddParticipantRequest{
		{PrincipalID: "viewer-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: "op-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, p)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	ownerWS, _ := dialAuthenticatedStream(t, env.srv.URL, d.ID, "owner-1", store.DesktopPrincipalHuman)
	defer func() { _ = ownerWS.Close() }()

	for _, uid := range []string{"viewer-1", "op-1"} {
		r := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, uid, store.DesktopPrincipalHuman, nil)
		assert.Equal(t, http.StatusForbidden, r.StatusCode, "enrolled %s must not delete the desktop", uid)
		_ = r.Body.Close()
	}

	stored, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.DeletedAt)
	assert.NotEqual(t, store.DesktopStatusDeleting, stored.Status)
	assert.NotEqual(t, store.DesktopStatusDeleted, stored.Status)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used, "refused delete must not release broker capacity")
	assert.Equal(t, 0, releases)

	// The owner's live session is still open.
	_ = ownerWS.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, _, rerr := ownerWS.ReadMessage()
	var ne net.Error
	if rerr != nil {
		require.ErrorAs(t, rerr, &ne)
		assert.True(t, ne.Timeout(), "owner stream must stay open, got %v", rerr)
	}
}

func TestComponent_ParticipantDisplayNamesAndGrantSourceBoundary(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "display-names-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	ownerID := uuid.NewString()
	blankID := uuid.NewString()
	agentID := uuid.NewString()

	// Seed human users (one with display name, one with blank display name) and an agent with a slug.
	require.NoError(t, env.st.CreateUser(context.Background(), &store.User{
		ID:          ownerID,
		Email:       "owner@example.com",
		DisplayName: "Maya Chen",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))
	require.NoError(t, env.st.CreateUser(context.Background(), &store.User{
		ID:          blankID,
		Email:       "blank@example.com",
		DisplayName: "",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))
	require.NoError(t, env.st.CreateAgent(context.Background(), &store.Agent{
		ID:        agentID,
		Slug:      "qa-bot",
		Name:      "QA Helper Bot",
		ProjectID: proj.ID,
	}))

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Names Box"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Add blank-name human viewer and agent operator.
	addViewer := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", ownerID, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID:   blankID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleViewer,
	})
	require.Equal(t, http.StatusOK, addViewer.StatusCode)
	var addedViewer DesktopParticipantResponse
	require.NoError(t, json.NewDecoder(addViewer.Body).Decode(&addedViewer))
	_ = addViewer.Body.Close()
	assert.Equal(t, "Participant", addedViewer.DisplayName, "blank human display name must use the neutral label (never UUID or email)")
	assert.Equal(t, "owner_grant", addedViewer.GrantSource)

	addAgent := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", ownerID, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID:   agentID,
		PrincipalKind: store.DesktopPrincipalAgent,
		Role:          store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, addAgent.StatusCode)
	var addedAgent DesktopParticipantResponse
	require.NoError(t, json.NewDecoder(addAgent.Body).Decode(&addedAgent))
	_ = addAgent.Body.Close()
	assert.Equal(t, "qa-bot", addedAgent.DisplayName, "agent display_name should use agent slug")

	// Take control as owner so active_operator_display_name is populated.
	ws, _, init := dialCorrelatedStream(t, env.srv.URL, d.ID, ownerID, store.DesktopPrincipalHuman)
	defer func() { _ = ws.Close() }()
	takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", ownerID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, takeR.StatusCode)
	_ = takeR.Body.Close()

	// Owner sees display names AND grant_source.
	ownerGet := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, ownerID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, ownerGet.StatusCode)
	var ownerResp DesktopResponse
	require.NoError(t, json.NewDecoder(ownerGet.Body).Decode(&ownerResp))
	_ = ownerGet.Body.Close()
	assert.Equal(t, "Maya Chen", ownerResp.ActiveOperatorDisplayName)
	byID := map[string]*DesktopParticipantResponse{}
	for _, p := range ownerResp.Participants {
		byID[p.PrincipalID] = p
	}
	assert.Equal(t, "Maya Chen", byID[ownerID].DisplayName)
	assert.Equal(t, "creator", byID[ownerID].GrantSource)
	assert.Equal(t, "Participant", byID[blankID].DisplayName)
	assert.Equal(t, "owner_grant", byID[blankID].GrantSource)
	assert.Equal(t, "qa-bot", byID[agentID].DisplayName)
	assert.Equal(t, "owner_grant", byID[agentID].GrantSource)

	// Ordinary viewer sees display names, NEVER grant_source.
	viewerGet := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID, blankID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, viewerGet.StatusCode)
	var viewerResp DesktopResponse
	require.NoError(t, json.NewDecoder(viewerGet.Body).Decode(&viewerResp))
	_ = viewerGet.Body.Close()
	assert.Equal(t, "Maya Chen", viewerResp.ActiveOperatorDisplayName)
	for _, p := range viewerResp.Participants {
		assert.Empty(t, p.GrantSource, "non-owner viewer must not see grant_source for %s", p.PrincipalID)
	}
}

// TestSeedCapturingBroker_CleanupStopsCaptureLoopsBoundedly proves independently
// (without relying on a larger stack buffer) that seedCapturingBroker's
// registered t.Cleanup stops and exits started capture loops boundedly,
// preserves SyntheticCaptureSource input capabilities, handles never-started
// and already-closed managers, and leaves no accumulated capture goroutines.
func TestSeedCapturingBroker_CleanupStopsCaptureLoopsBoundedly(t *testing.T) {
	t.Run("StartedLoopsExitAndPreserveInput", func(t *testing.T) {
		var tracked *trackedCaptureSource
		var mgr *desktop.BrokerDesktopManager
		var desktopID string

		t.Run("inner", func(t *testing.T) {
			env := newComponentEnv(t, true)
			proj := env.seedProject(t, "cleanup-started", map[string]string{ProjectExperimentOptInLabel: "true"})
			var src *desktop.SyntheticCaptureSource
			_, src, mgr, tracked = env.seedCapturingBrokerTracked(t, proj.ID)

			resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "CleanupStarted"})
			require.Equal(t, http.StatusCreated, resp.StatusCode)
			var d DesktopResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
			_ = resp.Body.Close()
			desktopID = d.ID
			src.WaitStarted()

			// Verify SyntheticCaptureSource input capabilities are preserved through the wrapper.
			ws, _, init := dialCorrelatedStream(t, env.srv.URL, d.ID, "o1", store.DesktopPrincipalHuman)
			takeR := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", "o1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
			require.Equal(t, http.StatusOK, takeR.StatusCode)
			_ = takeR.Body.Close()
			_, m := readStreamFrameAndMarker(t, ws)
			ackR := ackStreamMarker(t, env, d.ID, "o1", store.DesktopPrincipalHuman, m)
			require.Equal(t, http.StatusOK, ackR.StatusCode)
			_ = ackR.Body.Close()
			alloc, ok := mgr.GetByDesktopID(d.ID)
			require.True(t, ok)
			assertAcceptedEdit(t, alloc.Mux.Gate(), ws, m.ControlGeneration, 'a')
			var sawKeyDown bool
			for _, ev := range src.InjectedEvents() {
				if ev.Kind == desktop.InputKindKey && ev.Keysym == 'a' && ev.KeyDown {
					sawKeyDown = true
				}
			}
			require.True(t, sawKeyDown, "wrapped capture source must preserve InjectInput capability")
			require.Equal(t, 1, tracked.startedCount())
		})

		// After the inner subtest's registered t.Cleanup ran, the allocation is
		// gone and the started capture loop has already exited.
		_, stillLive := mgr.GetByDesktopID(desktopID)
		assert.False(t, stillLive, "mgr.Close cleanup must tear down active allocation")
		require.NoError(t, tracked.waitAllStopped(time.Millisecond), "started capture loop must have exited before cleanup returned")
	})

	t.Run("NeverStarted", func(t *testing.T) {
		var tracked *trackedCaptureSource
		t.Run("inner", func(t *testing.T) {
			env := newComponentEnv(t, true)
			proj := env.seedProject(t, "cleanup-never-started", map[string]string{ProjectExperimentOptInLabel: "true"})
			_, _, _, tracked = env.seedCapturingBrokerTracked(t, proj.ID)
		})
		assert.Zero(t, tracked.startedCount())
		require.NoError(t, tracked.waitAllStopped(time.Millisecond))
	})

	t.Run("AlreadyClosed", func(t *testing.T) {
		var tracked *trackedCaptureSource
		t.Run("inner", func(t *testing.T) {
			env := newComponentEnv(t, true)
			proj := env.seedProject(t, "cleanup-already-closed", map[string]string{ProjectExperimentOptInLabel: "true"})
			var src *desktop.SyntheticCaptureSource
			var mgr *desktop.BrokerDesktopManager
			_, src, mgr, tracked = env.seedCapturingBrokerTracked(t, proj.ID)

			resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "CleanupClosed"})
			require.Equal(t, http.StatusCreated, resp.StatusCode)
			_ = resp.Body.Close()
			src.WaitStarted()

			// Explicitly close before t.Cleanup runs; cleanup must remain idempotent.
			require.NoError(t, mgr.Close())
		})
		assert.Equal(t, 1, tracked.startedCount())
		require.NoError(t, tracked.waitAllStopped(time.Millisecond))
	})

	t.Run("NoUnboundedGoroutineAccumulation", func(t *testing.T) {
		countCaptureStarts := func() int {
			t.Helper()
			n, err := countStackMatches("(*SyntheticCaptureSource).Start", 256<<10, defaultStackSampleMaxBytes)
			require.NoError(t, err)
			return n
		}
		before := countCaptureStarts()
		for i := range 10 {
			var tracked *trackedCaptureSource
			t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
				env := newComponentEnv(t, true)
				proj := env.seedProject(t, fmt.Sprintf("cleanup-accum-%d", i), map[string]string{ProjectExperimentOptInLabel: "true"})
				var src *desktop.SyntheticCaptureSource
				_, src, _, tracked = env.seedCapturingBrokerTracked(t, proj.ID)
				resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "o1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Accum"})
				require.Equal(t, http.StatusCreated, resp.StatusCode)
				_ = resp.Body.Close()
				src.WaitStarted()
			})
			require.Equal(t, 1, tracked.startedCount())
			require.NoError(t, tracked.waitAllStopped(time.Millisecond), "iter-%d capture loop must have exited before cleanup returned", i)
		}
		after := countCaptureStarts()
		assert.Equal(t, before, after,
			"seedCapturingBroker cleanup must leave zero net accumulated SyntheticCaptureSource.Start goroutines")
	})
}
